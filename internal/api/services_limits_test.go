package api

import (
	"errors"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// defaultsTableCell returns the 默认值 cell for the named row of a spec table.
func defaultsTableCell(t *testing.T, path, name string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) >= 4 && strings.TrimSpace(cells[1]) == name {
			return strings.TrimSpace(cells[2])
		}
	}
	t.Fatalf("%s has no row %q", path, name)
	return ""
}

// The Service, Endpoint and Binding limits in code must match defaults.md.
func TestServiceLimitsMatchDefaults(t *testing.T) {
	most := regexp.MustCompile(`最多\s*(\d+)`)
	for _, tc := range []struct {
		row  string
		want int
	}{
		{"每个 owner 的 Service", maxServicesPerOwner},
		{"每个 Service 的端口", maxServicePorts},
		{"每个 Service 的 endpoint", maxServiceEndpoints},
		{"每个 Sandbox 的 Binding", maxSandboxBindings},
	} {
		t.Run(tc.row, func(t *testing.T) {
			cell := defaultsTableCell(t, "../../docs/spec/defaults.md", tc.row)
			match := most.FindStringSubmatch(cell)
			if match == nil {
				t.Fatalf("defaults.md %q default = %q, want 最多 N", tc.row, cell)
			}
			n, err := strconv.Atoi(match[1])
			if err != nil {
				t.Fatal(err)
			}
			if n != tc.want {
				t.Fatalf("defaults.md %q = %d, code constant = %d", tc.row, n, tc.want)
			}
		})
	}
}

// The Audit action names in code must match the list in api.md §3.
func TestServiceAuditActionsMatchAPI(t *testing.T) {
	raw, err := os.ReadFile("../../docs/spec/api.md")
	if err != nil {
		t.Fatal(err)
	}
	const marker = "`action` 分别为"
	backticked := regexp.MustCompile("`([^`]+)`")
	found := false
	for _, line := range strings.Split(string(raw), "\n") {
		idx := strings.Index(line, marker)
		if idx < 0 {
			continue
		}
		found = true
		list := line[idx+len(marker):]
		if end := strings.Index(list, "；"); end >= 0 {
			list = list[:end]
		}
		var want []string
		for _, match := range backticked.FindAllStringSubmatch(list, -1) {
			want = append(want, match[1])
		}
		got := slices.Clone([]string{
			auditServiceCreate, auditServiceDelete, auditServiceEndpointCreate,
			auditServiceEndpointReady, auditServiceEndpointDelete,
			auditSandboxBindingCreate, auditSandboxBindingDelete,
		})
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("serviceAuditActions = %v, api.md lists %v", got, want)
		}
	}
	if !found {
		t.Fatalf("api.md has no %q list", marker)
	}
}

// The migration's ports CHECK must match the API limit: 16 accepted, 17
// rejected by services_ports_limit.
func TestServicePortsLimitConstraint(t *testing.T) {
	a := newVolumeAPI(t)
	ports := make([]int32, maxServicePorts+1)
	for i := range ports {
		ports[i] = int32(minServicePort + i)
	}
	_, err := a.s.pool.Exec(a.ctx,
		`INSERT INTO services (id, owner_id, name, ports) VALUES ($1, $2, $3, $4)`,
		uuid.New(), a.user, "over-"+uuid.NewString()[:8], ports)
	if err == nil {
		t.Fatalf("INSERT with %d ports was accepted", len(ports))
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "services_ports_limit" {
		t.Fatalf("INSERT with %d ports error = %v, want check violation services_ports_limit", len(ports), err)
	}
	if _, err := a.s.pool.Exec(a.ctx,
		`INSERT INTO services (id, owner_id, name, ports) VALUES ($1, $2, $3, $4)`,
		uuid.New(), a.user, "at-"+uuid.NewString()[:8], ports[:maxServicePorts]); err != nil {
		t.Fatalf("INSERT with %d ports: %v", maxServicePorts, err)
	}
}
