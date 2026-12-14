// Package agent is the Node Agent: enrollment, the Control stream, and the
// Runtime capability self-check (docs/spec/node-protocol.md, runtime.md §9).
package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	nodev1 "github.com/zibyn/orrery/gen/node/v1"
	"github.com/zibyn/orrery/internal/buildinfo"
	"github.com/zibyn/orrery/internal/nodeproto"
	"github.com/zibyn/orrery/internal/resourcefs"
)

const (
	// HeartbeatInterval is a constant in defaults.md.
	HeartbeatInterval = 15 * time.Second
	DefaultStatePath  = "/var/lib/orrery-agent/identity.json"
	// DefaultContainerdSock and DefaultSandboxSubnet are the containerd
	// Provider's defaults (runtime.md §9, defaults.md). The socket is the
	// Agent's own containerd that install.sh runs.
	DefaultContainerdSock = "/run/orrery/containerd/containerd.sock"
	// DefaultBuildkitAddr is the buildkitd install.sh runs (runtime.md §12).
	DefaultBuildkitAddr  = "unix:///run/orrery/buildkit/buildkitd.sock"
	DefaultSandboxSubnet = "10.213.0.0/24"
	DefaultDataRoot      = "/var/lib/orrery"
	DefaultReserveCPU    = 1.0
	DefaultReserveBytes  = 2 << 30 // 2 GiB
	// DefaultDiskWatermark is the fraction of the disk that must stay free
	// (defaults.md, Node configuration).
	DefaultDiskWatermark = 0.10

	maxBackoff = time.Minute
)

// Identity is what `enroll` leaves behind for `run`. It is the Node's only
// secret and never leaves the host unencrypted.
type Identity struct {
	NodeURL   string `json:"node_url"`
	NodeID    string `json:"node_id"`
	NodeToken string `json:"node_token"`
}

type EnrollOptions struct {
	Server string
	CAPath string
	Packet string
	Name   string
	State  string
	// DataRoot holds mesh.key, which a new identity must not inherit.
	DataRoot string
}

// Enroll redeems a single-use Enrollment Packet and stores the Node identity
// with mode 0600.
func Enroll(ctx context.Context, opts EnrollOptions) (Identity, error) {
	if opts.Packet == "" {
		return Identity{}, errors.New("--packet is required")
	}
	if opts.Server == "" {
		return Identity{}, errors.New("--server is required")
	}
	name := opts.Name
	if name == "" {
		host, err := os.Hostname()
		if err != nil {
			return Identity{}, fmt.Errorf("hostname: %w", err)
		}
		name = host
	}
	version := buildinfo.Version()
	creds, err := transportCredentials(opts.CAPath, opts.Server)
	if err != nil {
		return Identity{}, err
	}
	conn, err := grpc.NewClient(opts.Server, grpc.WithTransportCredentials(creds))
	if err != nil {
		return Identity{}, fmt.Errorf("dial %s: %w", opts.Server, err)
	}
	defer conn.Close() //nolint:errcheck // nothing to flush

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := nodev1.NewNodeClient(conn).Redeem(ctx, &nodev1.RedeemRequest{
		Packet:       opts.Packet,
		Name:         name,
		AgentVersion: version,
		ProtoMajor:   nodeproto.Major,
		ProtoMinor:   nodeproto.Minor,
	})
	if err != nil {
		return Identity{}, fmt.Errorf("redeem Enrollment Packet: %w", err)
	}
	id := Identity{NodeURL: opts.Server, NodeID: resp.NodeId, NodeToken: resp.NodeToken}
	if err := SaveIdentity(opts.State, id); err != nil {
		return Identity{}, err
	}
	removeMeshKey(opts.DataRoot)
	return id, nil
}

func LoadIdentity(path string) (Identity, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Identity{}, fmt.Errorf("read identity %s (run enroll first): %w", path, err)
	}
	var id Identity
	if err := json.Unmarshal(raw, &id); err != nil {
		return Identity{}, fmt.Errorf("parse identity %s: %w", path, err)
	}
	if id.NodeID == "" || id.NodeToken == "" {
		return Identity{}, fmt.Errorf("identity %s is incomplete", path)
	}
	return id, nil
}

func SaveIdentity(path string, id Identity) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create identity directory: %w", err)
	}
	raw, err := json.Marshal(id)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("write identity: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("write identity: %w", err)
	}
	return nil
}

type RunOptions struct {
	CAPath string
	Server string // overrides the address stored at enroll time
	State  string
	// Containerd is the containerd socket and SandboxSubnet the address
	// pool for --runtime containerd (runtime.md §9, §13).
	Containerd    string
	SandboxSubnet string
	// Isolation is the containerd Node's Isolation Runtime, runc or runsc
	// (runtime.md §9); empty elsewhere.
	Isolation string
	// Runtime is the Node's one Runtime Provider:
	// containerd or local.
	Runtime string
	// LocalUser is the unprivileged user every Local Runtime Exec runs as
	// (runtime.md §10). Required for --runtime local.
	LocalUser string
	// localUser is the resolved LocalUser, filled by Run.
	localUser *localUser
	// Buildkit is the standalone buildkitd endpoint. Empty means none, and
	// snapshot_build is unsupported (runtime.md §12); the flag defaults to
	// DefaultBuildkitAddr.
	Buildkit      string
	DataRoot      string
	ReserveCPU    float64
	ReserveMemory int64
	DiskWatermark float64
	// MeshPort is the WireGuard listen port and MeshEndpoint the optional
	// host:port other Nodes dial (defaults.md).
	MeshPort     int
	MeshEndpoint string
	// ResourceFSSocket is orrery-resourcefs's control socket and
	// PresignSocket the one the Agent answers its presign requests on
	// (runtime.md §11).
	ResourceFSSocket string
	PresignSocket    string
	// resourceRefs counts Resource holders across Control streams;
	// volumeGenerationRefs the same for read-only Volume Generations.
	resourceRefs         *resourceRefs
	volumeGenerationRefs *resourceRefs
	// mesh is the started Node Mesh, filled by Run; nil without one.
	mesh *mesh
}

// resolveRuntime picks the one Runtime Provider this Node runs.
func resolveRuntime(name string) (string, error) {
	switch name {
	case "", ProviderContainerd:
		return ProviderContainerd, nil
	case ProviderLocal:
		return ProviderLocal, nil
	default:
		return "", fmt.Errorf("unknown runtime %q", name)
	}
}

// Isolation Runtimes a containerd Node runs every Sandbox under.
const (
	IsolationRunc  = "runc"
	IsolationRunsc = "runsc"
)

// resolveIsolation is the Node's --isolation: runc unless runsc is named,
// and only on a containerd Node.
func resolveIsolation(provider, isolation string) (string, error) {
	if provider != ProviderContainerd {
		if isolation != "" {
			return "", fmt.Errorf("--isolation applies only to --runtime containerd, not %s", provider)
		}
		return "", nil
	}
	switch isolation {
	case "", IsolationRunc:
		return IsolationRunc, nil
	case IsolationRunsc:
		return IsolationRunsc, nil
	default:
		return "", fmt.Errorf("unknown isolation %q: want runc or runsc", isolation)
	}
}

// Run keeps one Control stream alive, probing capabilities once per
// connection. NOT_FOUND/UNAUTHENTICATED clears local identity; anything else
// keeps it and backs off (the identity boundary's asymmetric rule).
func Run(ctx context.Context, opts RunOptions) error {
	provider, err := resolveRuntime(opts.Runtime)
	if err != nil {
		return err
	}
	opts.Runtime = provider
	if opts.Isolation, err = resolveIsolation(provider, opts.Isolation); err != nil {
		return err
	}
	if provider == ProviderLocal {
		// Local Runtime uses the system manager and systemd-run, so the Agent
		// must be root; commands never run as root (runtime.md §10).
		if os.Geteuid() != 0 {
			return errors.New("runtime local requires the Agent to run as root (system manager)")
		}
		user, err := lookupLocalUser(opts.LocalUser)
		if err != nil {
			return err
		}
		opts.localUser = &user
	}
	id, err := LoadIdentity(opts.State)
	if err != nil {
		return err
	}
	server := opts.Server
	if server == "" {
		server = id.NodeURL
	}
	if server == "" {
		return errors.New("no node address: pass --server or re-enroll")
	}
	if opts.DataRoot == "" {
		opts.DataRoot = DefaultDataRoot
	}
	if opts.Containerd == "" {
		opts.Containerd = DefaultContainerdSock
	}
	if opts.SandboxSubnet == "" {
		opts.SandboxSubnet = DefaultSandboxSubnet
	}
	if opts.ReserveMemory == 0 {
		opts.ReserveMemory = DefaultReserveBytes
	}
	if opts.DiskWatermark <= 0 {
		opts.DiskWatermark = DefaultDiskWatermark
	}
	if err := PrepareDataRoot(opts.DataRoot); err != nil {
		return err
	}
	removeLegacyResourceCache(opts.DataRoot)
	if opts.ResourceFSSocket == "" {
		opts.ResourceFSSocket = resourcefs.DefaultControlSocket
	}
	if opts.PresignSocket == "" {
		opts.PresignSocket = resourcefs.DefaultPresignSocket
	}
	opts.resourceRefs = &resourceRefs{}
	opts.volumeGenerationRefs = &resourceRefs{}
	// runsc cannot execute the Supervisor from a tmpfs bind mount (runtime.md §9).
	if opts.Isolation == IsolationRunsc && onTmpfs(filepath.Join(opts.DataRoot, "bin")) {
		return fmt.Errorf("--isolation runsc needs a --data-root off tmpfs: %s is on tmpfs", opts.DataRoot)
	}
	if opts.MeshEndpoint != "" {
		if _, _, err := net.SplitHostPort(opts.MeshEndpoint); err != nil {
			return fmt.Errorf("--mesh-endpoint: %w", err)
		}
	}
	if opts.MeshPort == 0 {
		opts.MeshPort = DefaultMeshPort
	}
	if provider == ProviderContainerd {
		// The interface outlives each Control stream; without kernel WireGuard
		// the Node runs on with no Mesh paths (runtime.md §15).
		if opts.mesh, err = startMesh(opts.DataRoot, opts.MeshPort, opts.MeshEndpoint, opts.SandboxSubnet); err != nil {
			slog.Warn("node mesh unavailable", "error", err)
		}
	}
	version := buildinfo.Version()

	backoff := time.Second
	for {
		connected, err := runOnce(ctx, server, id, opts, version)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil && clearsIdentity(err) {
			if rmErr := os.Remove(opts.State); rmErr != nil && !os.IsNotExist(rmErr) {
				slog.Warn("identity was rejected and could not be removed", "error", rmErr)
			}
			removeMeshKey(opts.DataRoot)
			return fmt.Errorf("identity rejected by the Control Plane, local identity cleared: %w", err)
		}
		if connected {
			backoff = time.Second
		}
		if err != nil {
			if isIncompatible(err) {
				slog.Error("Node protocol version incompatible; keep this Agent installed and upgrade the Control Plane first",
					"error", err)
			} else {
				slog.Warn("control stream ended", "error", err, "retry_in", backoff)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func clearsIdentity(err error) bool {
	switch status.Code(err) {
	case codes.NotFound, codes.Unauthenticated:
		return true
	default:
		return false
	}
}

func isIncompatible(err error) bool {
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.FailedPrecondition {
		return false
	}
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.Reason == "incompatible" {
			return true
		}
	}
	return false
}

func runOnce(ctx context.Context, server string, id Identity, opts RunOptions, version string) (bool, error) {
	// The --runtime flag is the single source of truth (resolveRuntime).
	var rt *Runtime
	if opts.Runtime == ProviderContainerd {
		var err error
		rt, err = newContainerdRuntime(opts.Containerd, opts.SandboxSubnet, opts.Isolation, opts.DataRoot, id.NodeID)
		if err != nil {
			return false, err
		}
	}
	if opts.Runtime == ProviderLocal {
		if opts.localUser == nil {
			return false, errors.New("runtime local needs --local-user")
		}
		rt = newLocalRuntime(opts.DataRoot, id.NodeID, *opts.localUser, agentBinDir())
	}
	defer rt.driver.close()
	rt.buildkit = opts.Buildkit
	rt.mesh = opts.mesh
	rt.resourcefs = resourcefs.Client{Socket: opts.ResourceFSSocket}
	rt.volumes = resourcefs.Client{Socket: opts.ResourceFSSocket}
	if opts.resourceRefs != nil {
		rt.resourceRefs = opts.resourceRefs
	}
	if opts.volumeGenerationRefs != nil {
		rt.volumeGenerationRefs = opts.volumeGenerationRefs
	}
	creds, err := transportCredentials(opts.CAPath, server)
	if err != nil {
		return false, err
	}
	conn, err := grpc.NewClient(server, append([]grpc.DialOption{grpc.WithTransportCredentials(creds)}, nodeTokenOptions(id.NodeToken)...)...)
	if err != nil {
		return false, err
	}
	defer conn.Close() //nolint:errcheck // stream ends first
	return runControlStream(ctx, conn, rt, id, opts, version)
}

// nodeTokenOptions authorize every call on the Agent's connection with the
// Node Token, whatever context it runs on: commands use the Control
// stream's, but the block cache's presigns, the periodic Volume commit and
// the eviction report do not.
func nodeTokenOptions(token string) []grpc.DialOption {
	authorize := func(ctx context.Context) context.Context {
		if md, _ := metadata.FromOutgoingContext(ctx); len(md.Get("authorization")) > 0 {
			return ctx
		}
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	return []grpc.DialOption{
		grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			return invoker(authorize(ctx), method, req, reply, cc, opts...)
		}),
		grpc.WithChainStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			return streamer(authorize(ctx), desc, cc, method, opts...)
		}),
	}
}

// runControlStream runs one Control stream on conn: Hello, the self-check, then
// heartbeats until the stream or ctx ends.
func runControlStream(ctx context.Context, conn *grpc.ClientConn, rt *Runtime, id Identity, opts RunOptions, version string) (bool, error) {
	streamCtx, cancel := context.WithCancel(metadata.AppendToOutgoingContext(ctx,
		"authorization", "Bearer "+id.NodeToken))
	defer cancel()
	stream, err := nodev1.NewNodeClient(conn).Control(streamCtx)
	if err != nil {
		return false, err
	}
	if err := stream.Send(&nodev1.AgentMessage{Message: &nodev1.AgentMessage_Hello{
		Hello: &nodev1.Hello{
			NodeId:       id.NodeID,
			AgentVersion: version,
			ProtoMajor:   nodeproto.Major,
			ProtoMinor:   nodeproto.Minor,
			Mesh:         opts.mesh.hello(),
		},
	}}); err != nil {
		return false, err
	}
	first, err := stream.Recv()
	if err != nil {
		return false, err
	}
	ack := first.GetHelloAck()
	if ack == nil || !ack.Accepted {
		return false, errors.New("the Control Plane rejected Hello")
	}
	rt.setRegistryCredential(ack.RegistryCredential)
	rt.setEgressRules(ack.GetEgressRules().GetAllow(), ack.GetEgressRules().GetDeny())
	slog.Info("control stream connected", "node_id", id.NodeID)

	// One goroutine owns Send; the receive loop and command goroutines only
	// queue messages, so the stream is never written concurrently.
	out := make(chan *nodev1.AgentMessage, 128)
	sendErr := make(chan error, 1)
	send := func(msg *nodev1.AgentMessage) {
		select {
		case out <- msg:
		case <-streamCtx.Done():
		}
	}
	go func() {
		for {
			select {
			case <-streamCtx.Done():
				return
			case msg := <-out:
				if err := stream.Send(msg); err != nil {
					select {
					case sendErr <- err:
					default:
					}
					return
				}
			}
		}
	}()

	// Sandboxes this Node already runs are served from here on; the
	// self-check below only holds back new placements (#178).
	runner := newCommandRunner(streamCtx, rt, send)
	reportSandbox := runner.observeSandbox
	rt.connect(nodev1.NewNodeClient(conn), send)
	recvErr := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				recvErr <- err
				// A dead stream stops the self-check and everything else on it
				// at once, so the Agent reconnects without waiting (#233).
				cancel()
				return
			}
			runner.handle(msg)
		}
	}()

	// orrery-resourcefs reaches the object store only through this
	// connection's Presign (runtime.md §11).
	go rt.servePresign(streamCtx, opts.PresignSocket)
	// An Agent restart must not look like a dead runtime: pick up containers
	// this Node still runs.
	go rt.adopt(streamCtx, func(sandboxID string, generation int64) {
		reportSandbox(sandboxID, generation, nodeproto.SandboxPhaseRunning, "")
	})
	// A Runtime that died takes its Specs with it: end the local records first
	// so their deliveries end with an exit frame. The filesystem is then
	// committed as on a Stop, and gone follows the commit (runtime.md §16).
	reportGone := func(sandboxID string, generation int64) {
		rt.finalizeLost(sandboxID)
		rt.awaitDeliveries(sandboxID)
		go runner.runtimeDied(sandboxID, generation) // a commit can retry for minutes
	}
	go rt.watchEvents(streamCtx, reportGone)
	// Repair what a previous Agent process, or an earlier connection, left
	// unfinished (runtime.md §8).
	go rt.reconcileRecords(streamCtx, reportGone)

	// snapshot_build is the BuildKit endpoint self-check, independent of the
	// Runtime (runtime.md §12). It is reported even when the Runtime probe
	// fails; the Node's status already keeps it out of placement then.
	buildOK := rt.buildkitAvailable(streamCtx)
	report, probeErr := rt.probe(streamCtx)
	health := "healthy"
	if probeErr != nil {
		health = "unhealthy"
		report = nodeproto.CapabilityReport{RuntimeProvider: rt.provider}
		slog.Error("runtime self-check failed", "error", probeErr)
	}
	report = withSnapshotBuild(report, buildOK)
	rt.setEgressEnforced(report)
	// The inventory is a hardware fact; placement still requires the CDI
	// capability above, so a Node without working CDI shows GPUs it cannot attach.
	gpus := enumerateGPUs(streamCtx)
	if streamCtx.Err() != nil {
		// The stream ended during the self-check: nothing goes out on it, and
		// the placements it held back stay held.
		if ctx.Err() != nil {
			return true, nil
		}
		return true, <-recvErr
	}
	send(&nodev1.AgentMessage{Message: &nodev1.AgentMessage_Capabilities{
		Capabilities: capabilitiesMessage(report, gpus),
	}})
	// e2e waits on this line after a Control Plane restart (#239).
	slog.Info("capabilities reported")
	host := hostHardware()
	heartbeat := func() *nodev1.AgentMessage {
		return rt.heartbeatMessage(streamCtx, health, host, opts, gpuHealth(streamCtx, gpus))
	}
	send(heartbeat())
	// Usage is its own background loop: sampling never delays the heartbeat,
	// and a sample that cannot be attributed is simply absent (ticket 04).
	go newUsageSampler().loop(streamCtx, rt, send)

	// A build a previous process (or a dropped stream) left behind is
	// interrupted, never retried (runtime.md §12).
	go rt.resumeBuilds(streamCtx)
	// Cache eviction owns its own loop (runtime.md §11): a Node below the disk
	// watermark reclaims LRU cache without touching Sandbox lifecycle.
	go rt.evictLoop(streamCtx, opts.DiskWatermark)
	if rt.mesh != nil {
		go rt.mesh.reportLoop(streamCtx, send)
	}
	runner.selfChecked()

	ticker := time.NewTicker(HeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return true, nil
		case err := <-recvErr:
			return true, err
		case err := <-sendErr:
			return true, err
		case <-ticker.C:
			// Runtime health is live: a daemon that dies mid-stream must stop
			// receiving placements, not keep its startup verdict.
			hctx, hcancel := context.WithTimeout(streamCtx, 5*time.Second)
			if rt.healthy(hctx) {
				health = "healthy"
			} else {
				health = "unhealthy"
			}
			hcancel()
			send(heartbeat())
			// A container that died on a live Node is reported once.
			go rt.scan(streamCtx, reportGone)
		}
	}
}

type hardware struct {
	CPUCores    float64
	MemoryBytes int64
}

func hostHardware() hardware {
	var info syscall.Sysinfo_t
	var memory int64
	if err := syscall.Sysinfo(&info); err == nil {
		memory = int64(info.Totalram) * int64(info.Unit)
	}
	return hardware{CPUCores: float64(runtime.NumCPU()), MemoryBytes: memory}
}

func (r *Runtime) heartbeatMessage(ctx context.Context, health string, host hardware, opts RunOptions, gpuStates []*nodev1.GPUHealth) *nodev1.AgentMessage {
	regions := r.diskRegions(r.storagePaths(ctx))
	var free, total uint64
	observed := make([]*nodev1.DiskRegion, 0, len(regions))
	for i, region := range regions {
		observed = append(observed, region.DiskRegion)
		if i == 0 || !region.Available || (total != 0 && float64(region.Free)/float64(region.Total) < float64(free)/float64(total)) {
			free, total = region.Free, region.Total
		}
	}
	return &nodev1.AgentMessage{Message: &nodev1.AgentMessage_Heartbeat{
		Heartbeat: &nodev1.Heartbeat{
			RuntimeHealth:  health,
			DiskFree:       free,
			DiskTotal:      total,
			DiskWatermark:  opts.DiskWatermark,
			DiskRegions:    observed,
			CpuCores:       host.CPUCores,
			MemoryBytes:    uint64(host.MemoryBytes),
			ReservedCpu:    opts.ReserveCPU,
			ReservedMemory: uint64(opts.ReserveMemory),
			GpuHealth:      gpuStates,
		},
	}}
}

func capabilitiesMessage(snapshot nodeproto.CapabilityReport, gpus []gpuInfo) *nodev1.Capabilities {
	caps := &nodev1.Capabilities{RuntimeProvider: snapshot.RuntimeProvider}
	for _, entry := range snapshot.Entries {
		caps.Entries = append(caps.Entries, &nodev1.CapabilityEntry{
			Name:  entry.Name,
			Value: capabilityProto(entry.Value),
		})
	}
	for _, gpu := range gpus {
		caps.Gpus = append(caps.Gpus, &nodev1.GPU{Uuid: gpu.UUID, Model: gpu.Model})
	}
	return caps
}

func capabilityProto(value string) nodev1.CapabilityValue {
	switch value {
	case nodeproto.ValueEnforced:
		return nodev1.CapabilityValue_CAPABILITY_VALUE_ENFORCED
	case nodeproto.ValueBestEffort:
		return nodev1.CapabilityValue_CAPABILITY_VALUE_BEST_EFFORT
	default:
		return nodev1.CapabilityValue_CAPABILITY_VALUE_UNSUPPORTED
	}
}

func transportCredentials(caPath, server string) (credentials.TransportCredentials, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: serverName(server)}
	if caPath != "" {
		pem, err := os.ReadFile(caPath)
		if err != nil {
			return nil, fmt.Errorf("read CA %s: %w", caPath, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("CA %s contains no certificates", caPath)
		}
		cfg.RootCAs = pool
	}
	return credentials.NewTLS(cfg), nil
}

func serverName(server string) string {
	host := server
	if i := strings.LastIndex(host, ":"); i > 0 && !strings.Contains(host[i:], "]") {
		host = host[:i]
	}
	return strings.Trim(host, "[]")
}

type storagePath struct{ area, path string }

type diskRegion struct {
	*nodev1.DiskRegion
	device uint64
}

func (r *Runtime) storagePaths(ctx context.Context) []storagePath {
	paths := []storagePath{{area: "agent_data", path: r.dataRoot}}
	if driver, ok := r.driver.(*containerdDriver); ok {
		paths = append(paths, driver.storagePaths(ctx)...)
	}
	if r.buildkit != "" {
		if path := buildkitStoragePath(ctx, r.buildkit); path != "" {
			paths = append(paths, storagePath{area: "buildkit", path: path})
		}
	}
	return paths
}

func (r *Runtime) diskRegions(paths []storagePath) []diskRegion {
	var regions []diskRegion
	for _, path := range paths {
		device, free, total, err := r.diskUsage(path.path)
		region := diskRegion{DiskRegion: &nodev1.DiskRegion{Areas: []string{path.area}, Available: path.path != "" && err == nil && total > 0}, device: device}
		if region.Available {
			region.Free, region.Total = free, total
			merged := false
			for i := range regions {
				if regions[i].Available && regions[i].device == device {
					regions[i].Areas = append(regions[i].Areas, path.area)
					if free < regions[i].Free {
						regions[i].Free = free
					}
					merged = true
					break
				}
			}
			if merged {
				continue
			}
		}
		regions = append(regions, region)
	}
	return regions
}

// buildkitStoragePath samples the running daemon's open root lock, not the
// socket's filesystem or an assumed default. The fd also resolves correctly
// across mount namespaces. Non-local or uninspectable endpoints stay unknown.
func buildkitStoragePath(ctx context.Context, addr string) string {
	path, ok := strings.CutPrefix(addr, "unix://")
	if !ok {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return ""
	}
	defer conn.Close() //nolint:errcheck // observation only
	raw, err := conn.(*net.UnixConn).SyscallConn()
	if err != nil {
		return ""
	}
	var pid int32
	if err := raw.Control(func(fd uintptr) {
		if cred, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED); err == nil {
			pid = cred.Pid
		}
	}); err != nil || pid <= 0 {
		return ""
	}
	fds := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(fds)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		fd := filepath.Join(fds, entry.Name())
		target, err := os.Readlink(fd)
		if err == nil && filepath.Base(target) == "buildkitd.lock" {
			return fd
		}
	}
	return ""
}

func diskUsage(path string) (device, free, total uint64, err error) {
	var fs syscall.Statfs_t
	var stat syscall.Stat_t
	if err = syscall.Stat(path, &stat); err != nil {
		return
	}
	if err = syscall.Statfs(path, &fs); err != nil {
		return
	}
	return uint64(stat.Dev), fs.Bavail * uint64(fs.Bsize), fs.Blocks * uint64(fs.Bsize), nil
}

func onTmpfs(path string) bool {
	const tmpfsMagic = 0x01021994 // TMPFS_MAGIC, statfs(2)
	var stat syscall.Statfs_t
	return syscall.Statfs(path, &stat) == nil && stat.Type == tmpfsMagic
}
