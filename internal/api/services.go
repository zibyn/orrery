package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zibyn/orrery/internal/store"
)

// Limits from defaults.md (api.md §3: a Service over its owner's quota is
// 429 quota_exceeded; the per-resource limits are 400 invalid_request).
const (
	maxServicesPerOwner = 32
	maxServicePorts     = 16
	maxServiceEndpoints = 16
	maxSandboxBindings  = 16
	maxServiceNameLen   = 63
	minServicePort      = 1
	maxServicePort      = 65535
)

// Audit actions for Service, Endpoint and Binding mutations (api.md §3).
const (
	auditServiceCreate         = "service.create"
	auditServiceDelete         = "service.delete"
	auditServiceEndpointCreate = "service.endpoint.create"
	auditServiceEndpointReady  = "service.endpoint.ready"
	auditServiceEndpointDelete = "service.endpoint.delete"
	auditSandboxBindingCreate  = "sandbox.binding.create"
	auditSandboxBindingDelete  = "sandbox.binding.delete"
)

// serviceAuditActions is the complete set of Audit actions api.md §3 lists
// for Service, Endpoint and Binding mutations.
var serviceAuditActions = []string{
	auditServiceCreate,
	auditServiceDelete,
	auditServiceEndpointCreate,
	auditServiceEndpointReady,
	auditServiceEndpointDelete,
	auditSandboxBindingCreate,
	auditSandboxBindingDelete,
}

// An RFC 1123 label: lowercase alphanumerics and interior hyphens, at most
// maxServiceNameLen characters, never starting or ending with a hyphen.
var serviceNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

type createServiceRequest struct {
	Name             string   `json:"name"`
	Ports            []int32  `json:"ports"`
	AllowedConsumers []string `json:"allowed_consumers"`
}

type createServiceEndpointRequest struct {
	SandboxID string `json:"sandbox_id"`
}

type updateServiceEndpointRequest struct {
	Ready bool `json:"ready"`
}

type createSandboxBindingRequest struct {
	Service string `json:"service"`
}

// serviceEndpointDTO carries the Sandbox's current state and address; a
// Sandbox that is not running has an empty address.
type serviceEndpointDTO struct {
	SandboxID string `json:"sandbox_id"`
	State     string `json:"state"`
	Address   string `json:"address"`
	Ready     bool   `json:"ready"`
}

type serviceDTO struct {
	ID               string               `json:"id"`
	Name             string               `json:"name"`
	Ports            []int32              `json:"ports"`
	AllowedConsumers []string             `json:"allowed_consumers"`
	Endpoints        []serviceEndpointDTO `json:"endpoints"`
}

type serviceList struct {
	Items      []serviceDTO `json:"items"`
	NextCursor *string      `json:"next_cursor"`
}

// sandboxBindingDTO names the Service a Binding authorises; the Binding
// stores no ports, Service.Ports is the whole grant.
type sandboxBindingDTO struct {
	SandboxID   string  `json:"sandbox_id"`
	ServiceID   string  `json:"service_id"`
	ServiceName string  `json:"service_name"`
	Ports       []int32 `json:"ports"`
}

type sandboxBindingList struct {
	Items      []sandboxBindingDTO `json:"items"`
	NextCursor *string             `json:"next_cursor"`
}

func validServiceName(name string) bool {
	return len(name) <= maxServiceNameLen && serviceNamePattern.MatchString(name)
}

func servicePortsProblem(ports []int32) (code, detail string) {
	if len(ports) == 0 {
		return "invalid_request", "ports must list at least one port"
	}
	if len(ports) > maxServicePorts {
		return "invalid_request", fmt.Sprintf("a Service has at most %d ports", maxServicePorts)
	}
	for _, port := range ports {
		if port < minServicePort || port > maxServicePort {
			return "invalid_request", fmt.Sprintf("each port must be between %d and %d", minServicePort, maxServicePort)
		}
	}
	return "", ""
}

func (s *Server) handleCreateService(w http.ResponseWriter, r *http.Request, p *principal) {
	key, ok := idempotencyKey(r)
	if !ok {
		writeProblem(w, "invalid_request", "Idempotency-Key is too long")
		return
	}
	ctx := r.Context()
	lookup := func() (store.Service, error) {
		return s.q.GetServiceByIdempotencyKey(ctx, store.GetServiceByIdempotencyKeyParams{
			OwnerID: p.user.ID, IdempotencyKey: key,
		})
	}
	if replayOr(s, w, "look up idempotent Service", key, lookup, func(svc store.Service) {
		writeJSON(w, http.StatusOK, s.serviceToDTO(ctx, svc))
	}) {
		return
	}

	var req createServiceRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if !validServiceName(req.Name) {
		writeProblem(w, "invalid_request", fmt.Sprintf("name must be an RFC 1123 label of at most %d characters", maxServiceNameLen))
		return
	}
	if code, detail := servicePortsProblem(req.Ports); code != "" {
		writeProblem(w, code, detail)
		return
	}
	consumers, ok := s.resolveAllowedConsumers(w, ctx, p, req.AllowedConsumers)
	if !ok {
		return
	}
	id, err := uuid.NewV7()
	if err != nil {
		s.internal(w, "generate Service id", err)
		return
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.internal(w, "begin transaction", err)
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	q := s.q.WithTx(tx)
	// Serialize the owner's creates so two requests cannot both pass the
	// per-owner Service limit.
	if _, err := q.LockUser(ctx, p.user.ID); err != nil {
		s.internal(w, "lock User for Service quota", err)
		return
	}
	count, err := q.CountServices(ctx, p.user.ID)
	if err != nil {
		s.internal(w, "count Services", err)
		return
	}
	if count >= maxServicesPerOwner {
		writeProblem(w, "quota_exceeded", fmt.Sprintf("an owner may hold at most %d Services", maxServicesPerOwner))
		return
	}
	svc, err := q.CreateService(ctx, store.CreateServiceParams{
		ID: id, OwnerID: p.user.ID, Name: req.Name, Ports: req.Ports,
		AllowedConsumers: consumers, IdempotencyKey: key,
	})
	if err != nil {
		if isUniqueViolation(err) {
			_ = tx.Rollback(ctx)
			if existing, replayed := replayConflict(key, err, lookup); replayed {
				writeJSON(w, http.StatusOK, s.serviceToDTO(ctx, existing))
				return
			}
			if uniqueViolation(err) == "services_owner_name" {
				writeProblem(w, "conflict", "a Service with that name already exists")
				return
			}
		}
		s.internal(w, "create Service", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.internal(w, "commit Service", err)
		return
	}
	s.audit(ctx, p, auditServiceCreate, "service", svc.ID.String(), map[string]any{"name": svc.Name})
	writeJSON(w, http.StatusCreated, s.serviceToDTO(ctx, svc))
}

// resolveAllowedConsumers validates the optional allow list: each entry is a
// Sandbox of the same owner, and a local Runtime is unsupported.
func (s *Server) resolveAllowedConsumers(w http.ResponseWriter, ctx context.Context, p *principal, ids []string) ([]uuid.UUID, bool) {
	out := make([]uuid.UUID, 0, len(ids))
	seen := make(map[uuid.UUID]bool, len(ids))
	for _, raw := range ids {
		id, err := uuid.Parse(raw)
		if err != nil {
			writeProblem(w, "invalid_request", "allowed_consumers must be Sandbox ids")
			return nil, false
		}
		if seen[id] {
			continue
		}
		sb, err := s.q.GetSandbox(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && sb.OwnerID != p.user.ID) {
			writeProblem(w, "invalid_request", "allowed_consumers must name the caller's Sandboxes")
			return nil, false
		}
		if err != nil {
			s.internal(w, "look up allowed consumer", err)
			return nil, false
		}
		if rejectLocalServiceParticipant(w, sb, "Services") {
			return nil, false
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, true
}

// rejectLocalServiceParticipant writes 422 unsupported for a Local Runtime
// Sandbox; role names the response's "Services" or "Bindings". Service
// resources need a container Sandbox's network (api.md §2, §3).
func rejectLocalServiceParticipant(w http.ResponseWriter, sb store.Sandbox, role string) bool {
	if sb.Runtime != "local" {
		return false
	}
	writeProblem(w, "unsupported", "runtime: local does not support "+role)
	return true
}

// sameOwnerProblem writes the same 404 as a missing row when a Service row
// belongs to another owner. Service Endpoints and Bindings require both sides
// in one owner's account: an admin may read a foreign row through
// loadVisible, but participation still follows the row's owner.
func sameOwnerProblem(w http.ResponseWriter, rowOwner, owner uuid.UUID, noun string) bool {
	if rowOwner == owner {
		return false
	}
	writeProblem(w, "not_found", "no such "+noun)
	return true
}

func (s *Server) handleListServices(w http.ResponseWriter, r *http.Request, p *principal) {
	rows, next, ok := readPage(s, w, r, "list Services", parseCursor,
		func(ctx context.Context, limit int32, after *uuid.UUID) ([]store.Service, error) {
			return s.q.ListServices(ctx, store.ListServicesParams{OwnerID: p.user.ID, After: after, Limit: limit})
		},
		func(svc store.Service) string { return EncodeCursor(svc.ID) })
	if !ok {
		return
	}
	list := serviceList{Items: make([]serviceDTO, 0, len(rows)), NextCursor: next}
	for _, row := range rows {
		list.Items = append(list.Items, s.serviceToDTO(r.Context(), row))
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleGetService(w http.ResponseWriter, r *http.Request, p *principal) {
	svc, ok := s.serviceFromPath(w, r, p)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.serviceToDTO(r.Context(), svc))
}

// handleDeleteService tombstones the Service and removes its Endpoint and
// Binding rows; the Sandboxes themselves stay (api.md §3).
func (s *Server) handleDeleteService(w http.ResponseWriter, r *http.Request, p *principal) {
	svc, ok := s.serviceFromPath(w, r, p)
	if !ok {
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.internal(w, "begin transaction", err)
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	q := s.q.WithTx(tx)
	deleted, err := q.MarkServiceDeleted(ctx, svc.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeProblem(w, "not_found", "no such Service")
		return
	}
	if err != nil {
		s.internal(w, "delete Service", err)
		return
	}
	if err := q.DeleteServiceEndpoints(ctx, svc.ID); err != nil {
		s.internal(w, "delete Service Endpoints", err)
		return
	}
	if err := q.DeleteServiceBindings(ctx, svc.ID); err != nil {
		s.internal(w, "delete Service Bindings", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.internal(w, "commit Service deletion", err)
		return
	}
	s.audit(ctx, p, auditServiceDelete, "service", svc.ID.String(), nil)
	s.changed(ctx)
	writeJSON(w, http.StatusAccepted, s.serviceToDTO(ctx, deleted))
}

func (s *Server) handleCreateServiceEndpoint(w http.ResponseWriter, r *http.Request, p *principal) {
	svc, ok := s.serviceFromPath(w, r, p)
	if !ok {
		return
	}
	var req createServiceEndpointRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	sandboxID, err := uuid.Parse(req.SandboxID)
	if err != nil {
		writeProblem(w, "invalid_request", "sandbox_id must be a UUID")
		return
	}
	ctx := r.Context()
	sb, err := s.q.GetSandbox(ctx, sandboxID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeProblem(w, "not_found", "no such Sandbox")
		return
	}
	if err != nil {
		s.internal(w, "get endpoint Sandbox", err)
		return
	}
	if sameOwnerProblem(w, sb.OwnerID, svc.OwnerID, "Sandbox") {
		return
	}
	if rejectLocalServiceParticipant(w, sb, "Services") {
		return
	}
	if !s.servicePlaceable(w, ctx, sb) {
		return
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.internal(w, "begin transaction", err)
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	q := s.q.WithTx(tx)
	// The row lock serializes Endpoint creation so the count below cannot be
	// exceeded by two requests that both saw room.
	if _, err := q.LockService(ctx, svc.ID); errors.Is(err, pgx.ErrNoRows) {
		writeProblem(w, "not_found", "no such Service")
		return
	} else if err != nil {
		s.internal(w, "lock Service", err)
		return
	}
	// The natural key makes a repeat idempotent (api.md §3).
	if _, err := q.GetServiceEndpoint(ctx, store.GetServiceEndpointParams{ServiceID: svc.ID, SandboxID: sandboxID}); err == nil {
		writeJSON(w, http.StatusOK, s.serviceToDTO(ctx, svc))
		return
	} else if !errors.Is(err, pgx.ErrNoRows) {
		s.internal(w, "look up Endpoint", err)
		return
	}
	// A placed Endpoint may only join a Service whose placed consumers are on
	// the same Node or reachable over the Mesh (runtime.md §15). A pending or
	// stopped Endpoint is not placed and constrains nothing.
	if !s.checkServicePlacement(w, ctx, q, svc.ID, sb, peerConsumers) {
		return
	}
	count, err := q.CountServiceEndpoints(ctx, svc.ID)
	if err != nil {
		s.internal(w, "count Endpoints", err)
		return
	}
	if count >= maxServiceEndpoints {
		writeProblem(w, "invalid_request", fmt.Sprintf("a Service has at most %d Endpoints", maxServiceEndpoints))
		return
	}
	if _, err := q.CreateServiceEndpoint(ctx, store.CreateServiceEndpointParams{ServiceID: svc.ID, SandboxID: sandboxID}); err != nil {
		s.internal(w, "create Endpoint", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.internal(w, "commit Endpoint", err)
		return
	}
	s.audit(ctx, p, auditServiceEndpointCreate, "service", svc.ID.String(), map[string]any{"sandbox_id": sandboxID.String()})
	s.changed(ctx)
	writeJSON(w, http.StatusCreated, s.serviceToDTO(ctx, svc))
}

func (s *Server) handleSetServiceEndpointReady(w http.ResponseWriter, r *http.Request, p *principal) {
	svc, ok := s.serviceFromPath(w, r, p)
	if !ok {
		return
	}
	sandboxID, ok := pathUUID(r, "sandbox_id")
	if !ok {
		writeProblem(w, "invalid_request", "sandbox_id must be a UUID")
		return
	}
	var req updateServiceEndpointRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	endpoint, err := s.q.GetServiceEndpoint(ctx, store.GetServiceEndpointParams{ServiceID: svc.ID, SandboxID: sandboxID})
	if errors.Is(err, pgx.ErrNoRows) {
		writeProblem(w, "not_found", "no such Endpoint")
		return
	}
	if err != nil {
		s.internal(w, "get Endpoint", err)
		return
	}
	// Only a ready Sandbox may become a ready Endpoint (api.md §2 conflict).
	if req.Ready && !endpoint.Ready {
		sb, err := s.q.GetSandbox(ctx, sandboxID)
		if errors.Is(err, pgx.ErrNoRows) {
			writeProblem(w, "not_found", "no such Sandbox")
			return
		}
		if err != nil {
			s.internal(w, "get Endpoint Sandbox", err)
			return
		}
		if SandboxState(sb.State) != SandboxReady {
			writeProblem(w, "conflict", "the Sandbox is not ready")
			return
		}
		// A ready Endpoint enters DNS and the Access Edges, so a placed one
		// must also meet creation's Node and Mesh constraints: an Endpoint may
		// not become reachable from a consumer it cannot reach (api.md §3,
		// runtime.md §15).
		if !s.servicePlaceable(w, ctx, sb) {
			return
		}
		if !s.checkServicePlacement(w, ctx, s.q, svc.ID, sb, peerConsumers) {
			return
		}
	}
	if endpoint.Ready == req.Ready {
		writeJSON(w, http.StatusOK, s.serviceToDTO(ctx, svc))
		return
	}
	if _, err := s.q.SetServiceEndpointReady(ctx, store.SetServiceEndpointReadyParams{
		ServiceID: svc.ID, SandboxID: sandboxID, Ready: req.Ready,
	}); err != nil {
		s.internal(w, "set Endpoint ready", err)
		return
	}
	s.audit(ctx, p, auditServiceEndpointReady, "service", svc.ID.String(),
		map[string]any{"sandbox_id": sandboxID.String(), "ready": req.Ready})
	s.changed(ctx)
	writeJSON(w, http.StatusOK, s.serviceToDTO(ctx, svc))
}

func (s *Server) handleDeleteServiceEndpoint(w http.ResponseWriter, r *http.Request, p *principal) {
	svc, ok := s.serviceFromPath(w, r, p)
	if !ok {
		return
	}
	sandboxID, ok := pathUUID(r, "sandbox_id")
	if !ok {
		writeProblem(w, "invalid_request", "sandbox_id must be a UUID")
		return
	}
	ctx := r.Context()
	removed, err := s.q.DeleteServiceEndpoint(ctx, store.DeleteServiceEndpointParams{ServiceID: svc.ID, SandboxID: sandboxID})
	if err != nil {
		s.internal(w, "delete Endpoint", err)
		return
	}
	if removed == 0 {
		writeProblem(w, "not_found", "no such Endpoint")
		return
	}
	s.audit(ctx, p, auditServiceEndpointDelete, "service", svc.ID.String(), map[string]any{"sandbox_id": sandboxID.String()})
	s.changed(ctx)
	writeJSON(w, http.StatusAccepted, s.serviceToDTO(ctx, svc))
}

func (s *Server) handleCreateSandboxBinding(w http.ResponseWriter, r *http.Request, p *principal) {
	consumerID, ok := pathUUID(r, "id")
	if !ok {
		writeProblem(w, "invalid_request", "id must be a UUID")
		return
	}
	ctx := r.Context()
	consumer, ok := s.getOwnedSandbox(w, ctx, p, consumerID)
	if !ok {
		return
	}
	if rejectLocalServiceParticipant(w, consumer, "Bindings") {
		return
	}
	var req createSandboxBindingRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	serviceID, err := uuid.Parse(req.Service)
	if err != nil {
		writeProblem(w, "invalid_request", "service must be a Service id")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.internal(w, "begin transaction", err)
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after commit
	q := s.q.WithTx(tx)
	// Locking the Service makes a concurrent delete either win (no row here)
	// or wait for this insert and then remove the Binding with the Service.
	svc, err := q.LockService(ctx, serviceID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeProblem(w, "not_found", "no such Service")
		return
	}
	if err != nil {
		s.internal(w, "lock Bound Service", err)
		return
	}
	if sameOwnerProblem(w, svc.OwnerID, consumer.OwnerID, "Service") {
		return
	}
	// The consumer row lock serializes Binding creates for it, so the count
	// below cannot be exceeded and a repeat sees the first insert.
	consumer, err = q.LockSandbox(ctx, consumer.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeProblem(w, "not_found", "no such Sandbox")
		return
	}
	if err != nil {
		s.internal(w, "lock consumer Sandbox", err)
		return
	}
	if !s.servicePlaceable(w, ctx, consumer) {
		return
	}
	if len(svc.AllowedConsumers) > 0 && !slices.Contains(svc.AllowedConsumers, consumer.ID) {
		writeProblem(w, "permission_denied", "the Sandbox is not an allowed consumer of the Service")
		return
	}
	// The natural key makes a repeat idempotent (api.md §3).
	if _, err := q.GetSandboxBinding(ctx, store.GetSandboxBindingParams{SandboxID: consumer.ID, ServiceID: svc.ID}); err == nil {
		writeJSON(w, http.StatusOK, bindingToDTO(consumer.ID, svc))
		return
	} else if !errors.Is(err, pgx.ErrNoRows) {
		s.internal(w, "look up Binding", err)
		return
	}
	// A placed consumer may only bind a Service whose ready Endpoints are on
	// the same Node or reachable over the Mesh (runtime.md §15). A pending or
	// stopped consumer is not placed and constrains nothing.
	if !s.checkServicePlacement(w, ctx, q, svc.ID, consumer, peerEndpoints) {
		return
	}
	count, err := q.CountSandboxBindings(ctx, consumer.ID)
	if err != nil {
		s.internal(w, "count Bindings", err)
		return
	}
	if count >= maxSandboxBindings {
		writeProblem(w, "invalid_request", fmt.Sprintf("a Sandbox has at most %d Bindings", maxSandboxBindings))
		return
	}
	if _, err := q.CreateSandboxBinding(ctx, store.CreateSandboxBindingParams{SandboxID: consumer.ID, ServiceID: svc.ID}); err != nil {
		if isUniqueViolation(err) {
			_ = tx.Rollback(ctx)
			_, lookupErr := s.q.GetSandboxBinding(ctx, store.GetSandboxBindingParams{
				SandboxID: consumer.ID, ServiceID: svc.ID,
			})
			if lookupErr != nil {
				s.internal(w, "look up concurrent Binding", lookupErr)
				return
			}
			writeJSON(w, http.StatusOK, bindingToDTO(consumer.ID, svc))
			return
		}
		s.internal(w, "create Binding", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.internal(w, "commit Binding", err)
		return
	}
	s.audit(ctx, p, auditSandboxBindingCreate, "sandbox", consumer.ID.String(), map[string]any{"service_id": svc.ID.String()})
	s.changed(ctx)
	writeJSON(w, http.StatusCreated, bindingToDTO(consumer.ID, svc))
}

func (s *Server) handleListSandboxBindings(w http.ResponseWriter, r *http.Request, p *principal) {
	consumerID, ok := pathUUID(r, "id")
	if !ok {
		writeProblem(w, "invalid_request", "id must be a UUID")
		return
	}
	if _, ok := s.getOwnedSandbox(w, r.Context(), p, consumerID); !ok {
		return
	}
	rows, next, ok := readPage(s, w, r, "list Bindings", parseCursor,
		func(ctx context.Context, limit int32, after *uuid.UUID) ([]store.ListSandboxBindingsRow, error) {
			return s.q.ListSandboxBindings(ctx, store.ListSandboxBindingsParams{
				SandboxID: consumerID, After: after, Limit: limit,
			})
		},
		func(row store.ListSandboxBindingsRow) string { return EncodeCursor(row.ServiceID) })
	if !ok {
		return
	}
	list := sandboxBindingList{Items: make([]sandboxBindingDTO, 0, len(rows)), NextCursor: next}
	for _, row := range rows {
		list.Items = append(list.Items, sandboxBindingDTO{
			SandboxID: row.SandboxID.String(), ServiceID: row.ServiceID.String(),
			ServiceName: row.Name, Ports: row.Ports,
		})
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleDeleteSandboxBinding(w http.ResponseWriter, r *http.Request, p *principal) {
	consumerID, ok := pathUUID(r, "id")
	if !ok {
		writeProblem(w, "invalid_request", "id must be a UUID")
		return
	}
	serviceID, ok := pathUUID(r, "service")
	if !ok {
		writeProblem(w, "invalid_request", "service must be a Service id")
		return
	}
	ctx := r.Context()
	consumer, ok := s.getOwnedSandbox(w, ctx, p, consumerID)
	if !ok {
		return
	}
	svc, err := s.q.GetService(ctx, serviceID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeProblem(w, "not_found", "no such Service")
		return
	}
	if err != nil {
		s.internal(w, "get Bound Service", err)
		return
	}
	if sameOwnerProblem(w, svc.OwnerID, consumer.OwnerID, "Service") {
		return
	}
	removed, err := s.q.DeleteSandboxBinding(ctx, store.DeleteSandboxBindingParams{SandboxID: consumer.ID, ServiceID: svc.ID})
	if err != nil {
		s.internal(w, "delete Binding", err)
		return
	}
	if removed == 0 {
		writeProblem(w, "not_found", "no such Binding")
		return
	}
	s.audit(ctx, p, auditSandboxBindingDelete, "sandbox", consumer.ID.String(), map[string]any{"service_id": svc.ID.String()})
	s.changed(ctx)
	writeJSON(w, http.StatusAccepted, bindingToDTO(consumer.ID, svc))
}

// clearUnreadyEndpoints is the one home of the reverse readiness transition:
// an Endpoint is ready only while its Sandbox is, so any Sandbox that left
// ready — stopping, stopped, failed, deleting, deleted or lost with its Node —
// has its Endpoints cleared here, whatever lifecycle path moved it. Running on
// the whole invariant (rather than a list of terminal states) also catches a
// stop and restart between two ticks. The Reconciler calls it before the
// Services and SandboxLinks push, so DNS and the Access Edges drop the Endpoint
// on the same tick. The change is system-caused: it is audited without an
// actor.
func (r *reconciler) clearUnreadyEndpoints(ctx context.Context) {
	rows, err := r.s.q.ClearUnreadyServiceEndpoints(ctx)
	if err != nil {
		if ctx.Err() == nil {
			r.s.log.Warn("reconcile: clear unready Endpoints", "error", err)
		}
		return
	}
	for _, row := range rows {
		r.s.auditAs(ctx, nil, nil, auditServiceEndpointReady, "service", row.ServiceID.String(),
			map[string]any{"sandbox_id": row.SandboxID.String(), "ready": false})
	}
}

// servicePlaceable reports whether a Service participant can be placed at
// all: some Node must enforce service_dns and sandbox_links (api.md §3). A
// participant that is already placed must run on such a Node itself, not
// merely share the cluster with one: its Node's Agent resolves DNS and
// enforces the Access Edge.
func (s *Server) servicePlaceable(w http.ResponseWriter, ctx context.Context, participant store.Sandbox) bool {
	nodes, err := s.q.ListAllNodes(ctx)
	if err != nil {
		s.internal(w, "list Nodes", err)
		return false
	}
	if !slices.ContainsFunc(nodes, serviceParticipantCapable) {
		writeProblem(w, "unsupported", "no Node enforces both service_dns and sandbox_links, so a Service Binding or Endpoint cannot be placed")
		return false
	}
	local, placed := placedNode(participant)
	if !placed {
		return true
	}
	node := slices.IndexFunc(nodes, func(node store.Node) bool { return node.ID == local })
	if node < 0 || !serviceParticipantCapable(nodes[node]) {
		writeProblem(w, "unsupported", "the Sandbox's Node does not enforce both service_dns and sandbox_links, so the Service Binding or Endpoint cannot be placed there")
		return false
	}
	return true
}

// placedNode returns the Node of a Sandbox that is ready and placed. A
// pending or stopped Sandbox is not placed and constrains nothing.
func placedNode(sb store.Sandbox) (uuid.UUID, bool) {
	if SandboxState(sb.State) != SandboxReady || sb.NodeID == nil {
		return uuid.Nil, false
	}
	return *sb.NodeID, true
}

// The peer side of a Service that constrains a placed participant.
const (
	peerEndpoints = true  // a consumer needs the Service's ready Endpoints
	peerConsumers = false // an Endpoint needs the Service's placed consumers
)

// checkServicePlacement checks a placed Service participant against the other
// side of svc.ID and writes 409 when any peer Node is not the same Node and
// has no live Mesh path (runtime.md §15). A pending or stopped participant is
// not placed and returns true.
func (s *Server) checkServicePlacement(w http.ResponseWriter, ctx context.Context, q *store.Queries,
	svcID uuid.UUID, participant store.Sandbox, peersAreEndpoints bool) bool {
	local, placed := placedNode(participant)
	if !placed {
		return true
	}
	peers, err := q.ListServicePeerNodes(ctx, store.ListServicePeerNodesParams{
		ServiceID: svcID, PeersEndpoints: peersAreEndpoints,
	})
	if err != nil {
		s.internal(w, "list Service peer Nodes", err)
		return false
	}
	return !s.placementConflict(w, local, peers)
}

// servicePeerNodes is the distinct Nodes of a Sandbox's placed Service peers:
// the ready Endpoints of the Services it consumes, and the ready consumers of
// the Services it serves (api.md §3, runtime.md §15). A pending or stopped
// peer constrains nothing.
func servicePeerNodes(ctx context.Context, q *store.Queries, sb store.Sandbox) ([]uuid.UUID, error) {
	nodes, err := q.ListSandboxServicePeerNodes(ctx, sb.ID)
	if err != nil {
		return nil, err
	}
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

// placementReachable reports whether a Sandbox may go to node, given the
// distinct Nodes of its placed Service peers: each must be node itself or
// have a live Mesh path to it (runtime.md §15).
func placementReachable(peerNodes []uuid.UUID, node uuid.UUID, live func(a, b uuid.UUID) bool) bool {
	_, unreachable := unreachablePeer(peerNodes, node, live)
	return !unreachable
}

// placementConflict writes 409 when a placed Service participant cannot reach
// one of the other side's placed Nodes: each must be the same Node or have a
// live Mesh path (runtime.md §15). The in-memory matrix is empty after a
// Control Plane restart until the next round of reports, so that counts as no
// path.
func (s *Server) placementConflict(w http.ResponseWriter, local uuid.UUID, peers []uuid.UUID) bool {
	now := time.Now()
	live := func(a, b uuid.UUID) bool { return s.mesh.live(a, b, now) }
	peer, unreachable := unreachablePeer(peers, local, live)
	if !unreachable {
		return false
	}
	writeProblem(w, "conflict", fmt.Sprintf(
		"Nodes %s and %s have no live Mesh path, so the Service Binding or Endpoint cannot be placed", local, peer))
	return true
}

// serviceFromPath loads the {id} Service, hiding another owner's behind 404.
func (s *Server) serviceFromPath(w http.ResponseWriter, r *http.Request, p *principal) (store.Service, bool) {
	id, ok := pathUUID(r, "id")
	if !ok {
		writeProblem(w, "invalid_request", "id must be a UUID")
		return store.Service{}, false
	}
	return loadVisible(s, w, r.Context(), p, id, "Service",
		func(ctx context.Context, id uuid.UUID) (store.Service, uuid.UUID, error) {
			svc, err := s.q.GetService(ctx, id)
			return svc, svc.OwnerID, err
		})
}

func (s *Server) serviceToDTO(ctx context.Context, svc store.Service) serviceDTO {
	dto := serviceDTO{
		ID: svc.ID.String(), Name: svc.Name, Ports: svc.Ports,
		AllowedConsumers: make([]string, 0, len(svc.AllowedConsumers)),
		Endpoints:        []serviceEndpointDTO{},
	}
	for _, id := range svc.AllowedConsumers {
		dto.AllowedConsumers = append(dto.AllowedConsumers, id.String())
	}
	if s.q == nil { // a Server without a database, in DTO unit tests
		return dto
	}
	rows, err := s.q.ListServiceEndpoints(ctx, svc.ID)
	if err != nil {
		s.log.Warn("list Service Endpoints", "service_id", svc.ID, "error", err)
		return dto
	}
	for _, row := range rows {
		dto.Endpoints = append(dto.Endpoints, serviceEndpointDTO{
			SandboxID: row.SandboxID.String(), State: row.State, Address: row.Address, Ready: row.Ready,
		})
	}
	return dto
}

func bindingToDTO(consumerID uuid.UUID, svc store.Service) sandboxBindingDTO {
	return sandboxBindingDTO{
		SandboxID: consumerID.String(), ServiceID: svc.ID.String(),
		ServiceName: svc.Name, Ports: svc.Ports,
	}
}
