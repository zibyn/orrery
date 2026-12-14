package api

import (
	"testing"

	"github.com/google/uuid"

	"github.com/zibyn/orrery/internal/store"
)

// A read-write mount follows the Volume's current head (a re-sent Create must
// not remount the head a periodic commit replaced); a read-only mount keeps
// the Generation pinned at create or start.
func TestSandboxVolumeMountsPinReadOnlyGenerations(t *testing.T) {
	volume := uuid.MustParse("0198c7a2-0000-7000-8000-0000000000aa")
	head := uuid.MustParse("0198c7a2-0000-7000-8000-0000000000b1")
	pinned := uuid.MustParse("0198c7a2-0000-7000-8000-0000000000b2")
	mounts := sandboxVolumeMounts([]store.ListSandboxVolumeMountsRow{
		{VolumeID: volume, Path: "/rw", Name: "rw", HeadGenerationID: &head, GenerationID: &pinned, Mode: VolumeModeReadWrite},
		{VolumeID: volume, Path: "/ro", Name: "ro", HeadGenerationID: &head, GenerationID: &pinned, Mode: VolumeModeReadOnly},
		{VolumeID: volume, Path: "/empty", Name: "empty", Mode: VolumeModeReadOnly},
	})
	if len(mounts) != 3 {
		t.Fatalf("mounts = %v", mounts)
	}
	if got := mounts[0].GetHeadGenerationId(); got != head.String() {
		t.Fatalf("read-write mount = %s, want the current head %s", got, head)
	}
	if got := mounts[1].GetHeadGenerationId(); got != pinned.String() {
		t.Fatalf("read-only mount = %s, want the pinned %s", got, pinned)
	}
	if got := mounts[2].GetHeadGenerationId(); got != "" {
		t.Fatalf("never-committed read-only mount = %q, want empty", got)
	}
	if mounts[1].GetMode() != VolumeModeReadOnly || mounts[1].GetPath() != "/ro" || mounts[1].GetName() != "ro" {
		t.Fatalf("read-only mount = %+v", mounts[1])
	}
}
