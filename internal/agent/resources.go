package agent

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/resourcefs"
)

// volumeFetchBackoff is the Volume mount retry schedule (defaults.md:
// 1, 2, 4, 8, 16 seconds). A var so tests can shorten it.
var volumeFetchBackoff = []time.Duration{
	time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second,
}

// blockCachePath is the daemon's block cache, which eviction shares.
func blockCachePath(dataRoot string) string { return filepath.Join(dataRoot, "cache", "blocks") }

// generationRefs counts which Sandboxes (and builds) hold each Generation. A
// Generation is unmounted when its last holder stops. Per-generation locks
// order a mount against an unmount of the same Generation without serializing
// the Node.
type generationRefs struct {
	mu      sync.Mutex
	holders map[string][]string // holder id → generations
	locks   map[string]*sync.Mutex
}

func (refs *generationRefs) hold(id string, generations []string) {
	refs.mu.Lock()
	defer refs.mu.Unlock()
	if refs.holders == nil {
		refs.holders = map[string][]string{}
	}
	refs.holders[id] = generations
}

// release drops a holder and returns the generations it held.
func (refs *generationRefs) release(id string) []string {
	refs.mu.Lock()
	defer refs.mu.Unlock()
	generations := refs.holders[id]
	delete(refs.holders, id)
	return generations
}

func (refs *generationRefs) used(generation string) bool {
	refs.mu.Lock()
	defer refs.mu.Unlock()
	for _, generations := range refs.holders {
		for _, held := range generations {
			if held == generation {
				return true
			}
		}
	}
	return false
}

func (refs *generationRefs) lock(generation string) func() {
	refs.mu.Lock()
	if refs.locks == nil {
		refs.locks = map[string]*sync.Mutex{}
	}
	l, ok := refs.locks[generation]
	if !ok {
		l = &sync.Mutex{}
		refs.locks[generation] = l
	}
	refs.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// retryVolumeFetch runs fetch until it succeeds, sleeping the schedule after
// each failure. len(backoff) retries means len(backoff)+1 attempts.
func retryVolumeFetch(ctx context.Context, backoff []time.Duration, fetch func() error) error {
	var err error
	for attempt := 0; ; attempt++ {
		if err = fetch(); err == nil {
			return nil
		}
		if attempt >= len(backoff) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff[attempt]):
		}
	}
}

// validVolumeName keeps the Volume name one path segment. The Control Plane
// validates this too; the Agent does not trust it blindly.
func validVolumeName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}

// servePresign answers orrery-resourcefs: its batches become Presign RPCs
// (node-protocol.md), so the daemon never holds object-store credentials.
func (r *Runtime) servePresign(ctx context.Context, socket string) {
	l, err := resourcefs.ListenPresign(socket)
	if err != nil {
		slog.Error("listen for resourcefs presign requests", "socket", socket, "error", err)
		return
	}
	resourcefs.ServePresign(ctx, l, runtimePresigner{r}, slog.Default())
}

// runtimePresigner signs the daemon's GETs: objects and a Volume's head
// Generation.
type runtimePresigner struct{ r *Runtime }

func (p runtimePresigner) Presign(ctx context.Context, objects, manifests []string) ([]string, error) {
	return p.r.presignGET(ctx, objects, manifests)
}

type presignFunc func(ctx context.Context, objects, manifests []string) ([]string, error)

func (f presignFunc) Presign(ctx context.Context, objects, manifests []string) ([]string, error) {
	return f(ctx, objects, manifests)
}

func (p runtimePresigner) PresignGenerations(ctx context.Context, ids []string) ([]string, error) {
	resp, err := p.r.presign(ctx, &nodev1.PresignRequest{Generations: ids, Method: "GET"})
	if err != nil {
		return nil, err
	}
	return resp.GetUrls(), nil
}

// removeLegacyResourceCache deletes the eager path's object cache and version
// trees (before lazy Resources). Tree directories are 0555, so they are made
// writable first.
func removeLegacyResourceCache(dataRoot string) {
	for _, dir := range []string{"objects", "versions"} {
		path := filepath.Join(dataRoot, "cache", dir)
		_ = filepath.WalkDir(path, func(p string, entry fs.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				_ = os.Chmod(p, 0o755)
			}
			return nil
		})
		if err := os.RemoveAll(path); err != nil {
			slog.Warn("remove the legacy Resource cache", "path", path, "error", err)
		}
	}
}
