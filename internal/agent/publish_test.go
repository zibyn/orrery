package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zibyn/orrery/internal/castransfer"
	"github.com/zibyn/orrery/internal/manifest"
)

// uploadTestObjects is n small files under a root, as the objects a
// publish or commit uploads.
func uploadTestObjects(t *testing.T, n int) (*os.Root, []string, map[string]manifest.Source) {
	t.Helper()
	dir := t.TempDir()
	var digests []string
	files := map[string]manifest.Source{}
	for i := range n {
		content := fmt.Sprintf("object %d", i)
		writeTestFile(t, filepath.Join(dir, fmt.Sprint(i)), content, 0o644)
		digests = append(digests, digestOf(content))
		files[digestOf(content)] = manifest.Source{Path: fmt.Sprint(i), Size: int64(len(content))}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return root, digests, files
}

// An upload whose context ends before its PUTs start fails, as nothing
// reached the store.
func TestUploadObjectsFailsWhenCanceled(t *testing.T) {
	node := newFakeGenerationNode(t)
	rt := newRuntime(ProviderContainerd, t.TempDir(), "node")
	rt.client = node
	root, missing, files := uploadTestObjects(t, 3)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := rt.uploadPublishObjects(ctx, root, missing, files, uploadHigh); err == nil {
		t.Fatal("a canceled upload succeeded")
	}
}

// The Control Plane asking for an object the tree lacks fails the upload
// before any PUT starts, though it comes after more than fit in flight.
func TestUploadObjectsRefusesAnUnknownObject(t *testing.T) {
	node := newFakeGenerationNode(t)
	rt := newRuntime(ProviderContainerd, t.TempDir(), "node")
	rt.client = node
	root, missing, files := uploadTestObjects(t, castransfer.MaxUploads+5)
	err := rt.uploadPublishObjects(context.Background(), root, append(missing, digestOf("elsewhere")), files, uploadHigh)
	if err == nil || !strings.Contains(err.Error(), "does not contain") {
		t.Fatalf("upload = %v, want the unknown object refused", err)
	}
	node.mu.Lock()
	defer node.mu.Unlock()
	if len(node.objects) != 0 {
		t.Fatalf("%d objects uploaded before the refusal", len(node.objects))
	}
}

func TestUploadGateReservesSlotsForHighPriority(t *testing.T) {
	gate := newUploadGate(4)
	acquire := func(p uploadPriority) func() {
		t.Helper()
		release, err := gate.acquire(context.Background(), p)
		if err != nil {
			t.Fatalf("acquire(%v): %v", p, err)
		}
		return release
	}
	refused := func(p uploadPriority) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if _, err := gate.acquire(ctx, p); err == nil {
			t.Fatalf("acquire(%v) succeeded with no token free", p)
		}
	}

	low1, low2 := acquire(uploadLow), acquire(uploadLow)
	refused(uploadLow)
	high1, high2 := acquire(uploadHigh), acquire(uploadHigh)
	refused(uploadHigh)
	high1()
	acquire(uploadHigh)() // the freed slot serves high priority
	low1()
	low2()
	high2()
}

// Two uploads of the same objects share one Node-wide bound, though each call
// alone could keep castransfer.MaxUploads PUTs in flight.
func TestUploadObjectsShareTheNodeGate(t *testing.T) {
	node := newFakeGenerationNode(t)
	node.putDelay = 10 * time.Millisecond
	rt := newRuntime(ProviderContainerd, t.TempDir(), "node")
	rt.client = node
	root, missing, files := uploadTestObjects(t, 2*castransfer.MaxUploads)
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			errs <- rt.uploadPublishObjects(context.Background(), root, missing, files, uploadHigh)
		}()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	node.mu.Lock()
	defer node.mu.Unlock()
	if node.maxInflight > castransfer.MaxUploads {
		t.Fatalf("%d PUTs in flight at once, want at most %d", node.maxInflight, castransfer.MaxUploads)
	}
}
