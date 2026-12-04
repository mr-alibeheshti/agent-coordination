package coord

import (
	"context"
	"encoding/json"
	"slices"
	"time"
)

type Event struct {
	ID         int64     `json:"id"`
	Kind       string    `json:"kind"`
	Actor      string    `json:"actor"`
	ObjectID   int64     `json:"object_id,omitempty"`
	Target     string    `json:"target,omitempty"`
	ProjectTag string    `json:"project_tag,omitempty"`
	TaskRef    string    `json:"task_ref,omitempty"`
	WorkID     int64     `json:"work_id,omitempty"`
	At         time.Time `json:"at"`
}

type loggedEvent struct {
	Event
	Recipients []string `json:"recipients,omitempty"`
}

type projectState struct {
	dirty         bool
	Cursor        int64                          `json:"cursor"`
	Work          map[int64]Work                 `json:"work"`
	Messages      []Message                      `json:"messages"`
	Deployments   map[int64]Deployment           `json:"deployments"`
	DeployNotices map[int64]DeployNotice         `json:"deploy_notices,omitempty"`
	Environments  map[string]ObservedEnvironment `json:"environments"`
	Events        []loggedEvent                  `json:"events"`
}

func decodeState(raw []byte) (projectState, error) {
	state := projectState{
		Work: make(map[int64]Work), Deployments: make(map[int64]Deployment),
		Environments: make(map[string]ObservedEnvironment), DeployNotices: make(map[int64]DeployNotice),
	}
	err := json.Unmarshal(raw, &state)
	return state, err
}

func (p *projectState) event(now time.Time, kind, actor string, id int64, target string) {
	p.appendEvent(Event{Kind: kind, Actor: actor, ObjectID: id, Target: target, At: now}, nil)
}

func (p *projectState) appendEvent(event Event, recipients []string) {
	p.Cursor++
	event.ID = p.Cursor
	p.Events = append(p.Events, loggedEvent{Event: event, Recipients: recipients})
	if len(p.Events) > 1024 {
		p.Events = p.Events[len(p.Events)-1024:]
	}
}

func (event loggedEvent) visibleTo(who Principal) bool {
	if len(event.Recipients) == 0 {
		return who.followsProjectTag(event.ProjectTag, event.Actor)
	}
	return slices.ContainsFunc(event.Recipients, who.canReadAddress)
}

type Snapshot struct {
	You                  Principal         `json:"you"`
	YourAddress          string            `json:"your_address"`
	Members              []Principal       `json:"members"`
	Agents               []AgentInfo       `json:"agents"`
	Cursor               int64             `json:"cursor"`
	Work                 []WorkView        `json:"work"`
	Environments         []EnvironmentView `json:"environments"`
	Deployments          []Deployment      `json:"deployments"`
	DeployNotices        []DeployNotice    `json:"deploy_notices,omitempty"`
	RecentMessages       []Message         `json:"recent_messages"`
	RecentMessageHeaders []MessageHeader   `json:"recent_message_headers,omitempty"`
}

func (s *Store) Snapshot(ctx context.Context, who Principal) (Snapshot, error) {
	state, err := s.read(ctx, who.Project)
	if err != nil {
		return Snapshot{}, err
	}
	rows, err := s.db.Query(ctx, "SELECT username, display_name, role FROM agentcoord_users WHERE project=$1 AND enabled AND role='agent' ORDER BY username", who.Project)
	if err != nil {
		return Snapshot{}, err
	}
	defer rows.Close()
	now := s.now().UTC()
	out := Snapshot{
		You: who, YourAddress: who.Address(), Cursor: state.Cursor, Work: make([]WorkView, 0),
		Environments: make([]EnvironmentView, 0), Deployments: make([]Deployment, 0),
		Members: make([]Principal, 0), RecentMessages: make([]Message, 0),
		DeployNotices: state.activeDeployNotices("", "", now),
	}
	recent := state.messages(who, ReadMessages{Limit: 15})
	if who.AgentID == "" {
		out.RecentMessages = recent
	} else {
		out.RecentMessageHeaders = messageHeaders(recent)
	}
	for rows.Next() {
		member := Principal{Project: who.Project}
		if err := rows.Scan(&member.Username, &member.DisplayName, &member.Role); err != nil {
			return Snapshot{}, err
		}
		out.Members = append(out.Members, member)
	}
	if err := rows.Err(); err != nil {
		return Snapshot{}, err
	}
	rows.Close()
	agents, err := s.db.Query(ctx, `SELECT u.username, u.display_name, a.id, a.label, a.project_tags, a.expires_at
		FROM agentcoord_agents a JOIN agentcoord_users u USING (username)
		WHERE u.project=$1 AND u.enabled AND a.expires_at>now() ORDER BY a.username, a.label, a.id`, who.Project)
	if err != nil {
		return Snapshot{}, err
	}
	defer agents.Close()
	out.Agents = make([]AgentInfo, 0)
	for agents.Next() {
		agent := AgentInfo{Principal: Principal{Project: who.Project, Role: RoleAgent}}
		if err := agents.Scan(&agent.Username, &agent.DisplayName, &agent.AgentID, &agent.AgentLabel, &agent.ProjectTags, &agent.ExpiresAt); err != nil {
			return Snapshot{}, err
		}
		agent.Address = agent.Principal.Address()
		out.Agents = append(out.Agents, agent)
	}
	if err := agents.Err(); err != nil {
		return Snapshot{}, err
	}
	for _, work := range state.Work {
		out.Work = append(out.Work, state.workView(now, work))
	}
	slices.SortFunc(out.Work, func(a, b WorkView) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	for _, environment := range state.Environments {
		out.Environments = append(out.Environments, environment.view(now))
	}
	slices.SortFunc(out.Environments, func(a, b EnvironmentView) int {
		return a.ObservedAt.Compare(b.ObservedAt) * -1
	})
	for _, deployment := range state.Deployments {
		out.Deployments = append(out.Deployments, deployment)
	}
	slices.SortFunc(out.Deployments, func(a, b Deployment) int { return b.RequestedAt.Compare(a.RequestedAt) })
	if len(out.Deployments) > 50 {
		// Keep open requests independently of the amount of recent history.
		recent := slices.Clone(out.Deployments[:50])
		for _, deployment := range out.Deployments[50:] {
			if deployment.State == "granted" || deployment.State == "queued" {
				recent = append(recent, deployment)
			}
		}
		out.Deployments = recent
	}
	return out, nil
}

type WaitInput struct {
	After   int64 `json:"after" jsonschema:"Cursor returned by project_status or a previous wait"`
	WorkID  int64 `json:"work_id,omitempty" jsonschema:"An optional blocked work item, check for eligibility while waiting"`
	Seconds int   `json:"seconds,omitempty" jsonschema:"Maximum wait in seconds, 1 to 20, defaults to 15"`
}

type Updates struct {
	Cursor  int64     `json:"cursor"`
	Events  []Event   `json:"events"`
	Work    *WorkView `json:"work,omitempty"`
	Refresh bool      `json:"refresh,omitempty"`
}

func (s *Store) Wait(ctx context.Context, who Principal, input WaitInput) (Updates, error) {
	if input.Seconds == 0 {
		input.Seconds = 15
	}
	if input.Seconds < 1 || input.Seconds > 20 || input.After < 0 || input.WorkID < 0 {
		return Updates{}, InputError("wait accepts a nonnegative cursor and work ID and a timeout from 1 to 20 seconds")
	}
	deadline := time.NewTimer(time.Duration(input.Seconds) * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	cursor := input.After
	for {
		state, err := s.read(ctx, who.Project)
		if err != nil {
			return Updates{}, err
		}
		out := Updates{Cursor: state.Cursor, Events: make([]Event, 0)}
		if cursor > state.Cursor || (len(state.Events) > 0 && cursor < state.Events[0].ID-1) {
			out.Refresh = true
		}
		for _, event := range state.Events {
			if event.ID > cursor && event.visibleTo(who) {
				out.Events = append(out.Events, event.Event)
			}
		}
		if input.WorkID > 0 {
			work, ok := state.Work[input.WorkID]
			if !ok {
				return Updates{}, InputError("work item not found")
			}
			view := state.workView(s.now().UTC(), work)
			out.Work = &view
		}
		if len(out.Events) != 0 || out.Refresh || (out.Work != nil && out.Work.CanStart) {
			return out, nil
		}
		cursor = state.Cursor
		select {
		case <-ctx.Done():
			return Updates{}, ctx.Err()
		case <-deadline.C:
			return out, nil
		case <-ticker.C:
		}
	}
}
