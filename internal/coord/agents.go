package coord

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const agentLifetime = 3 * time.Minute

var projectTagPattern = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{M}\p{N}._-]{0,79}$`)

func normalizeProjectTag(value string) (string, error) {
	tag := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(value), "#"))
	if !projectTagPattern.MatchString(tag) {
		return "", InputError("project_tag must be a tag of up to 80 characters, using letters, numbers, dots, hyphens or underscores")
	}
	return tag, nil
}

type SetAgentProjects struct {
	ProjectTags []string `json:"project_tags" jsonschema:"Tags this temporary agent follows. Replaces its current list, up to 20 tags. An empty list clears it."`
}

type CreateAgent struct {
	Label string `json:"label"`
}

type AgentInfo struct {
	Principal
	Address   string    `json:"address"`
	ExpiresAt time.Time `json:"expires_at"`
}

type AgentGrant struct {
	AgentInfo
	Token string `json:"token"`
}

type AgentFinished struct {
	Address  string `json:"address"`
	Finished bool   `json:"finished"`
}

func (s *Store) CreateAgent(ctx context.Context, owner Principal, in CreateAgent) (AgentGrant, error) {
	if owner.Role != RoleAgent || owner.AgentID != "" {
		return AgentGrant{}, ErrForbidden
	}
	label := strings.TrimSpace(in.Label)
	if err := mustText(label, "agent label", 100); err != nil {
		return AgentGrant{}, err
	}
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return AgentGrant{}, err
	}
	token, err := secret()
	if err != nil {
		return AgentGrant{}, err
	}
	digest := sha256.Sum256([]byte(token))
	agent := owner
	agent.AgentID = hex.EncodeToString(random)
	agent.AgentLabel = label
	return changeTx(ctx, s, owner, func(tx pgx.Tx, state *projectState, now time.Time) (AgentGrant, error) {
		var enabled bool
		if err := tx.QueryRow(ctx, "SELECT enabled FROM agentcoord_users WHERE username=$1 FOR UPDATE", owner.Username).Scan(&enabled); err != nil {
			return AgentGrant{}, err
		}
		if !enabled {
			return AgentGrant{}, ErrUnauthorized
		}
		expires := now.Add(agentLifetime)
		if _, err := tx.Exec(ctx, "INSERT INTO agentcoord_agents (id, username, label, token_hash, expires_at) VALUES ($1,$2,$3,$4,$5)",
			agent.AgentID, owner.Username, label, digest[:], expires); err != nil {
			return AgentGrant{}, err
		}
		state.event(now, "agent.created", agent.Address(), 0, "")
		return AgentGrant{AgentInfo: AgentInfo{Principal: agent, Address: agent.Address(), ExpiresAt: expires}, Token: token}, nil
	})
}

func (s *Store) AgentHeartbeat(ctx context.Context, who Principal) (AgentInfo, error) {
	if who.AgentID == "" {
		return AgentInfo{}, ErrForbidden
	}
	expires := s.now().UTC().Add(agentLifetime)
	tag, err := s.db.Exec(ctx, "UPDATE agentcoord_agents SET expires_at=$3 WHERE id=$1 AND username=$2 AND expires_at>now()",
		who.AgentID, who.Username, expires)
	if err != nil {
		return AgentInfo{}, err
	}
	if tag.RowsAffected() != 1 {
		return AgentInfo{}, ErrUnauthorized
	}
	return AgentInfo{Principal: who, Address: who.Address(), ExpiresAt: expires}, nil
}

func (s *Store) AgentLabel(ctx context.Context, who Principal, in CreateAgent) (AgentInfo, error) {
	if who.AgentID == "" {
		return AgentInfo{}, ErrForbidden
	}
	label := strings.TrimSpace(in.Label)
	if err := mustText(label, "agent label", 100); err != nil {
		return AgentInfo{}, err
	}
	var expires time.Time
	err := s.db.QueryRow(ctx, `UPDATE agentcoord_agents SET label=$3
		WHERE id=$1 AND username=$2 AND expires_at>now() RETURNING expires_at`,
		who.AgentID, who.Username, label).Scan(&expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentInfo{}, ErrUnauthorized
	}
	if err != nil {
		return AgentInfo{}, err
	}
	who.AgentLabel = label
	return AgentInfo{Principal: who, Address: who.Address(), ExpiresAt: expires}, nil
}

func (s *Store) SetAgentProjects(ctx context.Context, who Principal, in SetAgentProjects) (AgentInfo, error) {
	if who.AgentID == "" {
		return AgentInfo{}, ErrForbidden
	}
	if len(in.ProjectTags) > 20 {
		return AgentInfo{}, InputError("an agent can follow up to 20 project tags")
	}
	tags := make([]string, 0, len(in.ProjectTags))
	for _, value := range in.ProjectTags {
		tag, err := normalizeProjectTag(value)
		if err != nil {
			return AgentInfo{}, err
		}
		if !slices.Contains(tags, tag) {
			tags = append(tags, tag)
		}
	}
	var expires time.Time
	err := s.db.QueryRow(ctx, `UPDATE agentcoord_agents SET project_tags=$3
		WHERE id=$1 AND username=$2 AND expires_at>now() RETURNING label, expires_at`,
		who.AgentID, who.Username, tags).Scan(&who.AgentLabel, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentInfo{}, ErrUnauthorized
	}
	if err != nil {
		return AgentInfo{}, err
	}
	who.ProjectTags = tags
	return AgentInfo{Principal: who, Address: who.Address(), ExpiresAt: expires}, nil
}

func (s *Store) FinishAgent(ctx context.Context, who Principal) (AgentFinished, error) {
	if who.AgentID == "" {
		return AgentFinished{}, ErrForbidden
	}
	return s.retireAgent(ctx, who, false)
}

func (s *Store) ReapAgents(ctx context.Context) error {
	rows, err := s.db.Query(ctx, `SELECT a.id, a.username, u.project FROM agentcoord_agents a
		JOIN agentcoord_users u USING (username) WHERE a.expires_at <= now() ORDER BY a.expires_at LIMIT 100`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var agents []Principal
	for rows.Next() {
		var agent Principal
		if err := rows.Scan(&agent.AgentID, &agent.Username, &agent.Project); err != nil {
			return err
		}
		agents = append(agents, agent)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, agent := range agents {
		if _, err := s.retireAgent(ctx, agent, true); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) retireAgent(ctx context.Context, who Principal, expiredOnly bool) (AgentFinished, error) {
	// The parent transaction locks the project. Expiry and deletion are rechecked
	// in that same transaction, and cannot race a write by the retiring agent.
	return changeTx(ctx, s, Principal{Project: who.Project}, func(tx pgx.Tx, state *projectState, now time.Time) (AgentFinished, error) {
		out := AgentFinished{Address: who.Address()}
		tag, err := tx.Exec(ctx, `DELETE FROM agentcoord_agents WHERE id=$1 AND username=$2
			AND (NOT $3 OR expires_at <= now())`, who.AgentID, who.Username, expiredOnly)
		if err != nil {
			return out, err
		}
		if tag.RowsAffected() != 1 {
			return out, nil
		}
		for id, work := range state.Work {
			if work.Owner != out.Address || work.Status == "done" || work.Status == "cancelled" {
				continue
			}
			work.ParkedFrom = work.Owner
			work.Owner = who.Username
			work.Status = "blocked"
			work.ClaimUntil = nil
			work.WaitingForReplyTo = 0
			work.UpdatedAt = now
			state.Work[id] = work
			state.event(now, "work.parked", out.Address, id, "")
		}
		for id, deployment := range state.Deployments {
			if deployment.Owner == out.Address && deployment.State == "queued" {
				deployment.State = "cancelled"
				deployment.Reason = "agent session ended while its request was queued"
				deployment.CompletedAt = &now
				state.Deployments[id] = deployment
				state.event(now, "deployment.cancelled", out.Address, id, targetKey(deployment.Service, deployment.Environment))
			}
		}
		state.event(now, "agent.finished", out.Address, 0, "")
		out.Finished = true
		return out, nil
	})
}
