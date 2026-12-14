package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"

	"golang.org/x/sync/errgroup"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/castransfer"
	"github.com/zibyn/orrery/internal/manifest"
)

// publishChunkEntries bounds one SubmitGeneration message (well under gRPC's
// default 4 MiB frame limit).
const publishChunkEntries = 500

// presignBatch bounds one Presign request.
const presignBatch = 500

// uploadPriority selects whether an upload may take any free Node-wide slot
// or is confined to the low-priority half (defaults.md "Node 并发对象上传").
type uploadPriority int

const (
	uploadHigh uploadPriority = iota
	uploadLow
)

// uploadGate bounds the object PUTs the whole Node keeps in flight and
// reserves half the slots for high-priority work, so a periodic Volume commit
// cannot take every slot from a stop or an explicit commit.
type uploadGate struct {
	slots chan struct{}
	low   chan struct{}
}

// newUploadGate bounds the Node to max concurrent uploads, of which
// low-priority ones may hold max/2 (at least one when max is positive).
func newUploadGate(max int) *uploadGate {
	if max < 1 {
		max = 1
	}
	low := max / 2
	if max > 0 && low < 1 {
		low = 1
	}
	return &uploadGate{slots: make(chan struct{}, max), low: make(chan struct{}, low)}
}

// acquire blocks until the upload may proceed and returns the release for it.
// A low-priority upload takes a low token before a slot, so one waiting for a
// slot holds no slot and cannot block a high-priority upload.
func (g *uploadGate) acquire(ctx context.Context, p uploadPriority) (release func(), err error) {
	low := p == uploadLow
	if low {
		select {
		case g.low <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	select {
	case g.slots <- struct{}{}:
	case <-ctx.Done():
		if low {
			<-g.low
		}
		return nil, ctx.Err()
	}
	return func() {
		<-g.slots
		if low {
			<-g.low
		}
	}, nil
}

// publishHTTP uploads CAS objects through presigned URLs. Like the CLI's
// transfer client it has no timeout: a legacy object can be 5 GiB. It keeps
// a connection per PUT in flight, not net/http's 2 per host, so concurrent
// uploads reuse their TLS sessions.
var publishHTTP = &http.Client{Transport: func() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = castransfer.MaxUploads
	return t
}()}

// uploadPublishObjects PUTs the missing CAS objects through Presign,
// castransfer.MaxUploads at a time and through the Node-wide upload gate; the
// first failure cancels the rest. The checksum header is the one the URL was
// signed with.
func (r *Runtime) uploadPublishObjects(ctx context.Context, root *os.Root, missing []string, files map[string]manifest.Source, priority uploadPriority) error {
	for _, digest := range missing {
		if _, ok := files[digest]; !ok {
			return fmt.Errorf("the Control Plane asked for an object this tree does not contain: %s", digest)
		}
	}
	for start := 0; start < len(missing); start += presignBatch {
		end := start + presignBatch
		if end > len(missing) {
			end = len(missing)
		}
		batch := missing[start:end]
		response, err := r.presign(ctx, &nodev1.PresignRequest{Sha256: batch, Method: "PUT"})
		if err != nil {
			return err
		}
		if len(response.GetUrls()) != len(batch) {
			return fmt.Errorf("Presign returned %d URLs for %d objects", len(response.GetUrls()), len(batch))
		}
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(castransfer.MaxUploads)
		for i, digest := range batch {
			g.Go(func() error {
				if err := gctx.Err(); err != nil {
					return err // a PUT failed (Wait returns its error) or ctx ended
				}
				release, err := r.uploads.acquire(gctx, priority)
				if err != nil {
					return err
				}
				defer release()
				return uploadRootObject(gctx, root, files[digest], response.GetUrls()[i], digest)
			})
		}
		if err := g.Wait(); err != nil {
			return err
		}
	}
	return nil
}

func uploadRootObject(ctx context.Context, root *os.Root, local manifest.Source, url, digest string) error {
	f, err := root.Open(local.Path)
	if err != nil {
		return err
	}
	defer f.Close() //nolint:errcheck // read-only
	return castransfer.Put(ctx, publishHTTP, url, io.NewSectionReader(f, local.Offset, local.Size), local.Size, digest)
}
