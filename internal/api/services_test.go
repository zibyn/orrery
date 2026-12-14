package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zibyn/orrery/internal/nodeproto"
	"github.com/zibyn/orrery/internal/store"
)

// The route table and OpenAPI document are one seam: the paths, methods,
// statuses and error codes are the contract in docs/spec/api.md §3.
func TestServiceRoutesAndOpenAPI(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	doc := s.OpenAPIDocument()
	paths, ok := doc["paths"].(map[string]any)
	if !ok {
		t.Fatal("OpenAPI document has no paths")
	}

	for _, tc := range []struct {
		method string
		path   string
		op     string
		status int
	}{
		{httpMethodPost, "/api/v1/services", "createService", 201},
		{httpMethodGet, "/api/v1/services", "listServices", 200},
		{httpMethodGet, "/api/v1/services/{id}", "getService", 200},
		{httpMethodDelete, "/api/v1/services/{id}", "deleteService", 202},
		{httpMethodPost, "/api/v1/services/{id}/endpoints", "createServiceEndpoint", 201},
		{httpMethodPatch, "/api/v1/services/{id}/endpoints/{sandbox_id}", "setServiceEndpointReady", 200},
		{httpMethodDelete, "/api/v1/services/{id}/endpoints/{sandbox_id}", "deleteServiceEndpoint", 202},
		{httpMethodPost, "/api/v1/sandboxes/{id}/bindings", "createSandboxBinding", 201},
		{httpMethodGet, "/api/v1/sandboxes/{id}/bindings", "listSandboxBindings", 200},
		{httpMethodDelete, "/api/v1/sandboxes/{id}/bindings/{service}", "deleteSandboxBinding", 202},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			item, ok := paths[tc.path].(map[string]any)
			if !ok {
				t.Fatalf("%s is not documented", tc.path)
			}
			op, ok := item[strings.ToLower(tc.method)].(map[string]any)
			if !ok {
				t.Fatalf("%s %s is not documented", tc.method, tc.path)
			}
			if op["operationId"] != tc.op {
				t.Fatalf("operationId = %v, want %s", op["operationId"], tc.op)
			}
			responses, _ := op["responses"].(map[string]any)
			if _, ok := responses[strconv.Itoa(tc.status)]; !ok {
				t.Fatalf("%s %s has no %d response", tc.method, tc.path, tc.status)
			}
			for _, status := range []string{"400", "404"} {
				if _, ok := responses[status]; !ok {
					t.Fatalf("%s %s has no %s problem response", tc.method, tc.path, status)
				}
			}
		})
	}

	schemas, _ := doc["components"].(map[string]any)["schemas"].(map[string]any)
	for _, name := range []string{
		"Service", "ServiceEndpoint", "ServiceList", "CreateServiceRequest",
		"CreateServiceEndpointRequest", "UpdateServiceEndpointRequest",
		"SandboxBinding", "SandboxBindingList", "CreateSandboxBindingRequest",
	} {
		if _, ok := schemas[name]; !ok {
			t.Errorf("schema %s is missing", name)
		}
	}
	service, _ := schemas["Service"].(map[string]any)
	if got := strings.Join(stringSlice(service["required"]), ","); got != "id,name,ports,allowed_consumers,endpoints" {
		t.Errorf("Service required = %s", got)
	}
	request, _ := schemas["CreateServiceRequest"].(map[string]any)
	if got := strings.Join(stringSlice(request["required"]), ","); got != "name,ports" {
		t.Errorf("CreateServiceRequest required = %s", got)
	}

	// The create endpoint advertises the catalog's unsupported (local) and
	// quota_exceeded outcomes (api.md §2, defaults.md).
	item, _ := paths["/api/v1/services"].(map[string]any)
	create, _ := item[strings.ToLower(httpMethodPost)].(map[string]any)
	responses, _ := create["responses"].(map[string]any)
	if responses == nil {
		t.Fatal("createService is not documented")
	}
	for _, status := range []string{"200", "422", "429"} {
		if _, ok := responses[status]; !ok {
			t.Errorf("createService has no %s response", status)
		}
	}
}

// The route table's methods are spelled the standard way.
const (
	httpMethodGet    = "GET"
	httpMethodPost   = "POST"
	httpMethodPatch  = "PATCH"
	httpMethodDelete = "DELETE"
)

func stringSlice(v any) []string {
	items, _ := v.([]string)
	return items
}

// containerSandbox creates a container Runtime Sandbox, the only kind a
// Service Endpoint or Binding may name.
func (a *volumeAPI) containerSandbox() sandboxDTO {
	a.t.Helper()
	return want[sandboxDTO](a.t, a.do(http.MethodPost, "/sandboxes", map[string]any{
		"cpu": 1, "memory": 1 << 20, "snapshot": a.readySnapshotVersion(a.user),
	}), http.StatusCreated)
}

// readySnapshotVersion makes a ready user SnapshotVersion for a container
// Sandbox of owner to pin.
func (a *volumeAPI) readySnapshotVersion(owner uuid.UUID) string {
	a.t.Helper()
	a.s.cfg.RegistryAddr = "registry.test"
	snap, err := a.s.q.CreateSnapshot(a.ctx, store.CreateSnapshotParams{
		ID: uuid.New(), OwnerID: &owner, Name: "snap-" + uuid.NewString()[:8],
	})
	if err != nil {
		a.t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	version, err := a.s.q.CreateSnapshotVersion(a.ctx, store.CreateSnapshotVersionParams{
		ID: uuid.New(), SnapshotID: snap.ID, Digest: &digest, State: "ready", Source: "import",
	})
	if err != nil {
		a.t.Fatal(err)
	}
	if _, err := a.s.q.SetSnapshotCurrentVersion(a.ctx, store.SetSnapshotCurrentVersionParams{
		ID: snap.ID, VersionID: &version.ID,
	}); err != nil {
		a.t.Fatal(err)
	}
	return version.ID.String()
}

// markReady takes a just-created Sandbox to ready the way the Agent does.
func (a *volumeAPI) markReady(id, address string) {
	a.t.Helper()
	sid := uuid.MustParse(id)
	if n, err := a.s.q.MarkSandboxReady(a.ctx, store.MarkSandboxReadyParams{ID: sid, Generation: 1}); err != nil || n != 1 {
		a.t.Fatalf("MarkSandboxReady = %d, %v", n, err)
	}
	if err := a.s.q.SetSandboxAddress(a.ctx, store.SetSandboxAddressParams{ID: sid, Generation: 1, Address: address}); err != nil {
		a.t.Fatal(err)
	}
}

// auditActions is the Audit Record actions for one target, oldest first.
func (a *volumeAPI) auditActions(target string) []string {
	a.t.Helper()
	rows, err := a.s.pool.Query(a.ctx, `SELECT action FROM audit_records WHERE target_id = $1 ORDER BY id`, target)
	if err != nil {
		a.t.Fatal(err)
	}
	defer rows.Close()
	var actions []string
	for rows.Next() {
		var action string
		if err := rows.Scan(&action); err != nil {
			a.t.Fatal(err)
		}
		actions = append(actions, action)
	}
	if err := rows.Err(); err != nil {
		a.t.Fatal(err)
	}
	return actions
}

func TestServiceCRUD(t *testing.T) {
	a := newVolumeAPI(t)

	created := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "postgres", "ports": []int{5432, 5433},
	}), http.StatusCreated)
	if created.Name != "postgres" || !slices.Equal(created.Ports, []int32{5432, 5433}) ||
		len(created.AllowedConsumers) != 0 || len(created.Endpoints) != 0 {
		t.Fatalf("created Service = %+v", created)
	}

	// The name is unique among the owner's undeleted Services.
	dup := a.do(http.MethodPost, "/services", map[string]any{"name": "postgres", "ports": []int{5432}})
	dup.want(t, http.StatusConflict)
	if code := problemCode(dup.body); code != "conflict" {
		t.Fatalf("duplicate name code = %q", code)
	}

	for _, name := range []string{"", "Upper", "-x", "x-", "x_y", "a.b", strings.Repeat("a", 64)} {
		a.do(http.MethodPost, "/services", map[string]any{"name": name, "ports": []int{1}}).want(t, http.StatusBadRequest)
	}
	for _, ports := range [][]int{{}, {0}, {65536}, {-1}} {
		a.do(http.MethodPost, "/services", map[string]any{"name": "valid-" + uuid.NewString()[:8], "ports": ports}).want(t, http.StatusBadRequest)
	}
	tooMany := make([]int, maxServicePorts+1)
	for i := range tooMany {
		tooMany[i] = 1000 + i
	}
	a.do(http.MethodPost, "/services", map[string]any{"name": "many-ports", "ports": tooMany}).want(t, http.StatusBadRequest)

	list := want[serviceList](t, a.do(http.MethodGet, "/services", nil), http.StatusOK)
	if len(list.Items) != 1 || list.Items[0].ID != created.ID {
		t.Fatalf("list = %+v, want just %s", list.Items, created.ID)
	}
	got := want[serviceDTO](t, a.do(http.MethodGet, "/services/"+created.ID, nil), http.StatusOK)
	if got.ID != created.ID {
		t.Fatalf("get = %+v", got)
	}

	// Another owner sees the same 404 as a missing Service.
	_, other := a.newUser()
	a.doAs(other, http.MethodGet, "/services/"+created.ID, nil).want(t, http.StatusNotFound)
	a.doAs(other, http.MethodDelete, "/services/"+created.ID, nil).want(t, http.StatusNotFound)

	deleted := want[serviceDTO](t, a.do(http.MethodDelete, "/services/"+created.ID, nil), http.StatusAccepted)
	if deleted.ID != created.ID || len(deleted.Endpoints) != 0 {
		t.Fatalf("deleted Service = %+v", deleted)
	}
	a.do(http.MethodGet, "/services/"+created.ID, nil).want(t, http.StatusNotFound)
	if list := want[serviceList](t, a.do(http.MethodGet, "/services", nil), http.StatusOK); len(list.Items) != 0 {
		t.Fatalf("list after delete = %+v", list.Items)
	}
	// The name is free again.
	a.do(http.MethodPost, "/services", map[string]any{"name": "postgres", "ports": []int{5432}}).want(t, http.StatusCreated)

	if actions := a.auditActions(created.ID); !slices.Equal(actions, []string{"service.create", "service.delete"}) {
		t.Fatalf("Service audit actions = %v", actions)
	}
}

// serviceDNSNode registers the Node posture the Endpoint and Binding tests
// need: proto_minor 10 and both service_dns and sandbox_links enforced
// (api.md §3).
func (a *volumeAPI) serviceDNSNode() {
	a.t.Helper()
	id := uuid.New()
	caps := capabilitySnapshot(a.t, "containerd", map[string]string{
		nodeproto.CapServiceDNS:   nodeproto.ValueEnforced,
		nodeproto.CapSandboxLinks: nodeproto.ValueEnforced,
	})
	if _, err := a.s.pool.Exec(a.ctx,
		`INSERT INTO nodes (id, name, token_hash, proto_major, proto_minor, capabilities)
		 VALUES ($1, $2, '', 1, 10, $3)`, id, "dns-"+id.String(), caps); err != nil {
		a.t.Fatal(err)
	}
	a.t.Cleanup(func() {
		_, _ = a.s.pool.Exec(a.ctx, `UPDATE sandboxes SET node_id = NULL WHERE node_id = $1`, id)
		_, _ = a.s.pool.Exec(a.ctx, `DELETE FROM nodes WHERE id = $1`, id)
	})
}

func TestServiceEndpoints(t *testing.T) {
	a := newVolumeAPI(t)
	a.serviceDNSNode()
	svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "cache", "ports": []int{6379},
	}), http.StatusCreated)
	sb := a.containerSandbox()
	a.markReady(sb.ID, "10.1.0.7")

	added := want[serviceDTO](t, a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{
		"sandbox_id": sb.ID,
	}), http.StatusCreated)
	if len(added.Endpoints) != 1 {
		t.Fatalf("endpoints = %+v", added.Endpoints)
	}
	ep := added.Endpoints[0]
	if ep.SandboxID != sb.ID || ep.Ready || ep.State != "ready" || ep.Address != "10.1.0.7" {
		t.Fatalf("endpoint = %+v", ep)
	}

	// Repeating the natural key returns the existing Endpoint.
	again := want[serviceDTO](t, a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{
		"sandbox_id": sb.ID,
	}), http.StatusOK)
	if len(again.Endpoints) != 1 {
		t.Fatalf("repeated add endpoints = %+v", again.Endpoints)
	}

	// ready is true only while the Sandbox is ready.
	pending := a.containerSandbox()
	added = want[serviceDTO](t, a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{
		"sandbox_id": pending.ID,
	}), http.StatusCreated)
	conflict := a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+pending.ID, map[string]any{"ready": true})
	conflict.want(t, http.StatusConflict)
	if code := problemCode(conflict.body); code != "conflict" {
		t.Fatalf("not-ready code = %q", code)
	}
	a.markReady(pending.ID, "10.1.0.8")
	ready := want[serviceDTO](t, a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+pending.ID, map[string]any{"ready": true}), http.StatusOK)
	if !ready.Endpoints[1].Ready {
		t.Fatalf("endpoints after ready = %+v", ready.Endpoints)
	}
	unready := want[serviceDTO](t, a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+pending.ID, map[string]any{"ready": false}), http.StatusOK)
	if unready.Endpoints[1].Ready {
		t.Fatalf("endpoint still ready = %+v", unready.Endpoints[1])
	}

	// An Endpoint that is not there answers 404.
	other := a.containerSandbox()
	a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+other.ID, map[string]any{"ready": true}).want(t, http.StatusNotFound)
	a.do(http.MethodDelete, "/services/"+svc.ID+"/endpoints/"+other.ID, nil).want(t, http.StatusNotFound)

	// Both sides must live in the same owner, and local is unsupported.
	otherID, otherToken := a.newUser()
	foreign := want[sandboxDTO](t, a.doAs(otherToken, http.MethodPost, "/sandboxes", map[string]any{
		"cpu": 1, "memory": 1 << 20, "snapshot": a.readySnapshotVersion(otherID),
	}), http.StatusCreated)
	a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": foreign.ID}).want(t, http.StatusNotFound)
	local := want[sandboxDTO](t, a.do(http.MethodPost, "/sandboxes", map[string]any{
		"runtime": "local", "cpu": 1, "memory": 1 << 20,
	}), http.StatusCreated)
	a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": local.ID}).want(t, http.StatusUnprocessableEntity)

	// The per-Service Endpoint limit is 16 (defaults.md).
	for i := len(added.Endpoints); i < maxServiceEndpoints; i++ {
		extra := a.containerSandbox()
		a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": extra.ID}).want(t, http.StatusCreated)
	}
	over := a.containerSandbox()
	a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": over.ID}).want(t, http.StatusBadRequest)

	// Removing an Endpoint is idempotent only until it is gone, then 404.
	a.do(http.MethodDelete, "/services/"+svc.ID+"/endpoints/"+sb.ID, nil).want(t, http.StatusAccepted)
	a.do(http.MethodDelete, "/services/"+svc.ID+"/endpoints/"+sb.ID, nil).want(t, http.StatusNotFound)

	// Deleting a Sandbox cascades its Endpoint rows; the Service stays.
	a.do(http.MethodDelete, "/sandboxes/"+pending.ID, nil).want(t, http.StatusAccepted)
	var rows int
	if err := a.s.pool.QueryRow(a.ctx, `SELECT count(*) FROM service_endpoints WHERE sandbox_id = $1`, uuid.MustParse(pending.ID)).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("Endpoint rows for a deleted Sandbox = %d, want 0", rows)
	}
	if got := want[serviceDTO](t, a.do(http.MethodGet, "/services/"+svc.ID, nil), http.StatusOK); len(got.Endpoints) != maxServiceEndpoints-2 {
		t.Fatalf("endpoints after Sandbox delete = %d, want %d", len(got.Endpoints), maxServiceEndpoints-2)
	}

	wantActions := []string{"service.create", "service.endpoint.create", "service.endpoint.create", "service.endpoint.ready", "service.endpoint.ready"}
	for i := 2; i < maxServiceEndpoints; i++ {
		wantActions = append(wantActions, "service.endpoint.create")
	}
	wantActions = append(wantActions, "service.endpoint.delete")
	got := a.auditActions(svc.ID)
	if !slices.Equal(got, wantActions) {
		t.Fatalf("Service audit actions = %v, want %v", got, wantActions)
	}
}

// api.md §3: when a Sandbox leaves ready, the Control Plane clears its
// Endpoint's ready so it drops out of DNS and the Access Edges, and records
// the automatic change without an actor.
func TestEndpointReadyClearedWhenSandboxStops(t *testing.T) {
	a := newVolumeAPI(t)
	a.serviceDNSNode()
	svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "cache", "ports": []int{6379},
	}), http.StatusCreated)
	sb := a.containerSandbox()
	a.markReady(sb.ID, "10.1.0.7")
	a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": sb.ID}).want(t, http.StatusCreated)
	a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+sb.ID, map[string]any{"ready": true}).want(t, http.StatusOK)

	a.do(http.MethodPost, "/sandboxes/"+sb.ID+"/stop", nil).want(t, http.StatusAccepted)
	a.s.reconcile.once(a.ctx)

	got := want[serviceDTO](t, a.do(http.MethodGet, "/services/"+svc.ID, nil), http.StatusOK)
	if len(got.Endpoints) != 1 || got.Endpoints[0].State != "stopped" || got.Endpoints[0].Ready {
		t.Fatalf("Endpoint after the Sandbox stopped = %+v, want stopped and not ready", got.Endpoints)
	}
	var actor *uuid.UUID
	if err := a.s.pool.QueryRow(a.ctx,
		`SELECT actor_user_id FROM audit_records WHERE target_id = $1 AND action = 'service.endpoint.ready' ORDER BY id DESC LIMIT 1`,
		svc.ID).Scan(&actor); err != nil {
		t.Fatal(err)
	}
	if actor != nil {
		t.Fatalf("automatic ready clear was audited with actor %s, want none", actor)
	}
}

// markReadyCurrent takes a restarted Sandbox to ready at its current
// generation, the way the Agent's running report does.
func (a *volumeAPI) markReadyCurrent(id, address string) {
	a.t.Helper()
	sid := uuid.MustParse(id)
	var generation int64
	if err := a.s.pool.QueryRow(a.ctx, `SELECT generation FROM sandboxes WHERE id = $1`, sid).Scan(&generation); err != nil {
		a.t.Fatal(err)
	}
	if n, err := a.s.q.MarkSandboxReady(a.ctx, store.MarkSandboxReadyParams{ID: sid, Generation: generation}); err != nil || n != 1 {
		a.t.Fatalf("MarkSandboxReady = %d, %v", n, err)
	}
	if err := a.s.q.SetSandboxAddress(a.ctx, store.SetSandboxAddressParams{ID: sid, Generation: generation, Address: address}); err != nil {
		a.t.Fatal(err)
	}
}

// A restarted Sandbox comes back with ready false and stays false until the
// caller PATCHes it again after its own health check (api.md §3).
func TestEndpointReadyStaysFalseAfterRestart(t *testing.T) {
	a := newVolumeAPI(t)
	a.serviceDNSNode()
	svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "cache", "ports": []int{6379},
	}), http.StatusCreated)
	sb := a.containerSandbox()
	a.markReady(sb.ID, "10.1.0.7")
	a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": sb.ID}).want(t, http.StatusCreated)
	a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+sb.ID, map[string]any{"ready": true}).want(t, http.StatusOK)

	a.do(http.MethodPost, "/sandboxes/"+sb.ID+"/stop", nil).want(t, http.StatusAccepted)
	a.s.reconcile.once(a.ctx)
	a.do(http.MethodPost, "/sandboxes/"+sb.ID+"/start", nil).want(t, http.StatusAccepted)
	a.markReadyCurrent(sb.ID, "10.1.0.9")
	a.s.reconcile.once(a.ctx)

	got := want[serviceDTO](t, a.do(http.MethodGet, "/services/"+svc.ID, nil), http.StatusOK)
	if len(got.Endpoints) != 1 || got.Endpoints[0].State != "ready" || got.Endpoints[0].Address != "10.1.0.9" || got.Endpoints[0].Ready {
		t.Fatalf("Endpoint after restart = %+v, want ready Sandbox, new address, Endpoint not ready", got.Endpoints)
	}
	// The caller re-marks it ready after its health check.
	again := want[serviceDTO](t, a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+sb.ID, map[string]any{"ready": true}), http.StatusOK)
	if !again.Endpoints[0].Ready {
		t.Fatalf("Endpoint after a fresh PATCH = %+v, want ready", again.Endpoints)
	}
}

// api.md §3: a Sandbox in stopping, failed, deleting or deleted clears its
// Endpoint's ready; a ready Sandbox's Endpoint is left alone. A Node lost
// arrives as stopped, so the stopped case covers it, and stopping is what
// makes a stop-then-restart impossible to miss between two sweeps.
func TestEndpointReadyClearedForTerminalStates(t *testing.T) {
	a := newVolumeAPI(t)
	a.serviceDNSNode()
	svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "terminal", "ports": []int{6379},
	}), http.StatusCreated)
	addReady := func(address string) sandboxDTO {
		sb := a.containerSandbox()
		a.markReady(sb.ID, address)
		a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": sb.ID}).want(t, http.StatusCreated)
		a.do(http.MethodPatch, "/services/"+svc.ID+"/endpoints/"+sb.ID, map[string]any{"ready": true}).want(t, http.StatusOK)
		return sb
	}
	var terminal []string
	for i, state := range []string{"stopping", "failed", "deleting", "deleted"} {
		sb := addReady(fmt.Sprintf("10.1.1.%d", i+1))
		if _, err := a.s.pool.Exec(a.ctx, `UPDATE sandboxes SET state = $2 WHERE id = $1`, uuid.MustParse(sb.ID), state); err != nil {
			t.Fatal(err)
		}
		terminal = append(terminal, sb.ID)
	}
	kept := addReady("10.1.1.9")

	a.s.reconcile.once(a.ctx)
	got := want[serviceDTO](t, a.do(http.MethodGet, "/services/"+svc.ID, nil), http.StatusOK)
	for _, ep := range got.Endpoints {
		wantReady := ep.SandboxID == kept.ID
		if ep.Ready != wantReady {
			t.Errorf("Endpoint %s in state %s has ready = %v, want %v", ep.SandboxID, ep.State, ep.Ready, wantReady)
		}
	}
	if len(got.Endpoints) != len(terminal)+1 {
		t.Fatalf("Endpoints = %+v", got.Endpoints)
	}
}

func TestServiceBindings(t *testing.T) {
	a := newVolumeAPI(t)
	a.serviceDNSNode()
	consumer := a.containerSandbox()
	svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "db", "ports": []int{5432},
	}), http.StatusCreated)

	created := want[sandboxBindingDTO](t, a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{
		"service": svc.ID,
	}), http.StatusCreated)
	if created.SandboxID != consumer.ID || created.ServiceID != svc.ID || created.ServiceName != "db" || !slices.Equal(created.Ports, []int32{5432}) {
		t.Fatalf("Binding = %+v", created)
	}
	// The natural key makes a repeat idempotent.
	a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID}).want(t, http.StatusOK)
	list := want[sandboxBindingList](t, a.do(http.MethodGet, "/sandboxes/"+consumer.ID+"/bindings", nil), http.StatusOK)
	if len(list.Items) != 1 || list.Items[0].ServiceID != svc.ID {
		t.Fatalf("Bindings = %+v", list.Items)
	}

	// allowed_consumers restricts who may Bind; an empty list allows anyone.
	restricted := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "restricted", "ports": []int{80}, "allowed_consumers": []string{consumer.ID},
	}), http.StatusCreated)
	if !slices.Equal(restricted.AllowedConsumers, []string{consumer.ID}) {
		t.Fatalf("allowed_consumers = %v", restricted.AllowedConsumers)
	}
	other := a.containerSandbox()
	denied := a.do(http.MethodPost, "/sandboxes/"+other.ID+"/bindings", map[string]any{"service": restricted.ID})
	denied.want(t, http.StatusForbidden)
	if code := problemCode(denied.body); code != "permission_denied" {
		t.Fatalf("restricted consumer code = %q", code)
	}
	a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": restricted.ID}).want(t, http.StatusCreated)

	// A local consumer is unsupported (api.md §2).
	local := want[sandboxDTO](t, a.do(http.MethodPost, "/sandboxes", map[string]any{
		"runtime": "local", "cpu": 1, "memory": 1 << 20,
	}), http.StatusCreated)
	a.do(http.MethodPost, "/sandboxes/"+local.ID+"/bindings", map[string]any{"service": svc.ID}).want(t, http.StatusUnprocessableEntity)

	// Another owner's consumer and Service both look missing.
	_, otherToken := a.newUser()
	a.doAs(otherToken, http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID}).want(t, http.StatusNotFound)
	foreign := want[serviceDTO](t, a.doAs(otherToken, http.MethodPost, "/services", map[string]any{
		"name": "foreign", "ports": []int{443},
	}), http.StatusCreated)
	a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": foreign.ID}).want(t, http.StatusNotFound)
	a.do(http.MethodDelete, "/sandboxes/"+consumer.ID+"/bindings/"+foreign.ID, nil).want(t, http.StatusNotFound)

	// Unbind explicitly; the second delete is 404.
	a.do(http.MethodDelete, "/sandboxes/"+consumer.ID+"/bindings/"+restricted.ID, nil).want(t, http.StatusAccepted)
	a.do(http.MethodDelete, "/sandboxes/"+consumer.ID+"/bindings/"+restricted.ID, nil).want(t, http.StatusNotFound)
	a.do(http.MethodDelete, "/sandboxes/"+consumer.ID+"/bindings/"+svc.ID, nil).want(t, http.StatusAccepted)
	if list := want[sandboxBindingList](t, a.do(http.MethodGet, "/sandboxes/"+consumer.ID+"/bindings", nil), http.StatusOK); len(list.Items) != 0 {
		t.Fatalf("Bindings after unbind = %+v", list.Items)
	}

	// Deleting the Service or the consumer cascades the Binding rows.
	a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID}).want(t, http.StatusCreated)
	svc2 := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "metrics", "ports": []int{9090},
	}), http.StatusCreated)
	a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc2.ID}).want(t, http.StatusCreated)
	a.do(http.MethodDelete, "/services/"+svc.ID, nil).want(t, http.StatusAccepted)
	var rows int
	if err := a.s.pool.QueryRow(a.ctx, `SELECT count(*) FROM sandbox_bindings WHERE service_id = $1`, uuid.MustParse(svc.ID)).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("Bindings for a deleted Service = %d, want 0", rows)
	}
	a.do(http.MethodDelete, "/sandboxes/"+consumer.ID, nil).want(t, http.StatusAccepted)
	if err := a.s.pool.QueryRow(a.ctx, `SELECT count(*) FROM sandbox_bindings WHERE sandbox_id = $1`, uuid.MustParse(consumer.ID)).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("Bindings for a deleted Sandbox = %d, want 0", rows)
	}

	var bindingActions []string
	for _, action := range a.auditActions(consumer.ID) {
		if strings.HasPrefix(action, "sandbox.binding.") {
			bindingActions = append(bindingActions, action)
		}
	}
	wantActions := []string{
		"sandbox.binding.create", "sandbox.binding.create",
		"sandbox.binding.delete", "sandbox.binding.delete",
		"sandbox.binding.create", "sandbox.binding.create",
	}
	if !slices.Equal(bindingActions, wantActions) {
		t.Fatalf("Binding audit actions = %v, want %v", bindingActions, wantActions)
	}
}

// waitForBindingWriters waits until n Binding requests are blocked on a row
// lock, whether at the Service, the consumer or the insert.
func waitForBindingWriters(t *testing.T, a *volumeAPI, n int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var waiting int
		if err := a.s.pool.QueryRow(a.ctx,
			`SELECT count(*) FROM pg_stat_activity
			 WHERE wait_event_type = 'Lock'
			   AND (query LIKE '%FROM services%FOR UPDATE%'
			        OR query LIKE '%FROM sandboxes%FOR UPDATE%'
			        OR query LIKE '%INSERT INTO sandbox_bindings%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d Binding requests blocked, want %d", waiting, n)
		}
	}
}

// api.md §3: a repeat Binding create is idempotent even when the requests run
// concurrently: the consumer row lock serializes them, so one inserts and the
// rest see the natural key and answer 200 instead of a 500.
func TestServiceBindingConcurrentCreate(t *testing.T) {
	a := newVolumeAPI(t)
	a.serviceDNSNode()
	consumer := a.containerSandbox()
	svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "concurrent", "ports": []int{5432},
	}), http.StatusCreated)

	// Hold the consumer row until both requests have passed every check and
	// are waiting for the lock, so the duplicate insert race is deterministic.
	tx, err := a.s.pool.Begin(a.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(a.ctx) //nolint:errcheck // committed below
	if _, err := tx.Exec(a.ctx,
		`SELECT 1 FROM sandboxes WHERE id = $1 FOR UPDATE`, uuid.MustParse(consumer.ID)); err != nil {
		t.Fatal(err)
	}
	const clients = 2
	results := make(chan resp, clients)
	for i := 0; i < clients; i++ {
		go func() {
			results <- a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID})
		}()
	}
	waitForBindingWriters(t, a, clients)
	if err := tx.Commit(a.ctx); err != nil {
		t.Fatal(err)
	}
	created := 0
	for i := 0; i < clients; i++ {
		r := <-results
		switch r.code {
		case http.StatusCreated:
			created++
		case http.StatusOK:
		default:
			t.Fatalf("concurrent Binding create = %d: %s", r.code, r.body)
		}
	}
	if created != 1 {
		t.Fatalf("created %d times, want exactly once", created)
	}
	var rows int
	if err := a.s.pool.QueryRow(a.ctx,
		`SELECT count(*) FROM sandbox_bindings WHERE sandbox_id = $1 AND service_id = $2`,
		uuid.MustParse(consumer.ID), uuid.MustParse(svc.ID)).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("Binding rows = %d, want 1", rows)
	}
}

// defaults.md: the 16-Binding limit holds under concurrent creates because the
// count and insert share the consumer row lock.
func TestServiceBindingLimitUnderConcurrency(t *testing.T) {
	a := newVolumeAPI(t)
	a.serviceDNSNode()
	consumer := a.containerSandbox()
	for i := 0; i < maxSandboxBindings-1; i++ {
		svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
			"name": "fill-" + strconv.Itoa(i), "ports": []int{1000 + i},
		}), http.StatusCreated)
		a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID}).want(t, http.StatusCreated)
	}
	// One slot is left and two Services race for it.
	var services []string
	for i := 0; i < 2; i++ {
		svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
			"name": "race-" + strconv.Itoa(i), "ports": []int{2000 + i},
		}), http.StatusCreated)
		services = append(services, svc.ID)
	}
	tx, err := a.s.pool.Begin(a.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(a.ctx) //nolint:errcheck // committed below
	if _, err := tx.Exec(a.ctx,
		`SELECT 1 FROM sandboxes WHERE id = $1 FOR UPDATE`, uuid.MustParse(consumer.ID)); err != nil {
		t.Fatal(err)
	}
	results := make(chan resp, len(services))
	for _, id := range services {
		go func(id string) {
			results <- a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": id})
		}(id)
	}
	waitForBindingWriters(t, a, len(services))
	if err := tx.Commit(a.ctx); err != nil {
		t.Fatal(err)
	}
	created, rejected := 0, 0
	for range services {
		r := <-results
		switch r.code {
		case http.StatusCreated:
			created++
		case http.StatusBadRequest:
			rejected++
		default:
			t.Fatalf("concurrent Binding under the limit = %d: %s", r.code, r.body)
		}
	}
	if created != 1 || rejected != 1 {
		t.Fatalf("created %d and rejected %d, want 1 and 1", created, rejected)
	}
	var rows int
	if err := a.s.pool.QueryRow(a.ctx,
		`SELECT count(*) FROM sandbox_bindings WHERE sandbox_id = $1`, uuid.MustParse(consumer.ID)).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != maxSandboxBindings {
		t.Fatalf("Binding rows = %d, want %d", rows, maxSandboxBindings)
	}
}

// api.md §3: a Binding create and a Service delete race. Holding the consumer
// lock makes the create wait after it locked the Service, so the delete waits
// behind it; the create commits and the delete then removes the Binding with
// the Service, leaving no orphan row.
func TestServiceBindingDeleteRaceLeavesNoOrphan(t *testing.T) {
	a := newVolumeAPI(t)
	a.serviceDNSNode()
	consumer := a.containerSandbox()
	svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "raced", "ports": []int{5432},
	}), http.StatusCreated)

	tx, err := a.s.pool.Begin(a.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(a.ctx) //nolint:errcheck // committed below
	if _, err := tx.Exec(a.ctx,
		`SELECT 1 FROM sandboxes WHERE id = $1 FOR UPDATE`, uuid.MustParse(consumer.ID)); err != nil {
		t.Fatal(err)
	}
	binding := make(chan resp, 1)
	go func() {
		binding <- a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID})
	}()
	// The create has locked the Service and waits on the consumer row.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var waiting int
		if err := a.s.pool.QueryRow(a.ctx,
			`SELECT count(*) FROM pg_stat_activity
			 WHERE wait_event_type = 'Lock' AND query LIKE '%FROM sandboxes%FOR UPDATE%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Binding create never waited on the consumer lock")
		}
	}
	deleted := make(chan resp, 1)
	go func() {
		deleted <- a.do(http.MethodDelete, "/services/"+svc.ID, nil)
	}()
	if err := tx.Commit(a.ctx); err != nil {
		t.Fatal(err)
	}
	if r := <-binding; r.code != http.StatusCreated {
		t.Fatalf("Binding create = %d: %s", r.code, r.body)
	}
	if r := <-deleted; r.code != http.StatusAccepted {
		t.Fatalf("Service delete = %d: %s", r.code, r.body)
	}
	var rows int
	if err := a.s.pool.QueryRow(a.ctx,
		`SELECT count(*) FROM sandbox_bindings WHERE service_id = $1`, uuid.MustParse(svc.ID)).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("orphan Binding rows for the deleted Service = %d, want 0", rows)
	}
}

// api.md §3: without a Node that enforces service_dns, a Binding or Endpoint
// is 422 unsupported, like a Link without sandbox_links.
func TestServiceDNSUnsupportedWithoutACapableNode(t *testing.T) {
	a := newVolumeAPI(t)
	svc := want[serviceDTO](t, a.do(http.MethodPost, "/services", map[string]any{
		"name": "dns-less", "ports": []int{5432},
	}), http.StatusCreated)
	consumer := a.containerSandbox()
	denied := a.do(http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID})
	denied.want(t, http.StatusUnprocessableEntity)
	if code := problemCode(denied.body); code != "unsupported" {
		t.Fatalf("Binding without service_dns code = %q", code)
	}
	endpoint := a.containerSandbox()
	denied = a.do(http.MethodPost, "/services/"+svc.ID+"/endpoints", map[string]any{"sandbox_id": endpoint.ID})
	denied.want(t, http.StatusUnprocessableEntity)
	if code := problemCode(denied.body); code != "unsupported" {
		t.Fatalf("Endpoint without service_dns code = %q", code)
	}
}

// doWithKey is do with an Idempotency-Key header.
func (a *volumeAPI) doWithKey(key, path string, body any) resp {
	a.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		a.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1"+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	return resp{rec.Code, rec.Body.Bytes()}
}

func TestServiceLimitsAndValidation(t *testing.T) {
	a := newVolumeAPI(t)
	a.serviceDNSNode()

	// allowed_consumers must name same-owner, non-local Sandboxes.
	unknown := uuid.NewString()
	a.do(http.MethodPost, "/services", map[string]any{
		"name": "unknown-consumer", "ports": []int{1}, "allowed_consumers": []string{unknown},
	}).want(t, http.StatusBadRequest)
	otherID, otherToken := a.newUser()
	foreign := want[sandboxDTO](t, a.doAs(otherToken, http.MethodPost, "/sandboxes", map[string]any{
		"cpu": 1, "memory": 1 << 20, "snapshot": a.readySnapshotVersion(otherID),
	}), http.StatusCreated)
	a.do(http.MethodPost, "/services", map[string]any{
		"name": "foreign-consumer", "ports": []int{1}, "allowed_consumers": []string{foreign.ID},
	}).want(t, http.StatusBadRequest)
	local := want[sandboxDTO](t, a.do(http.MethodPost, "/sandboxes", map[string]any{
		"runtime": "local", "cpu": 1, "memory": 1 << 20,
	}), http.StatusCreated)
	a.do(http.MethodPost, "/services", map[string]any{
		"name": "local-consumer", "ports": []int{1}, "allowed_consumers": []string{local.ID},
	}).want(t, http.StatusUnprocessableEntity)

	// At most 32 Services per owner (defaults.md): the 33rd is 429.
	for i := 0; i < maxServicesPerOwner; i++ {
		a.do(http.MethodPost, "/services", map[string]any{
			"name": "svc-" + strconv.Itoa(i), "ports": []int{1000 + i},
		}).want(t, http.StatusCreated)
	}
	over := a.do(http.MethodPost, "/services", map[string]any{"name": "svc-over", "ports": []int{9999}})
	over.want(t, http.StatusTooManyRequests)
	if code := problemCode(over.body); code != "quota_exceeded" {
		t.Fatalf("Service quota code = %q", code)
	}
	// A deleted Service frees a slot.
	list := want[serviceList](t, a.do(http.MethodGet, "/services", nil), http.StatusOK)
	a.do(http.MethodDelete, "/services/"+list.Items[0].ID, nil).want(t, http.StatusAccepted)
	a.do(http.MethodPost, "/services", map[string]any{"name": "svc-again", "ports": []int{9998}}).want(t, http.StatusCreated)

	// At most 16 Bindings per Sandbox (defaults.md): the 17th is 400. A fresh
	// owner keeps this below the Service quota.
	bindingID, bindingToken := a.newUser()
	consumer := want[sandboxDTO](t, a.doAs(bindingToken, http.MethodPost, "/sandboxes", map[string]any{
		"cpu": 1, "memory": 1 << 20, "snapshot": a.readySnapshotVersion(bindingID),
	}), http.StatusCreated)
	for i := 0; i < maxSandboxBindings; i++ {
		svc := want[serviceDTO](t, a.doAs(bindingToken, http.MethodPost, "/services", map[string]any{
			"name": "bind-" + strconv.Itoa(i), "ports": []int{2000 + i},
		}), http.StatusCreated)
		a.doAs(bindingToken, http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": svc.ID}).want(t, http.StatusCreated)
	}
	seventeenth := want[serviceDTO](t, a.doAs(bindingToken, http.MethodPost, "/services", map[string]any{
		"name": "bind-16", "ports": []int{2016},
	}), http.StatusCreated)
	tooMany := a.doAs(bindingToken, http.MethodPost, "/sandboxes/"+consumer.ID+"/bindings", map[string]any{"service": seventeenth.ID})
	tooMany.want(t, http.StatusBadRequest)
	if code := problemCode(tooMany.body); code != "invalid_request" {
		t.Fatalf("Binding limit code = %q", code)
	}
}

func TestServiceIdempotencyKey(t *testing.T) {
	a := newVolumeAPI(t)
	first := want[serviceDTO](t, a.doWithKey("k1", "/services", map[string]any{
		"name": "idem", "ports": []int{5432},
	}), http.StatusCreated)
	// A repeat returns the existing Service and does not compare the body.
	replay := want[serviceDTO](t, a.doWithKey("k1", "/services", map[string]any{
		"name": "different", "ports": []int{1},
	}), http.StatusOK)
	if replay.ID != first.ID || replay.Name != "idem" {
		t.Fatalf("replay = %+v, want %s", replay, first.ID)
	}
	// A different key with the same name is a conflict.
	a.doWithKey("k2", "/services", map[string]any{"name": "idem", "ports": []int{1}}).want(t, http.StatusConflict)
	if list := want[serviceList](t, a.do(http.MethodGet, "/services", nil), http.StatusOK); len(list.Items) != 1 {
		t.Fatalf("Services = %+v, want one", list.Items)
	}
}
