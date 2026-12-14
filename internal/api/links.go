package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/store"
)

// sandboxLinksMinor is the protocol minor that carries SandboxLinks.
const sandboxLinksMinor = 5

// sandboxAccessTargetMinor is the protocol minor that carries
// SandboxAccessTarget (node-protocol.md minor 10).
const sandboxAccessTargetMinor = 10

// linkPeerNodes is the distinct Nodes of a Sandbox's placed Service peers:
// the ready Endpoints of the Services it consumes, and the ready consumers of
// the Services it serves (api.md §3, runtime.md §15). A pending or stopped
// peer constrains nothing.
func linkPeerNodes(ctx context.Context, q *store.Queries, sb store.Sandbox) ([]uuid.UUID, error) {
	endpoints, err := q.ListBindingEndpointNodes(ctx, sb.ID)
	if err != nil {
		return nil, err
	}
	consumers, err := q.ListEndpointConsumerNodes(ctx, sb.ID)
	if err != nil {
		return nil, err
	}
	nodes := append(endpoints, consumers...)
	slices.SortFunc(nodes, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	return slices.Compact(nodes), nil
}

// unreachablePeer returns the first peer Node that node can neither be itself
// nor reach over a live Mesh path (runtime.md §15).
func unreachablePeer(peerNodes []uuid.UUID, node uuid.UUID, live func(a, b uuid.UUID) bool) (uuid.UUID, bool) {
	for _, peer := range peerNodes {
		if peer != node && !live(peer, node) {
			return peer, true
		}
	}
	return uuid.Nil, false
}

// linkPlaceable reports whether a Sandbox may go to node, given the distinct
// Nodes of its placed Service peers: each must be node itself or have a live
// Mesh path to it (runtime.md §15).
func linkPlaceable(peerNodes []uuid.UUID, node uuid.UUID, live func(a, b uuid.UUID) bool) bool {
	_, unreachable := unreachablePeer(peerNodes, node, live)
	return !unreachable
}

// sandboxLinks pushes each Node its SandboxLinks when the set changed,
// including on an address change at start or stop (runtime.md §13), and marks
// the running Endpoints an Agent has not seen yet. The set is compiled only
// from Service Bindings and ready Endpoints; there is no user-facing Link.
func (r *reconciler) sandboxLinks(ctx context.Context) {
	// The flag is persistent: it is set the first time a Sandbox becomes an
	// Endpoint and never cleared (api.md §3, schema.md).
	if _, err := r.s.q.MarkSandboxLinkTargets(ctx); err != nil {
		r.s.log.Warn("reconcile: mark link targets", "error", err)
		return
	}
	access, err := r.s.q.ListServiceAccessEnds(ctx)
	if err != nil {
		r.s.log.Warn("reconcile: list service access edges", "error", err)
		return
	}
	nodes, err := r.s.q.ListAllNodes(ctx)
	if err != nil {
		r.s.log.Warn("reconcile: list nodes for sandbox links", "error", err)
		return
	}
	services, err := r.s.q.ListNodeServices(ctx)
	if err != nil {
		r.s.log.Warn("reconcile: list node services", "error", err)
		return
	}
	r.pushSandboxLinks(nodes, access)
	r.pushSandboxAccessTargets(ctx, nodes)
	r.pushServices(nodes, services)
}

// serviceAccessByNode cuts each Node's Access Edges from the Binding × ready
// endpoint rows: an edge goes to the Node of each addressed end
// (node-protocol.md).
func serviceAccessByNode(rows []store.ListServiceAccessEndsRow) map[uuid.UUID][]*nodev1.SandboxLink {
	out := map[uuid.UUID][]*nodev1.SandboxLink{}
	for _, row := range rows {
		link := &nodev1.SandboxLink{
			TargetId: row.TargetID.String(), TargetAddress: row.TargetAddress,
			SourceId: row.SourceID.String(), SourceAddress: row.SourceAddress,
		}
		for _, port := range row.Ports {
			link.Ports = append(link.Ports, uint32(port))
		}
		out[row.TargetNodeID] = append(out[row.TargetNodeID], link)
		if row.SourceNodeID != nil && *row.SourceNodeID != row.TargetNodeID {
			out[*row.SourceNodeID] = append(out[*row.SourceNodeID], link)
		}
	}
	return out
}

// pushSandboxLinks sends the set of compiled Access Edges under a command id
// derived from its content, so the hub's dedupe sends it once per connection
// and a changed set is a new command. An Agent older than the Links minor is
// never sent it.
func (r *reconciler) pushSandboxLinks(nodes []store.Node, access []store.ListServiceAccessEndsRow) {
	byNode := serviceAccessByNode(access)
	if r.linksSent == nil {
		r.linksSent = map[uuid.UUID]string{}
	}
	forgetOthers(r.linksSent, nodes)
	for _, n := range nodes {
		if n.ProtoMinor == nil || *n.ProtoMinor < sandboxLinksMinor {
			continue
		}
		msg := &nodev1.SandboxLinks{Links: byNode[n.ID]}
		r.pushSet(r.linksSent, n.ID, "sandbox-links",
			&nodev1.ControlMessage{Message: &nodev1.ControlMessage_SandboxLinks{SandboxLinks: msg}})
	}
}

// pushSandboxAccessTargets tells each Node's Agent that a running Sandbox is
// an Access Edge endpoint: the Sandbox may have joined a Service after it
// started, and the flag must be recorded without recreating it
// (node-protocol.md). The command id is content-derived, so it is sent once
// per connection and again after a reconnect.
func (r *reconciler) pushSandboxAccessTargets(ctx context.Context, nodes []store.Node) {
	rows, err := r.s.q.ListSandboxAccessTargets(ctx)
	if err != nil {
		r.s.log.Warn("reconcile: list sandbox access targets", "error", err)
		return
	}
	capable := make(map[uuid.UUID]bool, len(nodes))
	for _, n := range nodes {
		capable[n.ID] = n.ProtoMinor != nil && *n.ProtoMinor >= sandboxAccessTargetMinor
	}
	for _, row := range rows {
		if row.NodeID == nil || !capable[*row.NodeID] {
			continue
		}
		r.hub.send(*row.NodeID, "sandbox-access-target:"+row.ID.String(), &nodev1.ControlMessage{
			Message: &nodev1.ControlMessage_SandboxAccessTarget{
				SandboxAccessTarget: &nodev1.SandboxAccessTarget{SandboxId: row.ID.String()},
			},
		})
	}
}

// forgetOthers drops the last sent set of every Node not in nodes.
func forgetOthers(sent map[uuid.UUID]string, nodes []store.Node) {
	keep := map[uuid.UUID]bool{}
	for _, n := range nodes {
		keep[n.ID] = true
	}
	for id := range sent {
		if !keep[id] {
			delete(sent, id)
		}
	}
}

// pushSet sends a full-set message under a command id derived from its
// content, so the hub's dedupe sends it once per connection, a changed set is
// a new command, and a send the full queue refused is retried next sweep.
func (r *reconciler) pushSet(sent map[uuid.UUID]string, node uuid.UUID, kind string, msg *nodev1.ControlMessage) {
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	if err != nil {
		r.s.log.Warn("reconcile: encode "+kind, "node_id", node, "error", err)
		return
	}
	sum := sha256.Sum256(raw)
	id := kind + ":" + hex.EncodeToString(sum[:16])
	if prev := sent[node]; prev != id {
		// Forget the previous set, so returning to it later is resent.
		r.hub.failed(node, prev)
		sent[node] = id
	}
	r.hub.send(node, id, msg)
}
