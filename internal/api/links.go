package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/nodeproto"
	"github.com/zibyn/orrery/internal/store"
)

// sandboxLinksMinor is the protocol minor that carries SandboxLinks.
const sandboxLinksMinor = 5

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
	r.pushFullSet("sandbox-links", nodes, sandboxLinksMinor, func(node store.Node) *nodev1.ControlMessage {
		msg := &nodev1.SandboxLinks{Links: byNode[node.ID]}
		return &nodev1.ControlMessage{Message: &nodev1.ControlMessage_SandboxLinks{SandboxLinks: msg}}
	})
}

// pushSandboxAccessTargets tells each Node's Agent that a running Sandbox is
// an Access Edge endpoint: the Sandbox may have joined a Service after it
// started, and the flag must be recorded without recreating it
// (node-protocol.md). The command id is fixed per Sandbox, so hub.send's
// per-connection id dedupe sends it once per connection and again after a
// reconnect.
func (r *reconciler) pushSandboxAccessTargets(ctx context.Context, nodes []store.Node) {
	rows, err := r.s.q.ListSandboxAccessTargets(ctx)
	if err != nil {
		r.s.log.Warn("reconcile: list sandbox access targets", "error", err)
		return
	}
	capable := make(map[uuid.UUID]bool, len(nodes))
	for _, n := range nodes {
		capable[n.ID] = nodeproto.MinorAtLeast(n.ProtoMinor, nodeproto.MinorServiceNetwork)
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

// pushFullSet sends each eligible Node a full-set message when the set
// changed. sent is kept per kind and drops Nodes that no longer exist;
// minMinor of zero applies no Agent version gate.
func (r *reconciler) pushFullSet(kind string, nodes []store.Node, minMinor uint32,
	build func(store.Node) *nodev1.ControlMessage) {
	if r.sent == nil {
		r.sent = map[string]map[uuid.UUID]string{}
	}
	sent := r.sent[kind]
	if sent == nil {
		sent = map[uuid.UUID]string{}
		r.sent[kind] = sent
	}
	forgetOthers(sent, nodes)
	for _, node := range nodes {
		if minMinor != 0 && !nodeproto.MinorAtLeast(node.ProtoMinor, minMinor) {
			continue
		}
		r.pushSet(sent, node.ID, kind, build(node))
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
