package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/nodeproto"
	"github.com/zibyn/orrery/internal/store"
)

func (f *generationFixture) observe(phase, cause string, retrying bool) sandboxDTO {
	f.t.Helper()
	n := &nodeService{s: f.s}
	n.recordSandboxObserved(f.ctx, f.node.ID, &nodev1.SandboxObserved{
		SandboxId: f.sandbox.String(), Generation: 1, Phase: phase, Cause: cause, CommitRetrying: retrying,
	})
	sb, err := f.s.q.GetSandboxIncludingDeleted(f.ctx, f.sandbox)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.s.sandboxToDTO(f.ctx, sb)
}

// A stop whose commit keeps failing stays stopping with commit_stalled, and
// ends stopped without it once the commit lands (api.md §3, runtime.md §16).
func TestCommitStalledShowsUntilGone(t *testing.T) {
	f := newGenerationFixture(t)
	f.s.reconcile = &reconciler{wake: make(chan struct{}, 1)}

	if got := f.observe("committing", "", false); got.State != "stopping" || len(got.Conditions) != 0 {
		t.Fatalf("committing = %s %v", got.State, got.Conditions)
	}
	if got := f.observe("committing", "", true); got.State != "stopping" || !slices.Equal(got.Conditions, []string{"commit_stalled"}) {
		t.Fatalf("retrying = %s %v", got.State, got.Conditions)
	}
	if got := f.observe("gone", "", false); got.State != "stopped" || len(got.Conditions) != 0 {
		t.Fatalf("gone = %s %v", got.State, got.Conditions)
	}
}

// A running commit being retried shows commit_stalled on a Sandbox that stays
// ready, until the Agent reports it no longer retrying (runtime.md §16).
func TestRunningCommitStalledKeepsTheSandboxReady(t *testing.T) {
	f := newGenerationFixture(t)
	f.s.reconcile = &reconciler{wake: make(chan struct{}, 1)}
	f.exec(`UPDATE sandboxes SET state = 'ready', desired_state = 'running' WHERE id = $1`, f.sandbox)

	if got := f.observe("running", "", true); got.State != "ready" || !slices.Equal(got.Conditions, []string{"commit_stalled"}) {
		t.Fatalf("retrying = %s %v", got.State, got.Conditions)
	}
	if got := f.observe("running", "", false); got.State != "ready" || len(got.Conditions) != 0 {
		t.Fatalf("committed = %s %v", got.State, got.Conditions)
	}
}

// An unreadable upperdir fails the Sandbox commit_failed.
func TestCommitFailedFailsTheSandbox(t *testing.T) {
	f := newGenerationFixture(t)
	f.s.reconcile = &reconciler{wake: make(chan struct{}, 1)}
	f.observe("committing", "", true)
	got := f.observe("commit_failed", "commit_failed", false)
	if got.State != "failed" || got.Cause == nil || *got.Cause != "commit_failed" || len(got.Conditions) != 0 {
		t.Fatalf("commit_failed = %s %v %v", got.State, got.Cause, got.Conditions)
	}
}

// commitFixture is a ready Sandbox on a connected Node whose Control
// stream the test reads.
func commitFixture(t *testing.T) (*generationFixture, *principal, chan *nodev1.ControlMessage) {
	t.Helper()
	f := newGenerationFixture(t)
	s := New(Config{}, f.s.pool, f.s.log) // a whole Server: the test runs Reconciler sweeps
	s.generations = f.s.generations
	f.s = s
	sent := make(chan *nodev1.ControlMessage, 16)
	f.s.reconcile.hub.register(&agentConn{nodeID: f.node.ID, send: sent, done: make(chan struct{})})
	f.exec(`UPDATE sandboxes SET state = 'ready', desired_state = 'running', generation = 1 WHERE id = $1`, f.sandbox)
	f.exec(`INSERT INTO allocations (sandbox_id, node_id, cpu, memory, generation) VALUES ($1, $2, 1, 1, 1)`, f.sandbox, f.node.ID)
	f.exec(`UPDATE nodes SET proto_minor = $2 WHERE id = $1`, f.node.ID, nodeproto.MinorCommitSandbox)
	return f, &principal{user: store.User{ID: f.user}, token: store.GetTokenWithUserRow{Scope: "user"}}, sent
}

func (f *generationFixture) requestCommit(p *principal, key string) (int, sandboxDTO) {
	f.t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/sandboxes/"+f.sandbox.String()+"/commit", nil)
	req.SetPathValue("id", f.sandbox.String())
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	f.s.handleCommitSandbox(rec, req, p)
	var dto sandboxDTO
	_ = json.Unmarshal(rec.Body.Bytes(), &dto)
	f.lastBody = rec.Body.String()
	return rec.Code, dto
}

func (f *generationFixture) sandboxRow() store.Sandbox {
	f.t.Helper()
	sb, err := f.s.q.GetSandboxIncludingDeleted(f.ctx, f.sandbox)
	if err != nil {
		f.t.Fatal(err)
	}
	return sb
}

func (f *generationFixture) sandboxDTO() sandboxDTO {
	f.t.Helper()
	return f.s.sandboxToDTO(f.ctx, f.sandboxRow())
}

// sentCommits drains the CommitSandbox commands the Reconciler sent.
func sentCommits(sent chan *nodev1.ControlMessage) []*nodev1.CommitSandbox {
	var out []*nodev1.CommitSandbox
	for {
		select {
		case msg := <-sent:
			if c := msg.GetCommitSandbox(); c != nil {
				out = append(out, c)
			}
		default:
			return out
		}
	}
}

func (f *generationFixture) commitResult(id, detail string) {
	n := &nodeService{s: f.s}
	n.handleCommitCommandResult(f.ctx, f.node, &nodev1.CommandResult{CommandId: id, Error: detail})
}

// POST …/commit numbers each request; the Reconciler sends CommitSandbox for
// the latest one until a successful CommandResult covers it, and a request
// that arrives meanwhile is sent again after it (api.md §3, node-protocol.md).
func TestSandboxCommitRequestsAreNumberedAndAdvanced(t *testing.T) {
	f, p, sent := commitFixture(t)

	code, dto := f.requestCommit(p, "")
	if code != http.StatusAccepted || !dto.CommitPending {
		t.Fatalf("commit = %d pending=%v, want 202 and pending", code, dto.CommitPending)
	}
	f.s.reconcile.once(f.ctx)
	cmds := sentCommits(sent)
	if len(cmds) != 1 || cmds[0].Request != 1 || cmds[0].Generation != 1 || cmds[0].SandboxId != f.sandbox.String() {
		t.Fatalf("sent %v, want one CommitSandbox for request 1", cmds)
	}
	first := cmds[0].CommandId
	f.s.reconcile.once(f.ctx)
	if again := sentCommits(sent); len(again) != 0 {
		t.Fatalf("the same request was sent again on one connection: %v", again)
	}

	// A request while the first is in hand is a new command.
	if code, _ := f.requestCommit(p, ""); code != http.StatusAccepted {
		t.Fatalf("second commit = %d", code)
	}
	f.s.reconcile.once(f.ctx)
	cmds = sentCommits(sent)
	if len(cmds) != 1 || cmds[0].Request != 2 || cmds[0].CommandId == first {
		t.Fatalf("sent %v, want CommitSandbox for request 2", cmds)
	}

	// A failure leaves it pending; request 1's success does not cover 2.
	f.commitResult(first, "boom")
	if !f.sandboxDTO().CommitPending {
		t.Fatal("a failed result cleared commit_pending")
	}
	f.commitResult(first, "")
	if got := f.sandboxRow(); got.CommitDone != 1 || !f.sandboxDTO().CommitPending {
		t.Fatalf("after request 1's result: commit_done = %d, want 1 and still pending", got.CommitDone)
	}
	f.commitResult(cmds[0].CommandId, "")
	if f.sandboxDTO().CommitPending {
		t.Fatal("request 2's result left commit_pending")
	}
	f.s.reconcile.once(f.ctx)
	if again := sentCommits(sent); len(again) != 0 {
		t.Fatalf("a committed Sandbox was sent %v", again)
	}
}

// An Agent below the CommitSandbox minor would ignore it, so the request is
// refused with 409 and nothing is requested; a request already standing when
// the Agent is older is not sent to it (api.md §3).
func TestSandboxCommitNeedsAnUpgradedAgent(t *testing.T) {
	f, p, sent := commitFixture(t)
	f.exec(`UPDATE nodes SET proto_minor = $2 WHERE id = $1`, f.node.ID, nodeproto.MinorCommitSandbox-1)
	if code, _ := f.requestCommit(p, ""); code != http.StatusConflict || !strings.Contains(f.lastBody, "upgraded") {
		t.Fatalf("commit on an old Agent = %d %s, want 409 saying it must be upgraded", code, f.lastBody)
	}
	if got := f.sandboxRow().CommitRequested; got != 0 {
		t.Fatalf("commit_requested = %d after a refused request, want 0", got)
	}

	f.exec(`UPDATE sandboxes SET commit_requested = 1 WHERE id = $1`, f.sandbox)
	f.s.reconcile.once(f.ctx)
	if cmds := sentCommits(sent); len(cmds) != 0 {
		t.Fatalf("an old Agent was sent %v", cmds)
	}
}

// A replayed Idempotency-Key requests nothing more; another key does.
func TestSandboxCommitIdempotencyKey(t *testing.T) {
	f, p, _ := commitFixture(t)
	for range 2 {
		if code, dto := f.requestCommit(p, "k1"); code != http.StatusAccepted || !dto.CommitPending {
			t.Fatalf("commit k1 = %d %+v", code, dto)
		}
	}
	if got := f.sandboxRow().CommitRequested; got != 1 {
		t.Fatalf("commit_requested = %d after a replay, want 1", got)
	}
	f.requestCommit(p, "k2")
	if got := f.sandboxRow().CommitRequested; got != 2 {
		t.Fatalf("commit_requested = %d after a new key, want 2", got)
	}
}

// Only a ready Sandbox commits; a stop's own commit covers the pending
// requests, and a lost Node clears them with changes_lost.
func TestSandboxCommitEndsWithTheSandbox(t *testing.T) {
	f, p, _ := commitFixture(t)
	f.requestCommit(p, "")
	f.exec(`UPDATE sandboxes SET state = 'stopping', desired_state = 'stopped' WHERE id = $1`, f.sandbox)
	if code, _ := f.requestCommit(p, ""); code != http.StatusConflict {
		t.Fatalf("commit of a stopping Sandbox = %d, want 409", code)
	}
	if !f.sandboxDTO().CommitPending {
		t.Fatal("stopping cleared commit_pending before the stop's commit")
	}
	if got := f.observe("gone", "", false); got.State != "stopped" || got.CommitPending {
		t.Fatalf("stopped = %s pending=%v, want not pending", got.State, got.CommitPending)
	}
	if code, _ := f.requestCommit(p, ""); code != http.StatusConflict {
		t.Fatalf("commit of a stopped Sandbox = %d, want 409", code)
	}

	f, p, _ = commitFixture(t)
	f.requestCommit(p, "")
	if _, err := f.s.q.StopSandboxesOnNodeLost(f.ctx, f.node.ID); err != nil {
		t.Fatal(err)
	}
	if got := f.sandboxDTO(); got.CommitPending || !slices.Contains(got.Conditions, "changes_lost") {
		t.Fatalf("lost = pending=%v %v, want not pending with changes_lost", got.CommitPending, got.Conditions)
	}
}

// wait_for=committed returns once commit_pending is false.
func TestSandboxWaitForCommitted(t *testing.T) {
	f, p, sent := commitFixture(t)
	f.requestCommit(p, "")
	f.s.reconcile.once(f.ctx)
	cmds := sentCommits(sent)
	if len(cmds) != 1 {
		t.Fatalf("sent %v", cmds)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		f.commitResult(cmds[0].CommandId, "")
	}()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sandboxes/"+f.sandbox.String()+"?wait_for=committed", nil)
	req.SetPathValue("id", f.sandbox.String())
	start := time.Now()
	f.s.handleGetSandbox(rec, req, p)
	var dto sandboxDTO
	_ = json.Unmarshal(rec.Body.Bytes(), &dto)
	if rec.Code != http.StatusOK || dto.CommitPending || time.Since(start) < 250*time.Millisecond {
		t.Fatalf("wait_for=committed = %d pending=%v after %s", rec.Code, dto.CommitPending, time.Since(start))
	}
}
