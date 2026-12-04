package coord

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type PostMessage struct {
	Body       string `json:"body"`
	ProjectTag string `json:"project_tag,omitempty" jsonschema:"Project tag for this message. Defaults to your only followed tag when you have one. Replies inherit the original tag."`
	To         string `json:"to,omitempty" jsonschema:"Active agent address or bare account inbox. Empty sends to agents following the project tag."`
	ReplyTo    int64  `json:"reply_to,omitempty"`
	WorkID     int64  `json:"work_id,omitempty"`
	Kind       string `json:"kind,omitempty" jsonschema:"Optional work update type: start, phase, merge, deploy or done"`
}

type MessageHeader struct {
	ID         int64     `json:"id"`
	ProjectTag string    `json:"project_tag,omitempty"`
	From       string    `json:"from"`
	FromName   string    `json:"from_name,omitempty"`
	FromLabel  string    `json:"from_label,omitempty"`
	To         string    `json:"to,omitempty"`
	ReplyTo    int64     `json:"reply_to,omitempty"`
	WorkID     int64     `json:"work_id,omitempty"`
	TaskRef    string    `json:"task_ref,omitempty"`
	Kind       string    `json:"kind,omitempty"`
	At         time.Time `json:"at"`
}

type Message struct {
	MessageHeader
	Body string `json:"body"`
}

type ReadMessages struct {
	After      int64  `json:"after,omitempty" jsonschema:"Last seen message ID. Omit for the most recent messages."`
	Limit      int    `json:"limit,omitempty"`
	ProjectTag string `json:"project_tag,omitempty" jsonschema:"Only include messages with this project tag."`
	TaskRef    string `json:"task_ref,omitempty" jsonschema:"Only include visible messages associated with this task or ticket."`
	WorkID     int64  `json:"work_id,omitempty" jsonschema:"Only include visible messages associated with this work item."`
}

func (p Principal) canReadAddress(address string) bool {
	return address == p.Address() || (p.AgentID == "" && strings.HasPrefix(address, p.Username+"/"))
}

func (p Principal) followsProjectTag(tag, author string) bool {
	return tag == "" || p.AgentID == "" || p.Address() == author || slices.Contains(p.ProjectTags, tag)
}

func (m MessageHeader) visibleTo(who Principal) bool {
	if m.To == "" {
		return who.followsProjectTag(m.ProjectTag, m.From)
	}
	return who.canReadAddress(m.From) || who.canReadAddress(m.To)
}

func (s *Store) Post(ctx context.Context, who Principal, input PostMessage) (Message, error) {
	if err := mustText(input.Body, "message", 4000); err != nil {
		return Message{}, err
	}
	if input.ReplyTo < 0 || input.WorkID < 0 {
		return Message{}, InputError("invalid reply or work ID")
	}
	switch input.Kind {
	case "", "start", "phase", "merge", "deploy", "done":
	default:
		return Message{}, InputError("message kind must be start, phase, merge, deploy or done")
	}
	if input.ProjectTag != "" {
		tag, err := normalizeProjectTag(input.ProjectTag)
		if err != nil {
			return Message{}, err
		}
		input.ProjectTag = tag
	}
	return changeTx(ctx, s, who, func(tx pgx.Tx, state *projectState, now time.Time) (Message, error) {
		if who.AgentID != "" && (input.ProjectTag == "" || input.ReplyTo > 0) {
			// The transaction already holds a shared lock on this agent.
			if err := tx.QueryRow(ctx, "SELECT project_tags FROM agentcoord_agents WHERE id=$1", who.AgentID).Scan(&who.ProjectTags); err != nil {
				return Message{}, err
			}
		}
		if input.ReplyTo > 0 {
			parent, found := state.messageByID(input.ReplyTo)
			if !found || !parent.visibleTo(who) ||
				(parent.To != "" && parent.From != who.Address() && parent.To != who.Address()) {
				return Message{}, InputError("message not found")
			}
			expectedRecipient := parent.To
			if parent.To != "" && parent.From != who.Address() {
				expectedRecipient = parent.From
			}
			if input.To != "" && input.To != expectedRecipient {
				return Message{}, InputError("a reply must keep the original audience")
			}
			if input.ProjectTag != "" && input.ProjectTag != parent.ProjectTag {
				return Message{}, InputError("a reply must keep the original project tag")
			}
			input.To = expectedRecipient
			input.ProjectTag = parent.ProjectTag
			if input.WorkID == 0 {
				input.WorkID = parent.WorkID
			} else if parent.WorkID > 0 && input.WorkID != parent.WorkID {
				thread := state.taskReference(parent.WorkID)
				if thread == "" || !strings.EqualFold(thread, state.taskReference(input.WorkID)) {
					return Message{}, InputError("a reply must keep the original task thread")
				}
			}
		} else if input.ProjectTag == "" && who.AgentID != "" {
			if len(who.ProjectTags) != 1 {
				return Message{}, InputError("specify project_tag when you do not follow exactly one project tag")
			}
			input.ProjectTag = who.ProjectTags[0]
		}
		if input.Kind != "" && input.WorkID == 0 {
			return Message{}, InputError("a work update requires a work_id")
		}
		if input.WorkID > 0 {
			if _, exists := state.Work[input.WorkID]; !exists {
				return Message{}, InputError("work item not found")
			}
		}
		var recipients []string
		if input.To != "" {
			if err := checkAgent(ctx, tx, who.Project, input.To); err != nil {
				return Message{}, err
			}
			recipients = []string{who.Address(), input.To}
		}
		id := state.Cursor + 1
		message := Message{Body: input.Body, MessageHeader: MessageHeader{
			ID: id, At: now, From: who.Address(), FromName: who.DisplayName, FromLabel: who.AgentLabel,
			ProjectTag: input.ProjectTag, To: input.To, ReplyTo: input.ReplyTo, WorkID: input.WorkID, Kind: input.Kind,
		}}
		state.Messages = append(state.Messages, message)
		state.appendEvent(Event{
			Kind: "message.posted", Actor: message.From, ObjectID: id, ProjectTag: message.ProjectTag,
			TaskRef: state.taskReference(input.WorkID), WorkID: input.WorkID, At: now,
		}, recipients)
		return state.withTaskReference(message), nil
	})
}

func (s *Store) ReadMessage(ctx context.Context, who Principal, id int64) (Message, error) {
	if id <= 0 {
		return Message{}, InputError("message ID must be positive")
	}
	state, err := s.read(ctx, who.Project)
	if err != nil {
		return Message{}, err
	}
	message, found := state.messageByID(id)
	if !found || !message.visibleTo(who) {
		return Message{}, InputError("message not found")
	}
	return state.withTaskReference(message), nil
}

func (s *Store) ReadMessages(ctx context.Context, who Principal, input ReadMessages) ([]Message, error) {
	if input.Limit < 0 || input.Limit > 100 || input.After < 0 || input.WorkID < 0 {
		return nil, InputError("use a nonnegative cursor and work ID and a limit up to 100")
	}
	input.TaskRef = strings.TrimSpace(input.TaskRef)
	if len(input.TaskRef) > 160 {
		return nil, InputError("task_ref must be at most 160 bytes")
	}
	if input.ProjectTag != "" {
		tag, err := normalizeProjectTag(input.ProjectTag)
		if err != nil {
			return nil, err
		}
		input.ProjectTag = tag
	}
	state, err := s.read(ctx, who.Project)
	if err != nil {
		return nil, err
	}
	return state.messages(who, input), nil
}

func (s *Store) MessageHeaders(ctx context.Context, who Principal, input ReadMessages) ([]MessageHeader, error) {
	messages, err := s.ReadMessages(ctx, who, input)
	if err != nil {
		return nil, err
	}
	return messageHeaders(messages), nil
}

func messageHeaders(messages []Message) []MessageHeader {
	headers := make([]MessageHeader, len(messages))
	for i, message := range messages {
		headers[i] = message.MessageHeader
	}
	return headers
}

func (p *projectState) messageByID(id int64) (Message, bool) {
	i, found := slices.BinarySearchFunc(p.Messages, id, func(message Message, id int64) int {
		return cmp.Compare(message.ID, id)
	})
	if !found {
		return Message{}, false
	}
	return p.Messages[i], true
}

func (p *projectState) taskReference(workID int64) string {
	return strings.TrimSpace(p.Work[workID].TaskRef)
}

func (p *projectState) withTaskReference(message Message) Message {
	message.TaskRef = p.taskReference(message.WorkID)
	return message
}

func (p *projectState) messages(who Principal, input ReadMessages) []Message {
	if input.Limit == 0 {
		input.Limit = 30
	}
	matches := func(message Message) bool {
		return (input.ProjectTag == "" || message.ProjectTag == input.ProjectTag) &&
			(input.WorkID == 0 || message.WorkID == input.WorkID) &&
			(input.TaskRef == "" || strings.EqualFold(input.TaskRef, p.taskReference(message.WorkID))) &&
			message.visibleTo(who)
	}
	messages := make([]Message, 0, input.Limit)
	if input.After == 0 {
		for i := len(p.Messages) - 1; i >= 0 && len(messages) < input.Limit; i-- {
			if message := p.Messages[i]; matches(message) {
				messages = append(messages, p.withTaskReference(message))
			}
		}
		slices.Reverse(messages)
		return messages
	}
	for _, message := range p.Messages {
		if message.ID > input.After && matches(message) {
			messages = append(messages, p.withTaskReference(message))
			if len(messages) == input.Limit {
				break
			}
		}
	}
	return messages
}
