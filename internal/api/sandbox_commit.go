package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/store"
)

// handleCommitSandbox requests one commit of a ready Sandbox's filesystem and
// Volumes (api.md §3): commit_requested goes up by one and commit_pending
// stays true until a CommitSandbox result covers it.
func (s *Server) handleCommitSandbox(w http.ResponseWriter, r *http.Request, p *principal) {
	id, ok := pathUUID(r, "id")
	if !ok {
		writeProblem(w, "invalid_request", "id must be a UUID")
		return
	}
	key, ok := idempotencyKey(r)
	if !ok {
		writeProblem(w, "invalid_request", "Idempotency-Key is too long")
		return
	}
	ctx := r.Context()
	sb, ok := s.getOwnedSandbox(w, ctx, p, id)
	if !ok {
		return
	}
	// shortcut: only the last keyed request's key is kept, so replaying an
	// older key requests another commit, keep a key per request in its own
	// table if clients replay keys older than their last.
	replay := func(sb store.Sandbox) bool {
		return key != nil && sb.CommitIdempotencyKey != nil && *sb.CommitIdempotencyKey == *key
	}
	if replay(sb) {
		writeJSON(w, http.StatusAccepted, s.sandboxToDTO(ctx, sb))
		return
	}
	if SandboxState(sb.State) == SandboxReady && sb.NodeID != nil {
		node, err := s.q.GetNode(ctx, *sb.NodeID)
		if err != nil {
			s.internal(w, "get Sandbox Node", err)
			return
		}
		if !commitCapable(node) {
			writeProblem(w, "conflict", "the Sandbox's Node runs an Agent too old to commit a running Sandbox; that Node's Agent must be upgraded")
			return
		}
	}
	requested, err := s.q.RequestSandboxCommit(ctx, store.RequestSandboxCommitParams{ID: id, IdempotencyKey: key})
	if errors.Is(err, pgx.ErrNoRows) {
		// Not ready, or a concurrent request with the same key won.
		if current, getErr := s.q.GetSandbox(ctx, id); getErr == nil && replay(current) {
			writeJSON(w, http.StatusAccepted, s.sandboxToDTO(ctx, current))
			return
		}
		writeProblem(w, "conflict", "the Sandbox is not ready")
		return
	}
	if err != nil {
		s.internal(w, "request Sandbox commit", err)
		return
	}
	s.audit(ctx, p, "sandbox.commit", "sandbox", id.String(), nil)
	s.changed(ctx)
	writeJSON(w, http.StatusAccepted, s.sandboxToDTO(ctx, requested))
}

// commitSandboxMinor is the protocol minor that carries CommitSandbox.
const commitSandboxMinor = 7

// commitCapable reports whether a Node's Agent understands CommitSandbox; an
// older one would ignore it and commit_pending would never clear (ADR-0014).
func commitCapable(node store.Node) bool {
	return node.ProtoMinor != nil && *node.ProtoMinor >= commitSandboxMinor
}

// commitSandboxCommandPrefix names CommitSandbox by (sandbox_id, request), so
// a redelivery of one request is the same command (node-protocol.md).
const commitSandboxCommandPrefix = "commit-sandbox"

// commitSandbox sends CommitSandbox for a ready Sandbox's latest request, if
// its Node's Agent understands it.
func (r *reconciler) commitSandbox(ctx context.Context, sb store.Sandbox) {
	if sb.NodeID == nil {
		return
	}
	if node, err := r.s.q.GetNode(ctx, *sb.NodeID); err != nil || !commitCapable(node) {
		return
	}
	id := commandID(commitSandboxCommandPrefix, sb.ID, sb.CommitRequested)
	r.send(ctx, sb.NodeID, id, &nodev1.ControlMessage{Message: &nodev1.ControlMessage_CommitSandbox{
		CommitSandbox: &nodev1.CommitSandbox{
			CommandId: id, SandboxId: sb.ID.String(), Generation: sb.Generation, Request: sb.CommitRequested,
		},
	}})
}

// commitRequestFromCommandID is the Sandbox and request a CommitSandbox
// result refers to.
func commitRequestFromCommandID(id string) (uuid.UUID, int64, bool) {
	rest, ok := strings.CutPrefix(id, commitSandboxCommandPrefix+":")
	if !ok {
		return uuid.Nil, 0, false
	}
	sandboxPart, requestPart, ok := strings.Cut(rest, ":")
	if !ok {
		return uuid.Nil, 0, false
	}
	sandboxID, err := uuid.Parse(sandboxPart)
	if err != nil {
		return uuid.Nil, 0, false
	}
	request, err := strconv.ParseInt(requestPart, 10, 64)
	if err != nil {
		return uuid.Nil, 0, false
	}
	return sandboxID, request, true
}

// handleCommitCommandResult moves commit_done to the request a successful
// CommitSandbox covered; a failure leaves it for the Reconciler to send again.
func (n *nodeService) handleCommitCommandResult(ctx context.Context, node store.Node, result *nodev1.CommandResult) {
	sandboxID, request, ok := commitRequestFromCommandID(result.GetCommandId())
	if !ok || result.GetError() != "" {
		return
	}
	if _, err := n.s.q.AdvanceSandboxCommit(ctx, store.AdvanceSandboxCommitParams{
		ID: sandboxID, NodeID: &node.ID, Request: request,
	}); err != nil {
		n.s.log.Warn("advance Sandbox commit", "sandbox_id", sandboxID, "error", err)
	}
}
