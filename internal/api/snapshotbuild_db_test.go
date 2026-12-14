package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zibyn/orrery/internal/store"
)

// newBuildAPI is the Volume API harness with the build deployment limits set.
func newBuildAPI(t *testing.T) *volumeAPI {
	t.Helper()
	a := newVolumeAPI(t)
	a.s.cfg.RegistryAddr = "registry.test"
	a.s.cfg.BuildCPU = 1
	a.s.cfg.BuildMemory = 1 << 30
	a.s.cfg.BuildTimeout = time.Minute
	return a
}

// createSnapshotFor creates a Snapshot owned by the harness User.
func (a *volumeAPI) createSnapshotFor(t *testing.T) store.Snapshot {
	t.Helper()
	snap, err := a.s.q.CreateSnapshot(a.ctx, store.CreateSnapshotParams{
		ID: uuid.New(), OwnerID: &a.user, Name: "build-" + uuid.NewString()[:8],
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// startBuildContexts posts a build whose named contexts are Volume references.
func (a *volumeAPI) startBuildContexts(snapshotID string, contexts map[string]string) resp {
	return a.do(http.MethodPost, "/snapshots/"+snapshotID+"/versions", map[string]any{
		"build": map[string]any{"dockerfile": "FROM scratch\nRUN true\n", "contexts": contexts},
	})
}

// buildCommand derives the BuildSnapshot the Reconciler would send for version.
func (a *volumeAPI) buildCommand(t *testing.T, versionID uuid.UUID) (contexts []struct {
	Name         string
	VolumeID     string
	GenerationID string
}) {
	t.Helper()
	rows, err := a.s.q.ListBuildRuns(a.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.SnapshotVersion.ID != versionID {
			continue
		}
		cmd, err := a.s.reconcile.buildCommand(a.ctx, row)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cmd.GetContexts() {
			contexts = append(contexts, struct {
				Name         string
				VolumeID     string
				GenerationID string
			}{c.GetName(), c.GetVolumeId(), c.GetGenerationId()})
		}
		return contexts
	}
	t.Fatalf("no build run for version %s", versionID)
	return nil
}

// A build context names a Volume: the build pins that Volume's head Generation
// read-only at contexts/<name> and hands it to the Agent as the named context.
func TestBuildContextPinsVolumeGeneration(t *testing.T) {
	a := newBuildAPI(t)
	volume := a.createVolumeMode("assets", VolumeModeReadOnly)
	head := a.commitVolume(volume.ID, a.fixtureTree())

	snap := a.createSnapshotFor(t)
	version := want[snapshotVersionDTO](t, a.startBuildContexts(snap.ID.String(), map[string]string{"ctx": "assets"}), http.StatusCreated)
	if version.BuildSandboxID == nil {
		t.Fatalf("build version = %+v, want build_sandbox_id", version)
	}

	mounts, err := a.s.q.ListSandboxVolumeMounts(a.ctx, uuid.MustParse(*version.BuildSandboxID))
	if err != nil {
		t.Fatal(err)
	}
	if len(mounts) != 1 {
		t.Fatalf("build sandbox Volumes = %+v, want one context mount", mounts)
	}
	mount := mounts[0]
	if mount.Path != "contexts/ctx" || mount.Mode != VolumeModeReadOnly {
		t.Fatalf("context mount = %+v, want path contexts/ctx mode ro", mount)
	}
	if mount.GenerationID == nil || *mount.GenerationID != head {
		t.Fatalf("context Generation = %v, want the pinned head %s", mount.GenerationID, head)
	}

	contexts := a.buildCommand(t, uuid.MustParse(version.ID))
	if len(contexts) != 1 {
		t.Fatalf("BuildSnapshot contexts = %+v, want one", contexts)
	}
	if contexts[0].Name != "ctx" || contexts[0].VolumeID != volume.ID || contexts[0].GenerationID != head.String() {
		t.Fatalf("BuildSnapshot context = %+v, want ctx/%s/%s", contexts[0], volume.ID, head)
	}
}

// A build context accepts a read-only Volume even while Sandboxes read it, and
// a write-only Volume only while no Sandbox holds it.
func TestBuildContextAdmissionModes(t *testing.T) {
	a := newBuildAPI(t)
	snap := a.createSnapshotFor(t)

	ro := a.createVolumeMode("shared", VolumeModeReadOnly)
	a.commitVolume(ro.ID, a.fixtureTree())
	a.createSandbox(mountReq{ro.ID, "/data"}).want(t, http.StatusCreated)
	a.startBuildContexts(snap.ID.String(), map[string]string{"ctx": "shared"}).want(t, http.StatusCreated)

	rw := a.createVolumeMode("exclusive", VolumeModeReadWrite)
	a.commitVolume(rw.ID, a.fixtureTree())
	a.createSandbox(mountReq{rw.ID, "/rw"}).want(t, http.StatusCreated)
	held := a.startBuildContexts(snap.ID.String(), map[string]string{"ctx": "exclusive"})
	held.want(t, http.StatusConflict)
	if code := problemCode(held.body); code != "conflict" {
		t.Fatalf("held write-only context problem = %q, want conflict: %s", code, held.body)
	}

	// An unheld write-only Volume is safe: the build pins its head.
	a.createVolumeMode("free", VolumeModeReadWrite)
	a.startBuildContexts(snap.ID.String(), map[string]string{"ctx": "free"}).want(t, http.StatusCreated)
}

// A build keeps the Generation it pinned when it was admitted; a later write
// moves only the next build's pin.
func TestBuildContextPinsGenerationAgainstLaterWrites(t *testing.T) {
	a := newBuildAPI(t)
	volume := a.createVolumeMode("data", VolumeModeReadOnly)
	head1 := a.commitVolume(volume.ID, a.fixtureTree())
	snap := a.createSnapshotFor(t)
	first := want[snapshotVersionDTO](t, a.startBuildContexts(snap.ID.String(), map[string]string{"ctx": "data"}), http.StatusCreated)

	head2 := a.commitVolume(volume.ID, a.fixtureTree())
	if contexts := a.buildCommand(t, uuid.MustParse(first.ID)); contexts[0].GenerationID != head1.String() {
		t.Fatalf("running build reads Generation %s, want the pinned %s", contexts[0].GenerationID, head1)
	}

	second := want[snapshotVersionDTO](t, a.startBuildContexts(snap.ID.String(), map[string]string{"ctx": "data"}), http.StatusCreated)
	if contexts := a.buildCommand(t, uuid.MustParse(second.ID)); contexts[0].GenerationID != head2.String() {
		t.Fatalf("next build reads Generation %s, want the new head %s", contexts[0].GenerationID, head2)
	}
}

// `resource[@version]` is gone: an '@' is part of the Volume name, so a name
// that only resolved before by splitting the suffix is now not found.
func TestBuildContextRejectsVersionSuffix(t *testing.T) {
	a := newBuildAPI(t)
	a.createVolumeMode("assets", VolumeModeReadOnly)
	snap := a.createSnapshotFor(t)
	r := a.startBuildContexts(snap.ID.String(), map[string]string{"ctx": "assets@" + uuid.NewString()})
	r.want(t, http.StatusNotFound)
}
