package transport_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"agent-coordination/internal/coord"
	"agent-coordination/internal/transport"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestProjectTaggedChat(t *testing.T) {
	dsn := os.Getenv("AGENTCOORD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set AGENTCOORD_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := coord.Open(ctx, dsn)
	must(t, err)
	defer store.Close()
	must(t, store.Migrate(ctx))
	workspace := fmt.Sprintf("chat-%d", time.Now().UnixNano())
	must(t, store.AddProject(ctx, workspace))
	server := httptest.NewServer(transport.Handler(store, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer server.Close()

	connect := func(conn transport.Conn) *mcp.ClientSession {
		t.Helper()
		session, err := conn.Connect(ctx)
		must(t, err)
		t.Cleanup(func() { _ = session.Close() })
		return session
	}
	owner := func(name string) transport.Conn {
		t.Helper()
		account, err := store.AddUser(ctx, workspace, name, coord.RoleAgent)
		must(t, err)
		conn := transport.Conn{BaseURL: server.URL}
		login, err := conn.Login(ctx, transport.Login{Username: account.Username, Password: account.Password})
		must(t, err)
		conn.Token = login.Token
		return conn
	}
	agent := func(parent transport.Conn, label string, tags ...string) (coord.AgentGrant, *mcp.ClientSession) {
		t.Helper()
		grant, err := parent.CreateAgent(ctx, label)
		must(t, err)
		session := connect(transport.Conn{BaseURL: server.URL, Token: grant.Token})
		call[coord.AgentInfo](t, ctx, session, "set_agent_projects", coord.SetAgentProjects{ProjectTags: tags})
		return grant, session
	}

	alex, sam, morgan := owner("Alex"), owner("Sam"), owner("Morgan")
	alexCoreGrant, alexCore := agent(alex, "Backend", "#پرداخت", "پرداخت")
	_, alexData := agent(alex, "Data", "#CATALOG")
	_, samAPI := agent(sam, "API", "پرداخت")
	samInfraGrant, samInfra := agent(sam, "Infra", "catalog")
	_, morganUI := agent(morgan, "UI", "#پرداخت", "CATALOG")
	before := call[coord.Snapshot](t, ctx, morganUI, "project_status", struct{}{})
	if len(before.Members) != 3 || len(before.Agents) != 5 || !slices.ContainsFunc(before.Agents, func(agent coord.AgentInfo) bool {
		return agent.Address == alexCoreGrant.Address && slices.Equal(agent.ProjectTags, []string{"پرداخت"})
	}) {
		t.Fatalf("unexpected team or subscriptions: %+v", before.Agents)
	}

	var rejected coord.Message
	if invoke(ctx, morganUI, "post_message", coord.PostMessage{Body: "Missing tag"}, &rejected) == nil {
		t.Fatal("posting with multiple subscriptions requires an explicit tag")
	}
	core := call[coord.Message](t, ctx, alexCore, "post_message", coord.PostMessage{Body: "I am changing orders.go."})
	catalog := call[coord.Message](t, ctx, alexData, "post_message", coord.PostMessage{Body: "The report is ready."})
	dm := call[coord.Message](t, ctx, morganUI, "post_message", coord.PostMessage{
		ProjectTag: "#پرداخت", To: samInfraGrant.Address, Body: "When is the rollout window?",
	})
	if core.ProjectTag != "پرداخت" || catalog.ProjectTag != "catalog" || dm.ProjectTag != core.ProjectTag {
		t.Fatalf("unexpected message tags: %q %q %q", core.ProjectTag, catalog.ProjectTag, dm.ProjectTag)
	}

	assertHeaders := func(session *mcp.ClientSession, in coord.ReadMessages, want ...int64) {
		t.Helper()
		raw := call[json.RawMessage](t, ctx, session, "list_message_headers", in)
		if bytes.Contains(raw, []byte(`"body"`)) {
			t.Fatal("listing headers disclosed a message body")
		}
		var got transport.MessageHeaderList
		must(t, json.Unmarshal(raw, &got))
		var ids []int64
		for _, header := range got.Messages {
			ids = append(ids, header.ID)
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("got message IDs %v, want %v", ids, want)
		}
	}
	assertHeaders(samAPI, coord.ReadMessages{}, core.ID)
	assertHeaders(alexData, coord.ReadMessages{}, catalog.ID)
	assertHeaders(samInfra, coord.ReadMessages{}, catalog.ID, dm.ID)
	assertHeaders(morganUI, coord.ReadMessages{ProjectTag: "#پرداخت", After: core.ID}, dm.ID)

	rawStatus := call[json.RawMessage](t, ctx, samInfra, "project_status", struct{}{})
	if bytes.Contains(rawStatus, []byte(`"body"`)) {
		t.Fatal("temporary agent status disclosed a message body")
	}
	var status coord.Snapshot
	must(t, json.Unmarshal(rawStatus, &status))
	if len(status.RecentMessageHeaders) != 2 || status.RecentMessageHeaders[1] != dm.MessageHeader {
		t.Fatalf("unexpected message previews: %+v", status.RecentMessageHeaders)
	}

	if got := call[coord.Message](t, ctx, samInfra, "read_message", transport.IDInput{ID: dm.ID}); got != dm {
		t.Fatalf("direct recipient read unexpected message: %+v", got)
	}
	if got := call[coord.Message](t, ctx, connect(sam), "read_message", transport.IDInput{ID: dm.ID}); got.ID != dm.ID {
		t.Fatal("direct recipient's human account lost access to the archive")
	}
	for _, id := range []int64{catalog.ID, dm.ID} {
		if invoke(ctx, samAPI, "read_message", transport.IDInput{ID: id}, &rejected) == nil {
			t.Fatalf("unrelated agent read message %d", id)
		}
	}

	updates := call[coord.Updates](t, ctx, samAPI, "wait_for_update", coord.WaitInput{After: before.Cursor, Seconds: 1})
	if len(updates.Events) != 1 || updates.Events[0].ObjectID != core.ID || updates.Events[0].ProjectTag != "پرداخت" {
		t.Fatalf("waiter received unexpected events: %+v", updates.Events)
	}
	updates = call[coord.Updates](t, ctx, samInfra, "wait_for_update", coord.WaitInput{After: catalog.ID, Seconds: 1})
	if len(updates.Events) != 1 || updates.Events[0].ObjectID != dm.ID || updates.Events[0].ProjectTag != "پرداخت" {
		t.Fatalf("direct recipient did not receive the cross-tag event: %+v", updates.Events)
	}

	if invoke(ctx, samInfra, "post_message", coord.PostMessage{ReplyTo: dm.ID, ProjectTag: "catalog", Body: "Wrong tag"}, &rejected) == nil {
		t.Fatal("reply changed the original project tag")
	}
	reply := call[coord.Message](t, ctx, samInfra, "post_message", coord.PostMessage{ReplyTo: dm.ID, Body: "After this run."})
	if reply.ProjectTag != dm.ProjectTag || reply.To != dm.From || reply.ReplyTo != dm.ID {
		t.Fatalf("reply lost its context: %+v", reply)
	}
	assertHeaders(morganUI, coord.ReadMessages{After: dm.ID}, reply.ID)

	call[coord.AgentInfo](t, ctx, morganUI, "set_agent_projects", coord.SetAgentProjects{ProjectTags: []string{"catalog"}})
	assertHeaders(morganUI, coord.ReadMessages{}, catalog.ID, dm.ID, reply.ID)

	// A Jira task keeps one thread while its work and channel messages span repositories.
	sdk := call[coord.WorkView](t, ctx, alexData, "start_work", coord.StartWork{
		RequestKey: "sdk", Title: "Prepare SDK", Repository: "sdk", Branch: "main",
		TaskRef: "TASK-42", Paths: []string{"api.go"},
	})
	channel := call[coord.WorkView](t, ctx, samAPI, "start_work", coord.StartWork{
		RequestKey: "channel", Title: "Update integration", Repository: "channel", Branch: "main",
		TaskRef: "TASK-42", Paths: []string{"client.go"}, AfterWorkID: sdk.ID,
	})
	otherTicket := call[coord.WorkView](t, ctx, samAPI, "start_work", coord.StartWork{
		RequestKey: "other", Title: "Different ticket", Repository: "channel", Branch: "main",
		TaskRef: "TASK-43", Paths: []string{"other.go"},
	})
	sdkStart := call[coord.Message](t, ctx, alexData, "post_message", coord.PostMessage{
		Kind: "start", WorkID: sdk.ID, Body: "Starting SDK work.",
	})
	channelPhase := call[coord.Message](t, ctx, samAPI, "post_message", coord.PostMessage{
		Kind: "phase", WorkID: channel.ID, Body: "Waiting for the SDK.",
	})
	if sdkStart.TaskRef != "TASK-42" || channelPhase.TaskRef != sdkStart.TaskRef || channelPhase.Kind != "phase" {
		t.Fatal("work update identifiers were lost")
	}
	call[coord.AgentInfo](t, ctx, morganUI, "set_agent_projects", coord.SetAgentProjects{ProjectTags: []string{"پرداخت", "catalog"}})
	assertHeaders(morganUI, coord.ReadMessages{TaskRef: "task-42"}, sdkStart.ID, channelPhase.ID)
	assertHeaders(samAPI, coord.ReadMessages{TaskRef: "TASK-42"}, channelPhase.ID)
	assertHeaders(morganUI, coord.ReadMessages{WorkID: sdk.ID}, sdkStart.ID)
	if invoke(ctx, morganUI, "post_message", coord.PostMessage{ReplyTo: channelPhase.ID, WorkID: otherTicket.ID, Body: "Wrong thread."}, &rejected) == nil {
		t.Fatal("a reply escaped its original task thread")
	}
	linked := call[coord.Message](t, ctx, morganUI, "post_message", coord.PostMessage{
		ReplyTo: channelPhase.ID, WorkID: sdk.ID, Body: "Both work items are part of this ticket.",
	})
	if linked.TaskRef != sdkStart.TaskRef || linked.ProjectTag != channelPhase.ProjectTag {
		t.Fatalf("the cross-repository reply lost its thread or tag: %+v", linked)
	}
	assertHeaders(morganUI, coord.ReadMessages{TaskRef: "TASK-42"}, sdkStart.ID, channelPhase.ID, linked.ID)
	updates = call[coord.Updates](t, ctx, samAPI, "wait_for_update", coord.WaitInput{After: channelPhase.ID, Seconds: 1})
	if len(updates.Events) != 1 || updates.Events[0].TaskRef != "TASK-42" || updates.Events[0].WorkID != sdk.ID {
		t.Fatalf("the reply event lost its task metadata: %+v", updates.Events)
	}
}
