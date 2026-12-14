package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/nodeproto"
)

// createRecorder is a driver whose only used operation is Create.
type createRecorder struct {
	runtimeDriver
	created chan *createSandboxSpec
}

func (d *createRecorder) createSandbox(_ context.Context, cmd *createSandboxSpec) (string, error) {
	d.created <- cmd
	return "", nil
}

type createFailureDriver struct {
	runtimeDriver
	err error
}

func (d *createFailureDriver) createSandbox(context.Context, *createSandboxSpec) (string, error) {
	return "runtime_create_failed", d.err
}

func TestCreateSandboxQuotaDiagnostic(t *testing.T) {
	testCreateDiagnostic(t, syscall.EDQUOT, "disk_quota_exceeded")
}

func TestCreateSandboxFilesystemFullDiagnostic(t *testing.T) {
	testCreateDiagnostic(t, syscall.ENOSPC, "filesystem_full")
}

func TestCreateSandboxUnknownErrorDoesNotGuessFromText(t *testing.T) {
	testCreateDiagnostic(t, errors.New("disk quota exceeded: no space left on device"), "")
}

func testCreateDiagnostic(t *testing.T, failure error, reason string) {
	t.Helper()
	rt := newRuntime(ProviderContainerd, t.TempDir(), uuid.NewString())
	rt.driver = &createFailureDriver{err: fmt.Errorf("/host/private diagnostic-secret: %w", failure)}
	observed := make(chan *nodev1.SandboxObserved, 1)
	runner := newCommandRunner(t.Context(), rt, func(msg *nodev1.AgentMessage) {
		if obs := msg.GetSandboxObserved(); obs != nil {
			observed <- obs
		}
	})
	runner.selfChecked()
	runner.handle(&nodev1.ControlMessage{Message: &nodev1.ControlMessage_CreateSandbox{
		CreateSandbox: &nodev1.CreateSandbox{CommandId: "quota", SandboxId: uuid.NewString(), Generation: 1},
	}})
	select {
	case obs := <-observed:
		raw, err := json.Marshal(obs)
		if err != nil {
			t.Fatal(err)
		}
		if obs.Cause != "runtime_create_failed" || obs.Stage != "sandbox_create" || obs.Reason != reason {
			t.Fatalf("observed = %s, want sandbox_create / %s", raw, reason)
		}
		if strings.Contains(string(raw), "/host/private") || strings.Contains(string(raw), "diagnostic-secret") {
			t.Fatalf("unsafe observation: %s", raw)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no failure observation")
	}
}

// #178: commands are served before the self-check ends, but a CreateSandbox
// that arrives early runs only once the Capabilities are known.
func TestCreateSandboxWaitsForSelfCheck(t *testing.T) {
	driver := &createRecorder{created: make(chan *createSandboxSpec, 1)}
	rt := newRuntime(ProviderContainerd, t.TempDir(), uuid.NewString())
	rt.driver = driver
	runner := newCommandRunner(t.Context(), rt, func(*nodev1.AgentMessage) {})

	id := uuid.NewString()
	runner.handle(&nodev1.ControlMessage{Message: &nodev1.ControlMessage_CreateSandbox{
		CreateSandbox: &nodev1.CreateSandbox{CommandId: "c1", SandboxId: id, Generation: 1},
	}})
	select {
	case <-driver.created:
		t.Fatal("Create ran before the self-check finished")
	case <-time.After(100 * time.Millisecond):
	}
	runner.selfChecked()
	select {
	case got := <-driver.created:
		if got.sandboxID != id {
			t.Fatalf("created %s, want %s", got.sandboxID, id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Create did not run after the self-check")
	}
}

// #195: CreateSandbox.link_target reaches the driver, which records it with
// the veth (node-protocol.md).
func TestCreateSandboxPassesLinkTarget(t *testing.T) {
	driver := &createRecorder{created: make(chan *createSandboxSpec, 1)}
	rt := newRuntime(ProviderContainerd, t.TempDir(), uuid.NewString())
	rt.driver = driver
	runner := newCommandRunner(t.Context(), rt, func(*nodev1.AgentMessage) {})
	runner.selfChecked()
	runner.handle(&nodev1.ControlMessage{Message: &nodev1.ControlMessage_CreateSandbox{
		CreateSandbox: &nodev1.CreateSandbox{CommandId: "c1", SandboxId: uuid.NewString(), Generation: 1, LinkTarget: true},
	}})
	select {
	case got := <-driver.created:
		if !got.linkTarget {
			t.Fatal("link_target was not passed to the driver")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Create did not run")
	}
}

// linksRecorder is a driver whose setLinks reports each set and fails while
// fail says so.
type linksRecorder struct {
	runtimeDriver
	fail  func(port uint32) bool
	calls chan uint32
}

func (d *linksRecorder) setLinks(_ context.Context, links []*nodev1.SandboxLink) error {
	port := links[0].Ports[0]
	d.calls <- port
	if d.fail(port) {
		return errors.New("render failed")
	}
	return nil
}

func linksMessage(port uint32) *nodev1.ControlMessage {
	return &nodev1.ControlMessage{Message: &nodev1.ControlMessage_SandboxLinks{
		SandboxLinks: &nodev1.SandboxLinks{Links: []*nodev1.SandboxLink{{Ports: []uint32{port}}}},
	}}
}

// #252: the Control Plane sends a SandboxLinks set once, so a failed apply is
// retried until it lands, and a newer set supersedes the retry.
func TestSandboxLinksRetryUntilApplied(t *testing.T) {
	oldMin, oldMax := networkRetryMin, networkRetryMax
	networkRetryMin, networkRetryMax = time.Millisecond, 4*time.Millisecond
	t.Cleanup(func() { networkRetryMin, networkRetryMax = oldMin, oldMax })

	var failures atomic.Int32
	driver := &linksRecorder{calls: make(chan uint32, 100), fail: func(port uint32) bool {
		// Set 1 fails twice; set 2 always fails until set 3 replaces it.
		return port == 2 || port == 1 && failures.Add(1) <= 2
	}}
	rt := newRuntime(ProviderContainerd, t.TempDir(), uuid.NewString())
	rt.driver = driver
	runner := newCommandRunner(t.Context(), rt, func(*nodev1.AgentMessage) {})

	next := func() uint32 {
		select {
		case port := <-driver.calls:
			return port
		case <-time.After(5 * time.Second):
			t.Fatal("no apply")
			return 0
		}
	}
	runner.handle(linksMessage(1))
	for range 3 {
		if got := next(); got != 1 {
			t.Fatalf("applied set %d, want 1", got)
		}
	}
	runner.handle(linksMessage(2))
	if got := next(); got != 2 {
		t.Fatalf("applied set %d, want 2", got)
	}
	runner.handle(linksMessage(3))
	for {
		if next() == 3 {
			break
		}
	}
	select {
	case got := <-driver.calls:
		t.Fatalf("applied set %d after set 3 landed", got)
	case <-time.After(50 * time.Millisecond):
	}
}

// node-protocol.md: `running` carries the address the Agent gave this Create, read
// from the Sandbox's network.json; other phases, and a Sandbox without one
// (Local), carry none.
func TestObserveSandboxAddress(t *testing.T) {
	rt := newRuntime(ProviderContainerd, t.TempDir(), uuid.NewString())
	var got []*nodev1.SandboxObserved
	runner := newCommandRunner(t.Context(), rt, func(msg *nodev1.AgentMessage) {
		got = append(got, msg.GetSandboxObserved())
	})
	id, local := uuid.New(), uuid.New()
	dir := sandboxPath(rt.dataRoot, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "network.json"), []byte(`{"host_veth":"veth1","address":"10.88.0.7"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	runner.observeSandbox(id.String(), 1, nodeproto.SandboxPhaseRunning, "")
	runner.observeSandbox(id.String(), 1, nodeproto.SandboxPhaseGone, "")
	runner.observeSandbox(local.String(), 1, nodeproto.SandboxPhaseRunning, "")
	want := []string{"10.88.0.7", "", ""}
	if len(got) != len(want) {
		t.Fatalf("got %d observations, want %d", len(got), len(want))
	}
	for i, obs := range got {
		if obs.GetAddress() != want[i] {
			t.Errorf("observation %d address = %q, want %q", i, obs.GetAddress(), want[i])
		}
	}
}

// accessTargetRecorder is a driver whose markAccessTarget reports each
// Sandbox the Control Plane marks as an Access Edge endpoint.
type accessTargetRecorder struct {
	runtimeDriver
	marked chan uuid.UUID
}

func (d *accessTargetRecorder) markAccessTarget(_ context.Context, id uuid.UUID) error {
	d.marked <- id
	return nil
}

// node-protocol.md: SandboxAccessTarget reaches the driver for a running
// Sandbox that joined a Service after it started.
func TestAccessTargetReachesTheDriver(t *testing.T) {
	driver := &accessTargetRecorder{marked: make(chan uuid.UUID, 1)}
	rt := newRuntime(ProviderContainerd, t.TempDir(), uuid.NewString())
	rt.driver = driver
	runner := newCommandRunner(t.Context(), rt, func(*nodev1.AgentMessage) {})
	id := uuid.NewString()
	runner.handle(&nodev1.ControlMessage{Message: &nodev1.ControlMessage_SandboxAccessTarget{
		SandboxAccessTarget: &nodev1.SandboxAccessTarget{SandboxId: id},
	}})
	select {
	case got := <-driver.marked:
		if got.String() != id {
			t.Fatalf("marked %s, want %s", got, id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SandboxAccessTarget did not reach the driver")
	}
}
