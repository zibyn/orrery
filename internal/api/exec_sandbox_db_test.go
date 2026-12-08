package api

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
)

// fakeOutputServer feeds ExecOutput the queued batches, then EOF.
type fakeOutputServer struct {
	grpc.ServerStream
	ctx     context.Context
	batches []*nodev1.OutputBatch
}

func (f *fakeOutputServer) Context() context.Context     { return f.ctx }
func (f *fakeOutputServer) Send(*nodev1.OutputAck) error { return nil }
func (f *fakeOutputServer) Recv() (*nodev1.OutputBatch, error) {
	if len(f.batches) == 0 {
		return nil, io.EOF
	}
	b := f.batches[0]
	f.batches = f.batches[1:]
	return b, nil
}

// Every Sandbox on a Node can create run/<exec_id> in its own run directory,
// so the Control Plane takes an Exec's record only from the Exec's own
// Sandbox.
func TestExecRecordMustComeFromItsOwnSandbox(t *testing.T) {
	s, _ := purgeTestServer(t)
	ctx := context.Background()
	raw, nodeID, hash, err := NewNodeToken()
	if err != nil {
		t.Fatal(err)
	}
	user, own, other, execID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO users (id, name) VALUES ($1, $2)`, []any{user, "u-" + user.String()}},
		{`INSERT INTO nodes (id, name, token_hash) VALUES ($1, $2, $3)`, []any{nodeID, "n-" + nodeID.String(), hash}},
		{`INSERT INTO sandboxes (id, owner_id, name, snapshot_digest, cpu, memory, node_id) VALUES ($1, $2, 'own', 'sha256:x', 1, 1, $3)`, []any{own, user, nodeID}},
		{`INSERT INTO sandboxes (id, owner_id, name, snapshot_digest, cpu, memory, node_id) VALUES ($1, $2, 'other', 'sha256:x', 1, 1, $3)`, []any{other, user, nodeID}},
		{`INSERT INTO execs (id, sandbox_id, argv, generation) VALUES ($1, $2, '["true"]', 1)`, []any{execID, own}},
	} {
		if _, err := s.pool.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	nodeCtx := metadata.NewIncomingContext(ctx, metadata.Pairs("authorization", "Bearer "+raw))
	n := &nodeService{s: s}
	node, err := s.q.GetNode(ctx, nodeID)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now().UTC().Format(time.RFC3339Nano)

	n.recordExecObserved(ctx, node.ID, &nodev1.ExecObserved{ExecId: execID.String(), StartedAt: started, SandboxId: other.String()})
	if e, _ := s.q.GetExec(ctx, execID); e.StartedAt.Valid {
		t.Fatal("an observation from another Sandbox's record was recorded")
	}
	stream := &fakeOutputServer{ctx: nodeCtx, batches: []*nodev1.OutputBatch{{ExecId: execID.String(), SandboxId: other.String()}}}
	if err := n.ExecOutput(stream); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("output from another Sandbox's record: err = %v, want PermissionDenied", err)
	}

	n.recordExecObserved(ctx, node.ID, &nodev1.ExecObserved{ExecId: execID.String(), StartedAt: started, SandboxId: own.String()})
	if e, _ := s.q.GetExec(ctx, execID); !e.StartedAt.Valid {
		t.Fatal("the Exec's own observation was not recorded")
	}
	stream = &fakeOutputServer{ctx: nodeCtx, batches: []*nodev1.OutputBatch{{ExecId: execID.String(), SandboxId: own.String()}}}
	if err := n.ExecOutput(stream); err != nil {
		t.Fatalf("output from the Exec's own record: %v", err)
	}
}
