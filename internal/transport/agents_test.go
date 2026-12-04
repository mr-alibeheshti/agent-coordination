package transport_test

import (
	"context"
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

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestTemporaryAgentsShareOwnerNotIdentity(t *testing.T) {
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
	project := fmt.Sprintf("children-%d", time.Now().UnixNano())
	must(t, store.AddProject(ctx, project))
	server := httptest.NewServer(transport.Handler(store, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer server.Close()

	newOwner := func(name string) (coord.LoginResult, transport.Conn) {
		t.Helper()
		creds, err := store.AddUser(ctx, project, name, coord.RoleAgent)
		must(t, err)
		login, err := (transport.Conn{BaseURL: server.URL}).Login(ctx, transport.Login{Username: creds.Username, Password: creds.Password})
		must(t, err)
		return login, transport.Conn{BaseURL: server.URL, Token: login.Token}
	}
	owner, parent := newOwner("Person")
	_, coworker := newOwner("Other person")
	first, err := parent.CreateAgent(ctx, "Backend")
	must(t, err)
	second, err := parent.CreateAgent(ctx, "Frontend")
	must(t, err)
	if first.Username != owner.Username || second.Username != owner.Username ||
		first.Address == second.Address || first.Token == second.Token {
		t.Fatal("subaccounts must have the same human owner but distinct addresses and credentials")
	}
	a := transport.Conn{BaseURL: server.URL, Token: first.Token}
	b := transport.Conn{BaseURL: server.URL, Token: second.Token}
	if _, err := a.CreateAgent(ctx, "Forbidden child creation"); err == nil {
		t.Fatal("a subaccount must not create another")
	}
	fresh, err := b.HeartbeatAgent(ctx)
	must(t, err)
	if !fresh.ExpiresAt.After(second.ExpiresAt) {
		t.Fatal("child lease was not renewed")
	}

	connect := func(client transport.Conn) *mcp.ClientSession {
		t.Helper()
		session, err := client.Connect(ctx)
		must(t, err)
		t.Cleanup(func() { _ = session.Close() })
		return session
	}
	as, bs, human, external := connect(a), connect(b), connect(parent), connect(coworker)
	view := call[coord.Snapshot](t, ctx, bs, "project_status", struct{}{})
	if view.YourAddress != second.Address || len(view.Agents) != 2 || len(view.Members) != 2 {
		t.Fatalf("expected two subaccounts, two members, and the calling child address: %+v", view)
	}

	work := call[coord.WorkView](t, ctx, as, "start_work",
		coord.StartWork{RequestKey: "one", Title: "Own this file", Repository: "core", Branch: "first", Paths: []string{"orders.go"}})
	if work.Owner != first.Address {
		t.Fatal("the claim must belong to the child")
	}
	var out coord.WorkView
	if invoke(ctx, bs, "update_work", coord.UpdateWork{ID: work.ID, Status: "cancelled"}, &out) == nil {
		t.Fatal("one child changed an active sibling's work")
	}

	dm := call[coord.Message](t, ctx, external, "post_message", coord.PostMessage{To: first.Address, Body: "Only this agent"})
	inbox := call[transport.MessageList](t, ctx, as, "read_messages", coord.ReadMessages{})
	sibling := call[transport.MessageList](t, ctx, bs, "read_messages", coord.ReadMessages{})
	archive := call[transport.MessageList](t, ctx, human, "read_messages", coord.ReadMessages{})
	if len(inbox.Messages) != 1 || inbox.Messages[0].ID != dm.ID || len(sibling.Messages) != 0 || len(archive.Messages) != 1 {
		t.Fatal("private messages were not isolated by child and visible to its human owner")
	}
	finished := call[coord.AgentFinished](t, ctx, as, "finish_agent", struct{}{})
	if !finished.Finished || finished.Address != first.Address {
		t.Fatal("completion did not remove the intended child")
	}
	if stale, err := a.Connect(ctx); err == nil {
		_ = stale.Close()
		t.Fatal("a retired child's bearer token can still connect")
	}
	var message coord.Message
	if invoke(ctx, external, "post_message", coord.PostMessage{To: first.Address, Body: "Undeliverable"}, &message) == nil {
		t.Fatal("a deleted address still receives direct messages")
	}
	if invoke(ctx, external, "update_work", coord.UpdateWork{ID: work.ID, Status: "working"}, &out) == nil {
		t.Fatal("an unrelated account took over parked work")
	}
	recovered := call[coord.WorkView](t, ctx, bs, "update_work", coord.UpdateWork{ID: work.ID, Status: "working"})
	if recovered.Owner != second.Address || recovered.Status != "working" {
		t.Fatal("a sibling under the same owner could not reclaim the work")
	}

	// Force an expired lease in the disposable database to exercise crash cleanup.
	db, err := pgx.Connect(ctx, dsn)
	must(t, err)
	defer db.Close(ctx)
	_, err = db.Exec(ctx, "UPDATE agentcoord_agents SET expires_at=now() WHERE id=$1", second.AgentID)
	must(t, err)
	must(t, store.ReapAgents(ctx))
	must(t, store.ReapAgents(ctx))
	view = call[coord.Snapshot](t, ctx, human, "project_status", struct{}{})
	if len(view.Agents) != 0 || view.Work[0].Owner != owner.Username || view.Work[0].ClaimUntil != nil ||
		len(view.RecentMessages) != 1 {
		t.Fatalf("expiry did not remove the subaccount, release the claim, and retain history: %+v", view)
	}

	// A running bridge creates a new subaccount after explicit completion.
	local, client := mcp.NewInMemoryTransports()
	bridgeDone := make(chan error, 1)
	go func() { bridgeDone <- transport.Bridge(ctx, parent, "Agent bridge", local, "#billing") }()
	bridgeClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	bridge, err := bridgeClient.Connect(ctx, client, nil)
	must(t, err)
	if view := call[coord.Snapshot](t, ctx, human, "project_status", struct{}{}); len(view.Agents) != 0 {
		t.Fatal("listing tools started an agent before the client called a tool")
	}
	before := call[coord.Snapshot](t, ctx, bridge, "project_status", struct{}{})
	call[coord.AgentFinished](t, ctx, bridge, "finish_agent", struct{}{})
	after := call[coord.Snapshot](t, ctx, bridge, "project_status", struct{}{})
	if before.You.Username != owner.Username || after.You.Username != owner.Username ||
		before.You.AgentID == "" || after.You.AgentID == "" || before.YourAddress == after.YourAddress {
		t.Fatal("bridge did not assign a fresh subaccount after completion")
	}
	if !slices.Equal(before.You.ProjectTags, []string{"billing"}) ||
		!slices.Equal(after.You.ProjectTags, []string{"billing"}) {
		t.Fatal("the bridge did not apply the invitation tags to each session")
	}
	must(t, bridge.Close())
	select {
	case err := <-bridgeDone:
		must(t, err)
	case <-time.After(4 * time.Second):
		t.Fatal("bridge did not close")
	}
	if view := call[coord.Snapshot](t, ctx, human, "project_status", struct{}{}); len(view.Agents) != 0 {
		t.Fatal("closing the bridge left an active subaccount")
	}
}
