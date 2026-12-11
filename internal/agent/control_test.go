package agent

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	imagesapi "github.com/containerd/containerd/api/services/images/v1"
	introspectionapi "github.com/containerd/containerd/api/services/introspection/v1"
	containertypes "github.com/containerd/containerd/api/types"
	containerd "github.com/containerd/containerd/v2/client"
	"time"

	buildkitapi "github.com/moby/buildkit/api/services/control"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/nodeproto"
)

type heartbeatControl struct {
	nodev1.UnimplementedNodeServer
	heartbeats chan *nodev1.Heartbeat
}

func (s *heartbeatControl) Control(stream nodev1.Node_ControlServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	if err := stream.Send(&nodev1.ControlMessage{Message: &nodev1.ControlMessage_HelloAck{HelloAck: &nodev1.HelloAck{Accepted: true}}}); err != nil {
		return err
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		if heartbeat := msg.GetHeartbeat(); heartbeat != nil {
			select {
			case s.heartbeats <- heartbeat:
			case <-stream.Context().Done():
				return nil
			}
		}
	}
}

func nodeHeartbeat(t *testing.T, rt *Runtime) *nodev1.Heartbeat {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := &heartbeatControl{heartbeats: make(chan *nodev1.Heartbeat, 4)}
	gs := grpc.NewServer()
	nodev1.RegisterNodeServer(gs, srv)
	go gs.Serve(lis) //nolint:errcheck // test server
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///heartbeat-test", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() }) //nolint:errcheck // test
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan struct{})
	presignSocket := filepath.Join(t.TempDir(), "presign.sock")
	go func() {
		defer close(done)
		_, _ = runControlStream(ctx, conn, rt, Identity{NodeID: "disk-test"}, RunOptions{DiskWatermark: DefaultDiskWatermark, PresignSocket: presignSocket}, "test")
	}()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case heartbeat := <-srv.heartbeats:
		return heartbeat
	case <-time.After(20 * time.Second):
		t.Fatal("Node sent no heartbeat")
		return nil
	}
}

func TestNodeHeartbeatObservesDataFilesystem(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("unprivileged Local probe fixture required; do not start host units")
	}
	rt := newLocalRuntime(t.TempDir(), "disk-test", localUser{}, "")
	rt.diskUsage = func(path string) (uint64, uint64, uint64, error) {
		if path == rt.dataRoot {
			return 2, 5, 100, nil
		}
		return 1, 900, 1000, nil // healthy root filesystem must not hide data pressure
	}
	hb := nodeHeartbeat(t, rt)
	if hb.DiskFree != 5 || hb.DiskTotal != 100 || len(hb.DiskRegions) != 1 || !reflect.DeepEqual(hb.DiskRegions[0].Areas, []string{"agent_data"}) {
		t.Fatalf("heartbeat must report the actual data filesystem: %v", hb)
	}
}

type storageIntrospection struct {
	introspectionapi.UnimplementedIntrospectionServer
	snapshot, content string
}

func (s *storageIntrospection) Plugins(context.Context, *introspectionapi.PluginsRequest) (*introspectionapi.PluginsResponse, error) {
	return &introspectionapi.PluginsResponse{Plugins: []*introspectionapi.Plugin{
		{Type: "io.containerd.snapshotter.v1", ID: "overlayfs", Exports: map[string]string{"root": s.snapshot}},
		{Type: "io.containerd.content.v1", ID: "content", Exports: map[string]string{"root": s.content}},
	}}, nil
}

type unavailableProbeImage struct {
	imagesapi.UnimplementedImagesServer
}

func (*unavailableProbeImage) Get(context.Context, *imagesapi.GetImageRequest) (*imagesapi.GetImageResponse, error) {
	// Existing image metadata prevents a pull; the absent lease/content services
	// make the Runtime probe fail without reaching the network or host runtime.
	return &imagesapi.GetImageResponse{Image: &imagesapi.Image{Name: probeImage, Target: &containertypes.Descriptor{MediaType: "application/vnd.oci.image.manifest.v1+json", Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}}, nil
}

func diskRuntime(t *testing.T, data, snapshot, content string) *Runtime {
	t.Helper()
	lis, err := net.Listen("unix", filepath.Join(t.TempDir(), "containerd.sock"))
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	introspectionapi.RegisterIntrospectionServer(gs, &storageIntrospection{snapshot: snapshot, content: content})
	imagesapi.RegisterImagesServer(gs, &unavailableProbeImage{})
	go gs.Serve(lis) //nolint:errcheck // test server
	t.Cleanup(gs.Stop)
	client, err := containerd.New(lis.Addr().String(), containerd.WithDefaultNamespace(containerdNamespace))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() }) //nolint:errcheck // test
	rt := newRuntime(ProviderContainerd, data, "disk-test")
	rt.driver = &containerdDriver{r: rt, client: client}
	return rt
}

func TestNodeHeartbeatDeduplicatesStorageFilesystem(t *testing.T) {
	data, snapshot, content := t.TempDir(), t.TempDir(), t.TempDir()
	rt := diskRuntime(t, data, snapshot, content)
	var fs syscall.Statfs_t
	if err := syscall.Statfs(data, &fs); err != nil {
		t.Fatal(err)
	}
	hb := nodeHeartbeat(t, rt)
	if len(hb.DiskRegions) != 1 || !reflect.DeepEqual(hb.DiskRegions[0].Areas, []string{"agent_data", "containerd", "containerd_content"}) || hb.DiskTotal != fs.Blocks*uint64(fs.Bsize) {
		t.Fatalf("co-located directories must share one observation, not add capacities: %v", hb)
	}
}

func TestNodeDataPressureEvictsOnlyDataCache(t *testing.T) {
	data, snapshot, content := t.TempDir(), t.TempDir(), t.TempDir()
	rt := diskRuntime(t, data, snapshot, content)
	block := filepath.Join(data, "cache", "blocks", "cached-block")
	if err := os.MkdirAll(filepath.Dir(block), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(block, []byte("committed cache"), 0o644); err != nil {
		t.Fatal(err)
	}
	uncommitted := filepath.Join(data, "sandboxes", "uncommitted")
	if err := os.MkdirAll(uncommitted, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(uncommitted, "dirty"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	rt.diskUsage = func(path string) (uint64, uint64, uint64, error) {
		if path == data || strings.HasPrefix(path, data+"/") {
			return 2, 5, 100, nil
		}
		return 1, 900, 1000, nil
	}
	nodeHeartbeat(t, rt)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(block); os.IsNotExist(err) {
			if _, err := os.Stat(filepath.Join(uncommitted, "dirty")); err != nil {
				t.Fatalf("uncommitted data was touched: %v", err)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("data pressure did not evict the data filesystem's cache")
}

type diskBuildkit struct {
	buildkitapi.UnimplementedControlServer
	pruned chan struct{}
}

func (*diskBuildkit) ListWorkers(context.Context, *buildkitapi.ListWorkersRequest) (*buildkitapi.ListWorkersResponse, error) {
	return &buildkitapi.ListWorkersResponse{}, nil
}
func (s *diskBuildkit) Prune(_ *buildkitapi.PruneRequest, _ grpc.ServerStreamingServer[buildkitapi.UsageRecord]) error {
	s.pruned <- struct{}{}
	return nil
}

func TestNodeBuildkitPressurePrunesOnlyBuildkit(t *testing.T) {
	rt := diskRuntime(t, t.TempDir(), t.TempDir(), t.TempDir())
	lock, err := os.Create(filepath.Join(t.TempDir(), "buildkitd.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close() //nolint:errcheck // actual daemon storage marker
	lis, err := net.Listen("unix", filepath.Join(t.TempDir(), "buildkit.sock"))
	if err != nil {
		t.Fatal(err)
	}
	bk := &diskBuildkit{pruned: make(chan struct{}, 1)}
	gs := grpc.NewServer()
	buildkitapi.RegisterControlServer(gs, bk)
	go gs.Serve(lis) //nolint:errcheck // test server
	t.Cleanup(gs.Stop)
	rt.buildkit = "unix://" + lis.Addr().String()
	block := filepath.Join(rt.dataRoot, "cache", "blocks", "healthy-cache")
	if err := os.MkdirAll(filepath.Dir(block), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(block, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	rt.diskUsage = func(path string) (uint64, uint64, uint64, error) {
		if strings.HasPrefix(path, "/proc/") {
			return 3, 5, 100, nil
		}
		return 1, 900, 1000, nil
	}
	hb := nodeHeartbeat(t, rt)
	if hb.DiskFree != 5 || hb.DiskTotal != 100 || len(hb.DiskRegions) != 2 || !reflect.DeepEqual(hb.DiskRegions[1].Areas, []string{"buildkit"}) {
		t.Fatalf("BuildKit disk missing from heartbeat: %v", hb)
	}
	select {
	case <-bk.pruned:
		if _, err := os.Stat(block); err != nil {
			t.Fatalf("healthy data cache was evicted: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("pressured BuildKit storage was not pruned")
	}
}

func TestNodeHeartbeatMarksFailedSamplesUnavailable(t *testing.T) {
	rt := diskRuntime(t, t.TempDir(), t.TempDir(), t.TempDir())
	rt.diskUsage = func(path string) (uint64, uint64, uint64, error) {
		if path == rt.dataRoot {
			return 2, 90, 100, syscall.EIO
		}
		return 1, 900, 1000, nil
	}
	hb := nodeHeartbeat(t, rt)
	if hb.DiskTotal != 0 || hb.DiskFree != 0 || len(hb.DiskRegions) != 2 || hb.DiskRegions[0].Available || hb.DiskRegions[0].Total != 0 {
		t.Fatalf("failed sampling must not claim confirmed free space: %v", hb)
	}
}

// blockingProbe is a driver whose self-check runs until its context ends.
type blockingProbe struct {
	runtimeDriver
	probing chan struct{}
}

func (d *blockingProbe) probe(ctx context.Context) (nodeproto.CapabilityReport, error) {
	d.probing <- struct{}{}
	<-ctx.Done()
	return nodeproto.CapabilityReport{}, ctx.Err()
}
func (d *blockingProbe) healthy(context.Context) bool                     { return true }
func (d *blockingProbe) adopt(context.Context, func(string, int64))       {}
func (d *blockingProbe) scan(context.Context, func(string, int64))        {}
func (d *blockingProbe) watchEvents(context.Context, func(string, int64)) {}

// dropControl accepts Hello, then ends the stream on a send to drop.
type dropControl struct {
	nodev1.UnimplementedNodeServer
	drop         chan struct{}
	capabilities chan struct{}
}

func (s *dropControl) Control(stream nodev1.Node_ControlServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	if err := stream.Send(&nodev1.ControlMessage{Message: &nodev1.ControlMessage_HelloAck{
		HelloAck: &nodev1.HelloAck{Accepted: true},
	}}); err != nil {
		return err
	}
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				return
			}
			if msg.GetCapabilities() != nil {
				s.capabilities <- struct{}{}
			}
		}
	}()
	select {
	case <-s.drop:
	case <-stream.Context().Done():
	}
	return nil
}

// #233: a stream the Control Plane drops ends the Control stream at once, even
// while the self-check runs; the next stream runs the self-check again.
func TestDroppedStreamCutsTheSelfCheckShort(t *testing.T) {
	lis := bufconn.Listen(1 << 20)
	srv := &dropControl{drop: make(chan struct{}), capabilities: make(chan struct{}, 4)}
	gs := grpc.NewServer()
	nodev1.RegisterNodeServer(gs, srv)
	go gs.Serve(lis) //nolint:errcheck // test server
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() }) //nolint:errcheck // test

	driver := &blockingProbe{probing: make(chan struct{}, 1)}
	rt := newRuntime(ProviderContainerd, t.TempDir(), "node-1")
	rt.driver = driver
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	connect := func() chan error {
		done := make(chan error, 1)
		go func() {
			_, err := runControlStream(ctx, conn, rt, Identity{NodeID: "node-1"}, RunOptions{DiskWatermark: DefaultDiskWatermark}, "test")
			done <- err
		}()
		select {
		case <-driver.probing:
		case <-time.After(5 * time.Second):
			t.Fatal("the self-check did not start")
		}
		return done
	}

	done := connect()
	srv.drop <- struct{}{}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the stream ended without the receive error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the stream waited for the self-check after the stream dropped")
	}
	select {
	case <-srv.capabilities:
		t.Fatal("a cut-short self-check sent Capabilities")
	default:
	}

	// The reconnect: a new stream runs the self-check from the start.
	done = connect()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the second stream did not end")
	}
}
