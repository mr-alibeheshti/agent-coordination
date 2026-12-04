package coord

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"
)

type AddDeployNotice struct {
	RequestKey  string `json:"request_key" jsonschema:"Stable key reused to retry this notice"`
	Service     string `json:"service"`
	Environment string `json:"environment"`
	Body        string `json:"body"`
	ExpiresAt   string `json:"expires_at,omitempty" jsonschema:"Optional RFC3339 expiration time"`
}

type DeployNotice struct {
	AddDeployNotice
	ID          int64      `json:"id"`
	Author      string     `json:"author"`
	AuthorName  string     `json:"author_name,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	ClearedAt   *time.Time `json:"cleared_at,omitempty"`
	ClearReason string     `json:"clear_reason,omitempty"`
}

type ClearDeployNotice struct {
	ID     int64  `json:"id"`
	Reason string `json:"reason,omitempty"`
}

func (s *Store) AddDeployNotice(ctx context.Context, who Principal, input AddDeployNotice) (DeployNotice, error) {
	if err := validateTarget(input.Service, input.Environment, ""); err != nil {
		return DeployNotice{}, err
	}
	if !slugPattern.MatchString(input.RequestKey) {
		return DeployNotice{}, InputError("request_key must be a lowercase identifier")
	}
	input.Body = strings.TrimSpace(input.Body)
	if err := mustText(input.Body, "notice", 2000); err != nil {
		return DeployNotice{}, err
	}
	var expires time.Time
	if input.ExpiresAt != "" {
		var err error
		expires, err = time.Parse(time.RFC3339, input.ExpiresAt)
		if err != nil || expires.IsZero() {
			return DeployNotice{}, InputError("expires_at must be an RFC3339 timestamp")
		}
		input.ExpiresAt = expires.UTC().Format(time.RFC3339Nano)
	}
	return change(ctx, s, who, func(state *projectState, now time.Time) (DeployNotice, error) {
		for _, existing := range state.DeployNotices {
			if existing.Author == who.Username && existing.RequestKey == input.RequestKey {
				if existing.AddDeployNotice != input {
					return DeployNotice{}, InputError("request_key already identifies a different notice")
				}
				return existing, nil
			}
		}
		if !expires.IsZero() && !expires.After(now) {
			return DeployNotice{}, InputError("expires_at must be in the future")
		}
		notice := DeployNotice{AddDeployNotice: input, ID: state.Cursor + 1, Author: who.Username,
			AuthorName: who.DisplayName, CreatedAt: now}
		state.DeployNotices[notice.ID] = notice
		state.event(now, "deployment.notice_added", who.Address(), notice.ID, targetKey(input.Service, input.Environment))
		return notice, nil
	})
}

func (s *Store) ClearDeployNotice(ctx context.Context, who Principal, input ClearDeployNotice) (DeployNotice, error) {
	if input.ID <= 0 || len(input.Reason) > 1000 || strings.ContainsRune(input.Reason, 0) {
		return DeployNotice{}, InputError("provide a positive notice ID and a reason up to 1000 bytes")
	}
	return change(ctx, s, who, func(state *projectState, now time.Time) (DeployNotice, error) {
		notice, ok := state.DeployNotices[input.ID]
		if !ok {
			return DeployNotice{}, InputError("deployment notice not found")
		}
		if notice.Author != who.Username {
			return DeployNotice{}, ErrForbidden
		}
		if notice.ClearedAt == nil {
			notice.ClearedAt = &now
			notice.ClearReason = strings.TrimSpace(input.Reason)
			state.DeployNotices[notice.ID] = notice
			state.event(now, "deployment.notice_cleared", who.Address(), notice.ID, targetKey(notice.Service, notice.Environment))
		}
		return notice, nil
	})
}

func (p *projectState) activeDeployNotices(service, environment string, now time.Time) []DeployNotice {
	var notices []DeployNotice
	for _, notice := range p.DeployNotices {
		if notice.ClearedAt != nil || (service != "" && (notice.Service != service || notice.Environment != environment)) {
			continue
		}
		if notice.ExpiresAt != "" {
			expires, err := time.Parse(time.RFC3339, notice.ExpiresAt)
			if err != nil || !expires.After(now) {
				continue
			}
		}
		notices = append(notices, notice)
	}
	slices.SortFunc(notices, func(a, b DeployNotice) int { return cmp.Compare(a.ID, b.ID) })
	return notices
}
