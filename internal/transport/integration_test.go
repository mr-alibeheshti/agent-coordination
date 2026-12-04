package transport_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"agent-coordination/internal/coord"
	"agent-coordination/internal/transport"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCoordinationOverHTTP(t *testing.T) {
	dsn := os.Getenv("AGENTCOORD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set AGENTCOORD_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := coord.Open(ctx, dsn)
	must(t, err)
	t.Cleanup(store.Close)
	must(t, store.Migrate(ctx))
	project := fmt.Sprintf("team-%d", time.Now().UnixNano())
	must(t, store.AddProject(ctx, project))
	must(t, store.AddProject(ctx, project+"-other"))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	server := httptest.NewServer(transport.Handler(store, log))
	t.Cleanup(server.Close)

	newLogin := func(base, name, role string) (coord.Credentials, coord.LoginResult, transport.Conn) {
		t.Helper()
		creds, err := store.AddUser(ctx, base, name, role)
		must(t, err)
		login, err := (transport.Conn{BaseURL: server.URL}).Login(ctx, transport.Login{
			Username: creds.Username, Password: creds.Password,
		})
		must(t, err)
		if login.Project != base || login.Username != creds.Username || login.Token == creds.Password || login.DisplayName != name {
			t.Fatal("login is not bound to the provisioned identity")
		}
		return creds, login, transport.Conn{BaseURL: server.URL, Token: login.Token}
	}
	aCreds, owner, aClient := newLogin(project, "Core owner", coord.RoleAgent)
	_, consumer, bClient := newLogin(project, "Frontend owner", coord.RoleAgent)
	_, _, outsider := newLogin(project+"-other", "Another team", coord.RoleAgent)
	_, _, observer := newLogin(project, "Observer", coord.RoleReporter)
	if _, err := aClient.Login(ctx, transport.Login{Username: aCreds.Username, Password: "wrong password"}); err == nil {
		t.Fatal("invalid password accepted")
	}

	connect := func(client transport.Conn) *mcp.ClientSession {
		t.Helper()
		s, err := client.Connect(ctx)
		must(t, err)
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	a, b, external := connect(aClient), connect(bClient), connect(outsider)
	if session, err := observer.Connect(ctx); err == nil {
		_ = session.Close()
		t.Fatal("reporter credentials can use agent MCP")
	}
	snap := call[coord.Snapshot](t, ctx, a, "project_status", struct{}{})
	if snap.You.Username != owner.Username || len(snap.Members) != 2 {
		t.Fatalf("identity/member scope mismatch: %+v", snap.You)
	}

	type startResult struct {
		coord.WorkView
		Error error
	}
	results := make(chan startResult, 2)
	for key := range 2 {
		go func(key int) {
			session := a
			if key == 1 {
				session = b
			}
			in := coord.StartWork{
				RequestKey: fmt.Sprintf("overlap-%d", key), Title: "Change checkout", Repository: "core",
				Branch: "feature", Paths: []string{"checkout.go"},
			}
			var out startResult
			out.Error = invoke(ctx, session, "start_work", in, &out.WorkView)
			results <- out
		}(key)
	}
	first, second := <-results, <-results
	must(t, first.Error)
	must(t, second.Error)
	if first.Status == second.Status || (first.Status != "working" && second.Status != "working") {
		t.Fatal("concurrent file claims did not yield one working and one blocked task")
	}

	coreWork := call[coord.WorkView](t, ctx, a, "start_work", coord.StartWork{
		RequestKey: "core-contract", Title: "Change API contract", Repository: "core", Branch: "api-change",
		Paths: []string{"api.go"},
	})
	same := call[coord.WorkView](t, ctx, a, "start_work", coreWork.StartWork)
	if same.ID != coreWork.ID {
		t.Fatal("retry created a different work item")
	}
	frontWork := call[coord.WorkView](t, ctx, b, "start_work", coord.StartWork{
		RequestKey: "consumer", Title: "Adapt consumer", Repository: "frontend", Branch: "client-change",
		Paths: []string{"checkout.ts"}, AfterWorkID: coreWork.ID,
		AfterDeploy: &coord.DeploymentRequirement{Service: "core", Environment: "staging", Revision: "registry/core:10.34"},
	})
	if len(frontWork.Blockers) != 2 || frontWork.Status != "blocked" {
		t.Fatalf("dependency blockers were not persisted: %+v", frontWork)
	}
	if out := call[coord.Snapshot](t, ctx, external, "project_status", struct{}{}); len(out.Work) != 0 {
		t.Fatal("work from another project is visible")
	}

	question := call[coord.Message](t, ctx, b, "post_message", coord.PostMessage{
		Body: "Is the contract ready?", To: owner.Username, WorkID: frontWork.ID,
	})
	parked := call[coord.WorkView](t, ctx, b, "update_work", coord.UpdateWork{
		ID: frontWork.ID, Status: "blocked", WaitForReplyTo: &question.ID,
	})
	if len(parked.Blockers) != 3 {
		t.Fatal("direct question was not stored as a durable dependency")
	}
	reply := call[coord.Message](t, ctx, a, "post_message", coord.PostMessage{
		Body: "Use the new contract after staging is ready.", ReplyTo: question.ID,
	})
	if reply.To != consumer.Username || reply.WorkID != frontWork.ID {
		t.Fatal("reply lost the intended recipient or work link")
	}
	_, _, sameTeamThird := newLogin(project, "Not in this conversation", coord.RoleAgent)
	third := connect(sameTeamThird)
	if got := call[transport.MessageList](t, ctx, third, "read_messages", coord.ReadMessages{}); len(got.Messages) != 0 {
		t.Fatal("direct messages are visible to a third team member")
	}

	changed := []string{"api.go"}
	call[coord.WorkView](t, ctx, a, "update_work", coord.UpdateWork{ID: coreWork.ID, Status: "done", ChangedPaths: &changed})
	observation := coord.Observation{Service: "core", Environment: "staging", State: "ready",
		Revision: "registry/core:10.30", Source: "integration-test fixture", ObservedAt: time.Now()}
	if _, err := aClient.Report(ctx, observation); err == nil {
		t.Fatal("agent token accepted as an observer")
	}
	_, err = observer.Report(ctx, observation)
	must(t, err)

	noticeInput := coord.AddDeployNotice{
		RequestKey: "reconcile-index", Service: "core", Environment: "staging", Body: "Ask the operator to check the index after rollout.",
		ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339),
	}
	notice := call[coord.DeployNotice](t, ctx, a, "add_deploy_notice", noticeInput)
	if got := call[coord.DeployNotice](t, ctx, a, "add_deploy_notice", noticeInput); got.ID != notice.ID {
		t.Fatal("retrying a deploy notice created another notice")
	}
	otherNotice := noticeInput
	otherNotice.RequestKey, otherNotice.Environment = "other-environment", "production"
	call[coord.DeployNotice](t, ctx, a, "add_deploy_notice", otherNotice)
	var rejectedNotice coord.DeployNotice
	if invoke(ctx, b, "clear_deploy_notice", coord.ClearDeployNotice{ID: notice.ID}, &rejectedNotice) == nil {
		t.Fatal("another account cleared the operator's notice")
	}

	newRelease := coord.RequestDeploy{
		RequestKey: "release", Service: "core", Environment: "staging", Revision: "registry/core:10.34",
		ExpectedPrevious: observation.Revision, WorkID: coreWork.ID,
	}
	firstDeploy := call[coord.DeployResult](t, ctx, a, "request_deploy", newRelease)
	if firstDeploy.State != "granted" || !firstDeploy.NewGrant {
		t.Fatalf("first rollout was not granted: %+v", firstDeploy)
	}
	if len(firstDeploy.Notices) != 1 || firstDeploy.Notices[0].ID != notice.ID {
		t.Fatalf("a grant must show active notices for its exact target: %+v", firstDeploy.Notices)
	}
	if duplicate := call[coord.DeployResult](t, ctx, a, "request_deploy", newRelease); duplicate.NewGrant {
		t.Fatal("retry grants a second launch")
	}
	nextRelease := coord.RequestDeploy{
		RequestKey: "next-release", Service: "core", Environment: "staging", Revision: "registry/core:10.31",
		ExpectedPrevious: observation.Revision, WorkID: frontWork.ID,
	}
	queued := call[coord.DeployResult](t, ctx, b, "request_deploy", nextRelease)
	if queued.State != "queued" || queued.BlockedBy != firstDeploy.ID {
		t.Fatalf("second rollout bypassed active grant: %+v", queued)
	}
	if len(queued.Notices) != 1 || queued.Notices[0].ID != notice.ID {
		t.Fatalf("queued work should also see the active notice: %+v", queued.Notices)
	}
	cleared := call[coord.DeployNotice](t, ctx, a, "clear_deploy_notice", coord.ClearDeployNotice{ID: notice.ID, Reason: "Index checked."})
	if cleared.ClearedAt == nil {
		t.Fatal("the operator could not clear the notice")
	}
	if snapshot := call[coord.Snapshot](t, ctx, b, "project_status", struct{}{}); len(snapshot.DeployNotices) != 1 || snapshot.DeployNotices[0].ID == notice.ID {
		t.Fatal("the dashboard did not reflect the cleared notice")
	}
	observation.State = "progressing"
	observation.Revision = newRelease.Revision
	observation.ObservedAt = time.Now()
	_, err = observer.Report(ctx, observation)
	must(t, err)
	before := call[coord.Snapshot](t, ctx, b, "project_status", struct{}{})
	if before.Environments[0].State != "progressing" || before.Environments[0].LastReadyRevision != nextRelease.ExpectedPrevious {
		t.Fatal("in-progress target was reported as the verified image")
	}

	observation.State = "ready"
	observation.ObservedAt = time.Now()
	_, err = observer.Report(ctx, observation)
	must(t, err)
	corrected := call[coord.DeployResult](t, ctx, b, "request_deploy", nextRelease)
	if corrected.State != "stale_base" || corrected.NewGrant || corrected.ObservedRevision != newRelease.Revision || len(corrected.Notices) != 0 {
		t.Fatalf("stale request must report the running revision without a grant: %+v", corrected)
	}
	missingBase := nextRelease
	missingBase.RequestKey = "missing-base"
	missingBase.ExpectedPrevious = ""
	var unused coord.DeployResult
	err = invoke(ctx, b, "request_deploy", missingBase, &unused)
	if err == nil || !strings.Contains(err.Error(), "expected_previous") {
		t.Fatalf("a new rollout was allowed without a recorded baseline: %v", err)
	}
	rewrite := nextRelease
	rewrite.ExpectedPrevious = corrected.ObservedRevision
	if err := invoke(ctx, b, "request_deploy", rewrite, &unused); err == nil {
		t.Fatal("a retry silently replaced the original deployment baseline")
	}
	alreadyReady := nextRelease
	alreadyReady.RequestKey = "already-running"
	alreadyReady.Revision = newRelease.Revision
	duplicateTarget := call[coord.DeployResult](t, ctx, b, "request_deploy", alreadyReady)
	if duplicateTarget.State != "succeeded" || duplicateTarget.NewGrant || duplicateTarget.ObservedRevision != newRelease.Revision {
		t.Fatalf("an already-ready target must succeed without a rollout: %+v", duplicateTarget)
	}
	older := observation
	older.State = "progressing"
	older.ObservedAt = older.ObservedAt.Add(-time.Millisecond)
	view, err := observer.Report(ctx, older)
	must(t, err)
	if view.State != "ready" {
		t.Fatal("older external observation replaced the ready state")
	}
	must(t, b.Close())
	resumed := connect(bClient)
	updates := call[coord.Updates](t, ctx, resumed, "wait_for_update", coord.WaitInput{After: before.Cursor, WorkID: frontWork.ID, Seconds: 1})
	if updates.Work == nil || !updates.Work.CanStart || len(updates.Events) == 0 {
		t.Fatal("a new MCP session could not recover the unblocked work and event")
	}
	recovered := call[coord.WorkView](t, ctx, resumed, "update_work", coord.UpdateWork{ID: frontWork.ID, Status: "working"})
	if recovered.Status != "working" {
		t.Fatal("durable work could not be reclaimed")
	}

	must(t, store.RevokeUser(ctx, owner.Username))
	if session, err := aClient.Connect(ctx); err == nil {
		_ = session.Close()
		t.Fatal("revoked bearer token can still connect")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/login",
		bytes.NewBufferString(`{"username":"test","password":"test","unexpected":true}`))
	must(t, err)
	resp, err := http.DefaultClient.Do(request)
	must(t, err)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unexpected login field accepted: %d", resp.StatusCode)
	}
}

func invoke(ctx context.Context, session *mcp.ClientSession, name string, in, out any) error {
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: in})
	if err != nil {
		return err
	}
	if result.IsError {
		var body []string
		for _, item := range result.Content {
			if text, ok := item.(*mcp.TextContent); ok {
				body = append(body, text.Text)
			}
		}
		return fmt.Errorf("%s: %s", name, strings.Join(body, " "))
	}
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func call[T any](t *testing.T, ctx context.Context, session *mcp.ClientSession, name string, in any) T {
	t.Helper()
	var out T
	must(t, invoke(ctx, session, name, in, &out))
	return out
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
