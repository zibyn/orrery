package volumefs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/google/uuid"

	"github.com/zibyn/orrery/internal/generation"
	"github.com/zibyn/orrery/internal/manifest"
)

func validVolume(volume string) bool {
	id, err := uuid.Parse(volume)
	return err == nil && id.String() == volume
}

// validGeneration accepts a Generation id, or the empty id for an empty
// tree (a Volume with no head).
func validGeneration(generation string) bool {
	return generation == "" || validVolume(generation)
}

// volumeDir holds a Volume's mount (mnt) and local state (runtime.md §17).
func (d *daemon) volumeDir(volume string) string {
	return filepath.Join(d.cfg.DataRoot, "volumes", volume)
}

// generationDir is a read-only Generation's mount point. The empty
// Generation (a Volume with no head) is one shared empty tree.
func (d *daemon) generationDir(generation string) string {
	name := generation
	if name == "" {
		name = "empty"
	}
	return filepath.Join(d.cfg.DataRoot, "generations", name)
}

// generationCommand mounts a Volume Generation read-only. Mounting one
// already mounted succeeds; several Sandboxes may share it.
func (d *daemon) generationCommand(req request, resp *response) error {
	if !validGeneration(req.Generation) {
		return fmt.Errorf("invalid Generation %q", req.Generation)
	}
	switch req.Op {
	case "mount-generation":
		if _, ok := d.generations[req.Generation]; ok {
			return nil
		}
		d.mu.Unlock()
		m, err := d.loadGeneration(req.Generation)
		d.mu.Lock()
		if err != nil {
			return err
		}
		if d.handedOver {
			return ErrHandedOver
		}
		if _, ok := d.generations[req.Generation]; ok {
			return nil
		}
		return d.mountGeneration(req.Generation, m)
	case "unmount-generation":
		mt, ok := d.generations[req.Generation]
		delete(d.generations, req.Generation)
		if ok {
			if err := syscall.Unmount(mt.dir, syscall.MNT_DETACH); err != nil && !errors.Is(err, syscall.EINVAL) {
				return fmt.Errorf("unmount Generation %s: %w", req.Generation, err)
			}
		} else {
			detach(d.generationDir(req.Generation))
		}
		return os.RemoveAll(d.generationDir(req.Generation))
	}
	return fmt.Errorf("unknown op %q", req.Op)
}

func (d *daemon) mountGeneration(generation string, m generation.Manifest) error {
	rm, err := readOnlyManifest(m)
	if err != nil {
		return err
	}
	mt := &mount{address: generation, generation: true}
	return d.startMount(mt, newRawFS(rm, d.store, d.cfg.Log), d.generationDir(generation),
		generationMountOptions(generation), "Generation "+generation, d.generations)
}

// readOnlyManifest serves a Generation tree through the Resource file
// system: a hard link becomes a copy of its file, and a FIFO, which the
// Resource tree cannot represent, is not mounted.
func readOnlyManifest(m generation.Manifest) (manifest.Manifest, error) {
	byPath := make(map[string]generation.Entry, len(m.Entries))
	for _, e := range m.Entries {
		byPath[e.Path] = e
	}
	out := manifest.Manifest{Entries: make([]manifest.Entry, 0, len(m.Entries))}
	for _, e := range m.Entries {
		switch e.Type {
		case generation.TypeWhiteout, generation.TypeFIFO:
			continue
		case generation.TypeHardlink:
			target := byPath[e.Target]
			out.Entries = append(out.Entries, manifest.Entry{
				Path: e.Path, Type: manifest.TypeFile, Size: target.Size, SHA256: target.SHA256, Blocks: target.Blocks,
				Executable: target.Mode&0o111 != 0,
			})
		case manifest.TypeFile:
			out.Entries = append(out.Entries, manifest.Entry{
				Path: e.Path, Type: manifest.TypeFile, Size: e.Size, SHA256: e.SHA256, Blocks: e.Blocks,
				Executable: e.Mode&0o111 != 0,
			})
		default:
			out.Entries = append(out.Entries, manifest.Entry{Path: e.Path, Type: e.Type, Target: e.Target})
		}
	}
	return manifest.Normalize(out)
}

// volumeCommand runs a Volume op; called with d.mu held, it returns with
// it held, but releases it around slow work.
func (d *daemon) volumeCommand(req request, resp *response) error {
	if !validVolume(req.Volume) {
		return fmt.Errorf("invalid Volume %q", req.Volume)
	}
	mt, mounted := d.volumes[req.Volume]
	if !mounted && req.Op != "unmount-volume" && hasLog(d.volumeDir(req.Volume)) {
		// A crashed daemon's or a rebooted Node's Volume: rebuilt from its
		// metadata log before anything else (runtime.md §17).
		fs, err := replayVolumeFS(req.Volume, d.volumeDir(req.Volume), d.store, d.cfg.Log)
		if err == nil {
			err = d.serveVolume(req.Volume, fs)
		}
		if err != nil && !errors.Is(err, errNoLog) {
			return fmt.Errorf("replay Volume %s: %w", req.Volume, err)
		}
		mt, mounted = d.volumes[req.Volume]
	}
	switch req.Op {
	case "mount-volume":
		if mounted {
			if mt.volume.keeps(req.Generation) {
				return nil // an Agent restart or a re-sent Create: keep the state
			}
			// Left by a Sandbox that never ran here; the head has moved on.
			delete(d.volumes, req.Volume)
			detach(mt.dir)
		}
		d.mu.Unlock()
		m, err := d.loadGeneration(req.Generation)
		d.mu.Lock()
		if err != nil {
			return err
		}
		if d.handedOver {
			return ErrHandedOver
		}
		if _, ok := d.volumes[req.Volume]; ok {
			return nil
		}
		return d.mountVolume(req.Volume, req.Generation, m)
	case "unmount-volume":
		// Sent once committed or no longer held: a log a crash left goes too.
		if mounted {
			delete(d.volumes, req.Volume)
			if err := syscall.Unmount(mt.dir, syscall.MNT_DETACH); err != nil && !errors.Is(err, syscall.EINVAL) {
				return fmt.Errorf("unmount Volume %s: %w", req.Volume, err)
			}
		} else {
			detach(volumeMountDir(d.volumeDir(req.Volume)))
		}
		return os.RemoveAll(d.volumeDir(req.Volume))
	}
	if !mounted {
		return fmt.Errorf("Volume %s is not mounted", req.Volume)
	}
	// A seal hashes the dirty set; other commands need not wait for it. A
	// handover takes the Volume's own lock, so it never splits one.
	d.mu.Unlock()
	defer d.mu.Lock()
	switch req.Op {
	case "seal-volume":
		s, err := mt.volume.seal(req.taken)
		resp.Sealed = &s
		return err
	case "upload-volume":
		return mt.volume.setUpload(req.Upload, req.Seq)
	default: // committed-volume
		return mt.volume.committed(req.Generation, req.Seq)
	}
}

func (d *daemon) mountVolume(volume, head string, m generation.Manifest) error {
	detach(volumeMountDir(d.volumeDir(volume)))
	fs, err := newVolumeFS(volume, d.volumeDir(volume), head, m, d.store, d.cfg.Log)
	if err != nil {
		return err
	}
	return d.serveVolume(volume, fs)
}

// serveVolume mounts fs at its Volume's mount point; a dead mount a crashed
// daemon left there is detached first.
func (d *daemon) serveVolume(volume string, fs *volumeFS) error {
	mt := &mount{address: volume, volume: fs}
	return d.startMount(mt, fs, volumeMountDir(fs.dir), volumeMountOptions(volume), "Volume "+volume, d.volumes)
}

// loadGeneration reads a Volume's head manifest through a presigned GET; no
// head is an empty tree.
func (d *daemon) loadGeneration(id string) (generation.Manifest, error) {
	if id == "" {
		return generation.Manifest{Kind: generation.KindTree}, nil
	}
	gp, ok := d.cfg.Presigner.(GenerationPresigner)
	if !ok {
		return generation.Manifest{}, errors.New("the presigner cannot sign Generations")
	}
	data, err := d.presignedGet(id, "Generation", func(ctx context.Context) ([]string, error) {
		return gp.PresignGenerations(ctx, []string{id})
	})
	if err != nil {
		return generation.Manifest{}, err
	}
	m, err := generation.Decode(data)
	if err != nil {
		return generation.Manifest{}, err
	}
	if m.Kind != generation.KindTree {
		return generation.Manifest{}, fmt.Errorf("Generation %s is a %s, not a Volume tree", id, m.Kind)
	}
	return m, nil
}
