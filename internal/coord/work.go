package coord

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"
)

const claimDuration = 20 * time.Minute

type DeploymentRequirement struct {
	Service     string `json:"service"`
	Environment string `json:"environment"`
	Revision    string `json:"revision" jsonschema:"Exact image reference expected to be ready"`
}

type StartWork struct {
	RequestKey  string                 `json:"request_key" jsonschema:"Stable client-generated key used to retry this start"`
	Title       string                 `json:"title"`
	Repository  string                 `json:"repository" jsonschema:"Project-local repository identifier such as core or frontend"`
	Branch      string                 `json:"branch"`
	TaskRef     string                 `json:"task_ref,omitempty" jsonschema:"Ticket or task reference shared by work items across repositories"`
	Paths       []string               `json:"paths" jsonschema:"Exact repository-relative paths planned for editing"`
	AfterWorkID int64                  `json:"after_work_id,omitempty"`
	AfterDeploy *DeploymentRequirement `json:"after_deploy,omitempty"`
}

type Work struct {
	StartWork
	ID                 int64      `json:"id"`
	Owner              string     `json:"owner"`
	ParkedFrom         string     `json:"parked_from,omitempty"`
	RequestFingerprint string     `json:"request_fingerprint"`
	Status             string     `json:"status"`
	Note               string     `json:"note,omitempty"`
	ChangedPaths       []string   `json:"changed_paths,omitempty"`
	WaitingForReplyTo  int64      `json:"waiting_for_reply_to,omitempty"`
	UpdatedAt          time.Time  `json:"updated_at"`
	ClaimUntil         *time.Time `json:"claim_until,omitempty"`
}

type WorkView struct {
	Work
	CanStart bool     `json:"can_start"`
	Blockers []string `json:"blockers,omitempty"`
}

type UpdateWork struct {
	ID             int64     `json:"id"`
	Status         string    `json:"status" jsonschema:"Use working to claim or renew, blocked to pause, done to complete, or cancelled"`
	Note           string    `json:"note,omitempty"`
	Paths          *[]string `json:"paths,omitempty" jsonschema:"Replace planned paths if work expands. Acquires changed scope atomically."`
	WaitForReplyTo *int64    `json:"wait_for_reply_to,omitempty" jsonschema:"An owned direct question ID to wait for, or zero to clear the dependency"`
	ChangedPaths   *[]string `json:"changed_paths,omitempty" jsonschema:"Observed paths from this worktree, as reported by the agent"`
}

func (s *Store) StartWork(ctx context.Context, who Principal, input StartWork) (WorkView, error) {
	if err := mustText(input.Title, "title", 240); err != nil {
		return WorkView{}, err
	}
	if !slugPattern.MatchString(input.Repository) || !slugPattern.MatchString(input.RequestKey) {
		return WorkView{}, InputError("repository and request_key must be lowercase identifiers")
	}
	if err := mustText(input.Branch, "branch", 180); err != nil {
		return WorkView{}, err
	}
	if len(input.TaskRef) > 160 || strings.ContainsRune(input.TaskRef, 0) || input.AfterWorkID < 0 {
		return WorkView{}, InputError("invalid task_ref or after_work_id")
	}
	paths, err := cleanPaths(input.Paths)
	if err != nil {
		return WorkView{}, err
	}
	input.Paths = paths
	if input.AfterDeploy != nil {
		if err := validateTarget(input.AfterDeploy.Service, input.AfterDeploy.Environment, input.AfterDeploy.Revision); err != nil {
			return WorkView{}, err
		}
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return WorkView{}, err
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(raw))
	return change(ctx, s, who, func(state *projectState, now time.Time) (WorkView, error) {
		for _, existing := range state.Work {
			if existing.Owner == who.Address() && existing.RequestKey == input.RequestKey {
				if existing.RequestFingerprint != fingerprint {
					return WorkView{}, InputError("request_key already identifies different work")
				}
				return state.workView(now, existing), nil
			}
		}
		if input.AfterWorkID != 0 {
			if _, exists := state.Work[input.AfterWorkID]; !exists {
				return WorkView{}, InputError("prerequisite work was not found in this project")
			}
		}
		work := Work{StartWork: input, ID: state.Cursor + 1, Owner: who.Address(), Status: "blocked", UpdatedAt: now, RequestFingerprint: fingerprint}
		if len(state.blockers(now, work)) == 0 {
			work.Status = "working"
			until := now.Add(claimDuration)
			work.ClaimUntil = &until
		}
		state.Work[work.ID] = work
		state.event(now, "work.started", who.Address(), work.ID, "")
		return state.workView(now, work), nil
	})
}

func (s *Store) UpdateWork(ctx context.Context, who Principal, input UpdateWork) (WorkView, error) {
	if len(input.Note) > 2000 || input.ID < 1 {
		return WorkView{}, InputError("a valid work ID and a note of at most 2000 bytes are required")
	}
	switch input.Status {
	case "working", "blocked", "done", "cancelled":
	default:
		return WorkView{}, InputError("status must be working, blocked, done, or cancelled")
	}
	return change(ctx, s, who, func(state *projectState, now time.Time) (WorkView, error) {
		work, found := state.Work[input.ID]
		if !found {
			return WorkView{}, InputError("work item not found")
		}
		if work.Owner != who.Address() && !(who.AgentID != "" && work.Owner == who.Username && work.Status == "blocked" && work.ParkedFrom != "") {
			return WorkView{}, ErrForbidden
		}
		if work.Status == "done" || work.Status == "cancelled" {
			if input.Status == work.Status {
				return state.workView(now, work), nil
			}
			return WorkView{}, InputError("completed or cancelled work is final")
		}
		candidate := work
		candidate.Owner = who.Address()
		candidate.ParkedFrom = ""
		if input.Paths != nil {
			var err error
			candidate.Paths, err = cleanPaths(*input.Paths)
			if err != nil {
				return WorkView{}, err
			}
		}
		if input.ChangedPaths != nil {
			var err error
			candidate.ChangedPaths, err = cleanPaths(*input.ChangedPaths)
			if err != nil {
				return WorkView{}, err
			}
		}
		if input.WaitForReplyTo != nil {
			questionID := *input.WaitForReplyTo
			if questionID < 0 {
				return WorkView{}, InputError("wait_for_reply_to must be a nonnegative message ID")
			}
			if questionID > 0 {
				index := slices.IndexFunc(state.Messages, func(message Message) bool {
					return message.ID == questionID && message.From == who.Address() &&
						message.To != "" && message.WorkID == work.ID
				})
				if index < 0 {
					return WorkView{}, InputError("the question must be addressed to a teammate and linked to this work item")
				}
			}
			candidate.WaitingForReplyTo = questionID
		}
		if input.Status == "working" || input.Status == "done" {
			blockers := state.blockers(now, candidate)
			if len(blockers) != 0 {
				return WorkView{}, InputError(strings.Join(blockers, "; "))
			}
		}
		if input.Status == "done" && !work.claimActive(now) {
			return WorkView{}, InputError("reacquire the work before completing it")
		}
		candidate.Status = input.Status
		candidate.UpdatedAt = now
		if input.Note != "" {
			candidate.Note = input.Note
		}
		candidate.ClaimUntil = nil
		if candidate.Status == "working" {
			until := now.Add(claimDuration)
			candidate.ClaimUntil = &until
		}
		state.Work[work.ID] = candidate
		state.event(now, "work.updated", who.Address(), candidate.ID, "")
		return state.workView(now, candidate), nil
	})
}

func cleanPaths(values []string) ([]string, error) {
	if len(values) > 150 {
		return nil, InputError("a work item can claim at most 150 paths")
	}
	normalized := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if len(value) == 0 || len(value) > 400 || strings.ContainsAny(value, "\\\x00*?[]") || path.IsAbs(value) ||
			path.Clean(value) != value || value == "." || value == ".." || strings.HasPrefix(value, "../") {
			return nil, InputError("use exact, normalized repository-relative file paths")
		}
		normalized = append(normalized, value)
	}
	slices.Sort(normalized)
	return slices.Compact(normalized), nil
}

func (w Work) claimActive(now time.Time) bool {
	return w.Status == "working" && w.ClaimUntil != nil && w.ClaimUntil.After(now)
}

func (p *projectState) workView(now time.Time, work Work) WorkView {
	view := WorkView{Work: work}
	if work.Status == "cancelled" || work.Status == "done" {
		return view
	}
	view.Blockers = p.blockers(now, work)
	if work.Status == "working" && !work.claimActive(now) {
		view.Status = "expired"
	}
	view.CanStart = !work.claimActive(now) && len(view.Blockers) == 0
	return view
}

func (p *projectState) blockers(now time.Time, work Work) []string {
	var blockers []string
	if work.AfterWorkID != 0 && p.Work[work.AfterWorkID].Status != "done" {
		blockers = append(blockers, fmt.Sprintf("work %d is not done", work.AfterWorkID))
	}
	if work.WaitingForReplyTo != 0 {
		replied := slices.ContainsFunc(p.Messages, func(message Message) bool {
			return message.ReplyTo == work.WaitingForReplyTo && message.From != work.Owner
		})
		if !replied {
			blockers = append(blockers, fmt.Sprintf("waiting for reply to message %d", work.WaitingForReplyTo))
		}
	}
	if target := work.AfterDeploy; target != nil {
		environment := p.Environments[targetKey(target.Service, target.Environment)].view(now)
		if environment.State != "ready" || environment.Revision != target.Revision {
			blockers = append(blockers, fmt.Sprintf("%s/%s has not confirmed %s ready", target.Service, target.Environment, target.Revision))
		}
	}
	for _, other := range p.Work {
		if other.ID == work.ID || other.Repository != work.Repository || !other.claimActive(now) {
			continue
		}
		for _, file := range work.Paths {
			if slices.Contains(other.Paths, file) {
				blockers = append(blockers, fmt.Sprintf("%s is claimed by %s on work %d", file, other.Owner, other.ID))
			}
		}
	}
	slices.Sort(blockers)
	return blockers
}
