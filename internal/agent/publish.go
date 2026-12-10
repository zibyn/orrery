package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/castransfer"
	"github.com/zibyn/orrery/internal/manifest"
)

// publishChunkEntries bounds one SubmitManifest message (well under gRPC's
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

// publishSandbox publishes a path of a running Sandbox's own filesystem
// (node-protocol.md "Sandbox publish"). The path is resolved like the file API (api.md §5).
// The command is redelivered after a reconnect, so every step is repeatable.
func (r *Runtime) publishSandbox(ctx context.Context, sandboxID uuid.UUID, cmd *nodev1.PublishSandbox) error {
	sfs, err := r.driver.filesystem(ctx, sandboxID)
	if err != nil {
		return err
	}
	publishPath, err := sfs.resolve(cmd.GetPath())
	if err != nil {
		return err
	}
	return r.publishDir(ctx, sfs.dir, cmd.GetVersionId(), publishPath)
}

// publishDir walks publishPath under dir and publishes it as versionID.
func (r *Runtime) publishDir(ctx context.Context, dir, versionID, publishPath string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // read-only handle

	m, files, err := walkManifest(root, publishPath)
	if err != nil {
		return err
	}
	missing, err := r.submitManifest(ctx, versionID, m)
	if err != nil {
		return err
	}
	return r.uploadPublishObjects(ctx, root, missing, files, uploadHigh)
}

// walkManifest builds the manifest rooted at publishPath inside root.
// Symlinks are recorded and never followed, empty directories and
// the executable bit survive, and devices/FIFOs/sockets are rejected
func walkManifest(root *os.Root, publishPath string) (manifest.Manifest, map[string]manifest.Source, error) {
	base, err := localPath(publishPath)
	if err != nil {
		return manifest.Manifest{}, nil, err
	}
	return manifest.Walk(root.FS(), base)
}

// submitManifest streams the tree and returns the objects the store lacks.
func (r *Runtime) submitManifest(ctx context.Context, versionID string, m manifest.Manifest) ([]string, error) {
	if r.client == nil {
		return nil, errors.New("the Node is not connected")
	}
	stream, err := r.client.SubmitManifest(ctx)
	if err != nil {
		return nil, err
	}
	if len(m.Entries) == 0 {
		if err := stream.Send(&nodev1.ManifestChunk{VersionId: versionID}); err != nil {
			return nil, sendStatus(err, stream.CloseAndRecv)
		}
	}
	for start := 0; start < len(m.Entries); start += publishChunkEntries {
		end := start + publishChunkEntries
		if end > len(m.Entries) {
			end = len(m.Entries)
		}
		chunk := &nodev1.ManifestChunk{Entries: make([]*nodev1.ManifestEntry, 0, end-start)}
		if start == 0 {
			chunk.VersionId = versionID
		}
		for _, entry := range m.Entries[start:end] {
			converted := &nodev1.ManifestEntry{
				Path: entry.Path, Type: entry.Type, Sha256: entry.SHA256,
				Executable: entry.Executable, Target: entry.Target,
				Blocks: entry.Blocks,
			}
			if entry.Blocks != nil {
				converted.Sha256 = "" // the Control Plane computes it
			}
			if entry.Size != nil {
				size := *entry.Size
				converted.Size = &size
			}
			chunk.Entries = append(chunk.Entries, converted)
		}
		if err := stream.Send(chunk); err != nil {
			return nil, sendStatus(err, stream.CloseAndRecv)
		}
	}
	ack, err := stream.CloseAndRecv()
	if err != nil {
		return nil, err
	}
	return ack.GetMissingSha256(), nil
}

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
