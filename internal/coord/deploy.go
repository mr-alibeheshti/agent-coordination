package coord

import (
	"context"
	"strings"
	"time"
)

const observationLifetime = 90 * time.Second

type Observation struct {
	Service     string    `json:"service"`
	Environment string    `json:"environment"`
	State       string    `json:"state" jsonschema:"ready, progressing, failed, or unknown"`
	Revision    string    `json:"revision,omitempty" jsonschema:"Observed full image reference (the desired image during a rollout)"`
	Source      string    `json:"source"`
	Detail      string    `json:"detail,omitempty"`
	ObservedAt  time.Time `json:"observed_at"`
}

type ObservedEnvironment struct {
	Observation
	Reporter          string     `json:"reporter"`
	LastReadyRevision string     `json:"last_ready_revision,omitempty"`
	LastReadyAt       *time.Time `json:"last_ready_at,omitempty"`
}

type EnvironmentView struct {
	ObservedEnvironment
	Fresh bool `json:"fresh"`
}

type RequestDeploy struct {
	RequestKey       string `json:"request_key" jsonschema:"Stable identifier reused to check this request or retry it"`
	Service          string `json:"service"`
	Environment      string `json:"environment"`
	Revision         string `json:"revision" jsonschema:"Exact target image (prefer an immutable digest)"`
	ExpectedPrevious string `json:"expected_previous,omitempty" jsonschema:"Ready image recorded before preparing this rollout. Required for new requests and fixed for this request key."`
	WorkID           int64  `json:"work_id,omitempty"`
}

type Deployment struct {
	RequestDeploy
	ID               int64      `json:"id"`
	Owner            string     `json:"owner"`
	State            string     `json:"state"`
	Reason           string     `json:"reason,omitempty"`
	ObservedRevision string     `json:"observed_revision,omitempty" jsonschema:"Ready image observed when the request was evaluated"`
	RequestedAt      time.Time  `json:"requested_at"`
	GrantedAt        *time.Time `json:"granted_at,omitempty"`
	CompletedAt      *time.Time `json:"completed_at,omitempty"`
}

type DeployResult struct {
	Deployment
	NewGrant   bool           `json:"new_grant,omitempty"`
	BlockedBy  int64          `json:"blocked_by,omitempty"`
	WaitingFor string         `json:"waiting_for,omitempty"`
	Notices    []DeployNotice `json:"notices,omitempty"`
}

func targetKey(service, environment string) string { return service + "/" + environment }

func validateTarget(service, environment, revision string) error {
	if !slugPattern.MatchString(service) || !slugPattern.MatchString(environment) {
		return InputError("service and environment must be lowercase identifiers")
	}
	if len(revision) > 400 || strings.ContainsAny(revision, "\x00 \r\n\t") {
		return InputError("use an image reference of up to 400 bytes without spaces")
	}
	return nil
}

func (e ObservedEnvironment) view(now time.Time) EnvironmentView {
	out := EnvironmentView{ObservedEnvironment: e}
	out.Fresh = !e.ObservedAt.IsZero() && now.Sub(e.ObservedAt) <= observationLifetime
	if !out.Fresh {
		out.State = "unknown"
		out.Detail = "no recent deployment observation"
	}
	return out
}

func (s *Store) Observe(ctx context.Context, who Principal, input Observation) (EnvironmentView, error) {
	if who.Role != RoleReporter {
		return EnvironmentView{}, ErrForbidden
	}
	if err := validateTarget(input.Service, input.Environment, input.Revision); err != nil {
		return EnvironmentView{}, err
	}
	if input.State != "ready" && input.State != "progressing" && input.State != "failed" && input.State != "unknown" {
		return EnvironmentView{}, InputError("state must be ready, progressing, failed, or unknown")
	}
	if input.State != "unknown" && input.Revision == "" {
		return EnvironmentView{}, InputError("an observed revision is required for a known state")
	}
	if err := mustText(input.Source, "source", 500); err != nil {
		return EnvironmentView{}, err
	}
	if len(input.Detail) > 2000 {
		return EnvironmentView{}, InputError("detail must be at most 2000 bytes")
	}
	return change(ctx, s, who, func(state *projectState, now time.Time) (EnvironmentView, error) {
		if input.ObservedAt.IsZero() || input.ObservedAt.After(now.Add(10*time.Second)) || now.Sub(input.ObservedAt) > observationLifetime {
			return EnvironmentView{}, InputError("observation timestamp is outside the accepted window")
		}
		input.ObservedAt = input.ObservedAt.UTC()
		key := targetKey(input.Service, input.Environment)
		previous := state.Environments[key]
		if !input.ObservedAt.After(previous.ObservedAt) {
			return previous.view(now), nil
		}
		current := ObservedEnvironment{Observation: input, Reporter: who.Address(), LastReadyRevision: previous.LastReadyRevision, LastReadyAt: previous.LastReadyAt}
		if input.State == "ready" {
			current.LastReadyRevision = input.Revision
			current.LastReadyAt = &input.ObservedAt
		}
		state.Environments[key] = current
		state.dirty = true
		if previous.State != input.State || previous.Revision != input.Revision || !previous.view(now).Fresh {
			state.event(now, "environment.observed", who.Address(), 0, key)
		}
		if input.State == "ready" || input.State == "failed" {
			for id, deployment := range state.Deployments {
				if deployment.State != "granted" || deployment.Service != input.Service ||
					deployment.Environment != input.Environment || deployment.Revision != input.Revision ||
					deployment.GrantedAt == nil || input.ObservedAt.Before(*deployment.GrantedAt) {
					continue
				}
				deployment.State = "succeeded"
				if input.State == "failed" {
					deployment.State = "failed"
				}
				deployment.Reason = input.Detail
				deployment.CompletedAt = &now
				state.Deployments[id] = deployment
				state.event(now, "deployment."+deployment.State, who.Address(), id, key)
			}
		}
		return current.view(now), nil
	})
}

func (s *Store) RequestDeploy(ctx context.Context, who Principal, input RequestDeploy) (DeployResult, error) {
	if err := validateTarget(input.Service, input.Environment, input.Revision); err != nil {
		return DeployResult{}, err
	}
	if err := validateTarget(input.Service, input.Environment, input.ExpectedPrevious); err != nil {
		return DeployResult{}, err
	}
	if input.Revision == "" || !slugPattern.MatchString(input.RequestKey) || input.WorkID < 0 {
		return DeployResult{}, InputError("a target revision, valid request_key, and nonnegative work_id are required")
	}
	return change(ctx, s, who, func(state *projectState, now time.Time) (DeployResult, error) {
		key := targetKey(input.Service, input.Environment)
		var own Deployment
		for _, current := range state.Deployments {
			if current.Owner == who.Address() && current.RequestKey == input.RequestKey {
				if current.RequestDeploy != input {
					return DeployResult{}, InputError("request_key already identifies a different deployment request")
				}
				own = current
				break
			}
		}
		if own.ID == 0 {
			if input.ExpectedPrevious == "" {
				return DeployResult{}, InputError("new requests require expected_previous from before rollout preparation")
			}
			if input.WorkID > 0 {
				work, exists := state.Work[input.WorkID]
				if !exists || work.Owner != who.Address() {
					return DeployResult{}, InputError("associated work must exist and belong to your account")
				}
			}
			own = Deployment{RequestDeploy: input, ID: state.Cursor + 1, Owner: who.Address(), State: "queued", RequestedAt: now}
			state.Deployments[own.ID] = own
			state.event(now, "deployment.queued", who.Address(), own.ID, key)
		}
		out := DeployResult{Deployment: own, Notices: state.activeDeployNotices(input.Service, input.Environment, now)}
		if own.State != "queued" {
			return out, nil
		}
		var previous int64
		for id, current := range state.Deployments {
			if current.Service != input.Service || current.Environment != input.Environment {
				continue
			}
			if current.State == "granted" {
				out.BlockedBy, out.WaitingFor = id, "an active deployment"
				return out, nil
			}
			if current.State == "queued" && id < own.ID && (previous == 0 || id < previous) {
				previous = id
			}
		}
		if previous != 0 {
			out.BlockedBy, out.WaitingFor = previous, "an earlier deployment request"
			return out, nil
		}
		view := state.Environments[key].view(now)
		if view.State != "ready" {
			out.WaitingFor = "a fresh, ready environment observation"
			return out, nil
		}
		own.ObservedRevision = view.Revision
		switch {
		case view.Revision == input.Revision:
			own.State = "succeeded"
			own.Reason = "target is already observed ready"
			own.CompletedAt = &now
		case input.ExpectedPrevious != view.Revision:
			own.State = "stale_base"
			own.Reason = "expected previous image differs from the currently observed ready image"
			own.CompletedAt = &now
		default:
			own.State = "granted"
			own.GrantedAt = &now
		}
		state.Deployments[own.ID] = own
		state.event(now, "deployment."+own.State, who.Address(), own.ID, key)
		out.Deployment = own
		out.NewGrant = own.State == "granted"
		return out, nil
	})
}

func (s *Store) CancelDeploy(ctx context.Context, who Principal, id int64) (Deployment, error) {
	return s.endDeploy(ctx, who, id, "", false)
}

func (s *Store) ResolveDeploy(ctx context.Context, project string, id int64, reason string) (Deployment, error) {
	if err := mustText(reason, "reason", 1000); err != nil {
		return Deployment{}, err
	}
	return s.endDeploy(ctx, Principal{Project: project, Username: "operator"}, id, reason, true)
}

func (s *Store) endDeploy(ctx context.Context, who Principal, id int64, reason string, operator bool) (Deployment, error) {
	actor := who.Address()
	return change(ctx, s, who, func(state *projectState, now time.Time) (Deployment, error) {
		deployment, found := state.Deployments[id]
		if !found {
			return Deployment{}, InputError("deployment request not found")
		}
		if !operator && deployment.Owner != actor {
			return Deployment{}, ErrForbidden
		}
		if deployment.State != "queued" && !(operator && deployment.State == "granted") {
			return Deployment{}, InputError("only a queued request or an acknowledged active request can be resolved")
		}
		key := targetKey(deployment.Service, deployment.Environment)
		if deployment.State == "granted" {
			current := state.Environments[key].view(now)
			if current.State != "ready" || deployment.GrantedAt == nil || !current.ObservedAt.After(*deployment.GrantedAt) {
				return Deployment{}, InputError("operator resolution requires a fresh ready observation after the grant")
			}
		}
		deployment.State = "cancelled"
		deployment.Reason = reason
		deployment.CompletedAt = &now
		state.Deployments[id] = deployment
		state.event(now, "deployment.cancelled", actor, id, key)
		return deployment, nil
	})
}
