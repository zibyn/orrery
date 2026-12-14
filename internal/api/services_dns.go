package api

import (
	"strings"

	"github.com/google/uuid"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/nodeproto"
	"github.com/zibyn/orrery/internal/store"
)

// serviceZone is an owner's DNS zone: the UUID without hyphens, then .orrery
// (api.md §3).
func serviceZone(owner uuid.UUID) string {
	return strings.ReplaceAll(owner.String(), "-", "") + ".orrery"
}

// servicesByNode cuts each Node's Services set from the Binding × ready
// Endpoint rows (node-protocol.md). Several Bindings or Endpoints of one
// Service on a Node collapse into one entry, and an Endpoint appears once
// however many Bindings repeat its row. A Service is identified by its owner
// and name, the same pair that identifies it in owner_zone.
func servicesByNode(rows []store.ListNodeServicesRow) map[uuid.UUID][]*nodev1.SandboxService {
	type serviceSet struct {
		service   *nodev1.SandboxService
		endpoints map[uuid.UUID]bool
	}
	type serviceKey struct {
		nodeID, ownerID uuid.UUID
		name            string
	}
	out := map[uuid.UUID][]*nodev1.SandboxService{}
	index := map[serviceKey]*serviceSet{}
	seenEndpoint := func(set *serviceSet, id uuid.UUID) bool {
		if id == uuid.Nil || set.endpoints[id] {
			return false
		}
		set.endpoints[id] = true
		return true
	}
	distinct := func(values []string) []string {
		seen := make(map[string]bool, len(values))
		out := make([]string, 0, len(values))
		for _, value := range values {
			if value == "" || seen[value] {
				continue
			}
			seen[value] = true
			out = append(out, value)
		}
		return out
	}
	for _, row := range rows {
		key := serviceKey{nodeID: row.NodeID, ownerID: row.OwnerID, name: row.Name}
		set := index[key]
		if set == nil {
			service := &nodev1.SandboxService{
				OwnerZone: serviceZone(row.OwnerID), Name: row.Name,
				ConsumerAddresses: distinct(row.ConsumerAddresses),
			}
			set = &serviceSet{service: service, endpoints: map[uuid.UUID]bool{}}
			index[key] = set
			out[row.NodeID] = append(out[row.NodeID], service)
		}
		// A Service with no ready Endpoint has one row with a zero id.
		if seenEndpoint(set, row.EndpointID) {
			set.service.Endpoints = append(set.service.Endpoints, &nodev1.ServiceEndpoint{
				Address: row.Address,
			})
		}
	}
	return out
}

// serviceParticipantCapable reports whether a Node may run a Service consumer
// or endpoint: its Agent understands the Service network minor and its
// self-check enforces service_dns for the zone and sandbox_links for the
// compiled Access Edge. The two self-checks are independent, so one can be
// reported without the other (api.md §3, runtime.md §13, §15).
func serviceParticipantCapable(node store.Node) bool {
	return nodeproto.MinorAtLeast(node.ProtoMinor, nodeproto.MinorServiceNetwork) &&
		nodeproto.CapabilityEnforced(node.Capabilities, nodeproto.CapServiceDNS) &&
		nodeproto.CapabilityEnforced(node.Capabilities, nodeproto.CapSandboxLinks)
}

// pushServices sends each Node its whole Services set under a content-derived
// command id, like SandboxLinks. An Agent older than the Service network
// minor is never sent it.
func (r *reconciler) pushServices(nodes []store.Node, rows []store.ListNodeServicesRow) {
	byNode := servicesByNode(rows)
	r.pushFullSet("services", nodes, nodeproto.MinorServiceNetwork, func(node store.Node) *nodev1.ControlMessage {
		return &nodev1.ControlMessage{
			Message: &nodev1.ControlMessage_Services{Services: &nodev1.Services{Services: byNode[node.ID]}},
		}
	})
}
