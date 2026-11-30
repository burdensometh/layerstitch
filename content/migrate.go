package content

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"layerstitch/internal/fsx"
	"layerstitch/oci"
)

// MigrationItem records one legacy object examined by a migration pass.
type MigrationItem struct {
	Digest     oci.Digest `json:"digest"`
	State      string     `json:"state"`
	Bytes      int64      `json:"bytes"`
	FromLayout string     `json:"fromLayout,omitempty"`
	ToLayout   string     `json:"toLayout,omitempty"`
}

// MigrationReport is the resumable, idempotent receipt of a migration pass.
type MigrationReport struct {
	DryRun bool `json:"dryRun"`
	// Examined counts legacy objects still present in the flat directory.
	Examined int `json:"examined"`
	// Planned counts objects a dry run would move.
	Planned int `json:"planned"`
	// Moved counts originals deleted in this pass after a verified shard
	// replica existed (whether this pass published it or an interrupted
	// earlier run did).
	Moved int `json:"moved"`
	// Verified counts replicas re-verified because they already existed.
	Verified int `json:"verified"`
	// LegacyLeft counts originals still on disk when the pass ends.
	LegacyLeft int             `json:"legacyLeft"`
	Items      []MigrationItem `json:"items"`
}

const (
	statePlanned = "planned"
	stateMoved   = "moved"
)

// Migrate moves legacy v1 flat objects into the v2 sharded store. The v1
// directory itself is the resume queue: an object remains there until a verified
// v2 replica has been published and the original is removed, so reopening after
// an interruption simply retries the remaining entries.
//
// The v1 original stays readable until the v2 replica has passed full size and
// digest verification, fsync and directory publication. Repeated runs create no
// additional logical objects: an already published replica is re-verified and
// the leftover original is removed rather than copied again.
func (s Store) Migrate(ctx context.Context, dryRun bool) (MigrationReport, error) {
	report := MigrationReport{DryRun: dryRun, Items: []MigrationItem{}}
	entries, err := os.ReadDir(filepath.Join(s.Base, legacyDir))
	if err != nil {
		return report, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		report.Examined++
		digest := oci.Digest("sha256:" + name)
		if !digest.Valid() {
			return report, fmt.Errorf("%w: unexpected legacy entry %q", oci.ErrInvalid, name)
		}
		legacy := filepath.Join(s.Base, legacyDir, name)
		info, err := os.Lstat(legacy)
		if err != nil {
			return report, err
		}
		if !info.Mode().IsRegular() {
			return report, fmt.Errorf("%w: unexpected legacy entry %q", oci.ErrInvalid, name)
		}
		desc := oci.Descriptor{MediaType: "application/octet-stream", Digest: digest, Size: info.Size()}
		target, err := s.shardPath(digest)
		if err != nil {
			return report, err
		}
		preexisting := false
		if _, err := os.Lstat(target); err == nil {
			// A previous run already published the replica. Re-verify it before
			// touching the original; an unverified replica cannot replace it.
			if err := s.verifyOne(ctx, target, desc); err != nil {
				return report, fmt.Errorf("%w: existing sharded replica failed verification; legacy original retained for %s: %v", oci.ErrInvalid, digest, err)
			}
			preexisting = true
			report.Verified++
		} else if !errors.Is(err, fs.ErrNotExist) {
			return report, err
		}

		if dryRun {
			report.Planned++
			report.LegacyLeft++
			report.Items = append(report.Items, MigrationItem{Digest: digest, State: statePlanned, Bytes: info.Size(), FromLayout: LayoutV1, ToLayout: LayoutV2})
			continue
		}
		if !preexisting {
			if err := s.publishShardReplica(ctx, desc, legacy, target); err != nil {
				return report, err
			}
			// The replica is now a durable, verified object while the original
			// is still readable. An interruption here leaves both copies; the
			// next run re-verifies the replica and finishes the removal.
			if s.BeforeMove != nil {
				if err := s.BeforeMove(digest); err != nil {
					return report, err
				}
			}
		}
		if err := s.deleteLegacyOriginal(ctx, desc, legacy, target); err != nil {
			return report, err
		}
		report.Moved++
		report.Items = append(report.Items, MigrationItem{Digest: digest, State: stateMoved, Bytes: info.Size(), FromLayout: LayoutV1, ToLayout: LayoutV2})
	}
	return report, nil
}

// verifyOne re-verifies one physical file against the descriptor.
func (s Store) verifyOne(ctx context.Context, path string, desc oci.Descriptor) error {
	file, err := openAt(path, desc)
	if err != nil {
		return err
	}
	return errors.Join(copyVerified(ctx, io.Discard, file, desc), file.Close())
}

// publishShardReplica copies the verified legacy original into a staged file and
// atomically renames it to the shard target. The original is never opened for
// writing and remains readable throughout.
func (s Store) publishShardReplica(ctx context.Context, desc oci.Descriptor, legacy, target string) error {
	if err := fsx.EnsureDirectory(filepath.Dir(target), 0700); err != nil {
		return err
	}
	stage, err := os.CreateTemp(filepath.Join(s.Base, stagingDir), "move-")
	if err != nil {
		return err
	}
	stageName := stage.Name()
	defer os.Remove(stageName)
	source, err := os.Open(legacy)
	if err != nil {
		stage.Close()
		return err
	}
	if err := copyVerified(ctx, stage, source, desc); err != nil {
		stage.Close()
		source.Close()
		return err
	}
	if err := source.Close(); err != nil {
		stage.Close()
		return err
	}
	if err := stage.Sync(); err != nil {
		stage.Close()
		return err
	}
	if err := stage.Close(); err != nil {
		return err
	}
	if _, err := os.Lstat(target); err == nil {
		return fmt.Errorf("%w: sharded replica appeared during migration of %s", oci.ErrInvalid, desc.Digest)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Rename(stageName, target); err != nil {
		return err
	}
	return fsx.SyncDir(filepath.Dir(target))
}

// deleteLegacyOriginal removes the v1 original after confirming the shard
// replica still verifies. The verification immediately before deletion is what
// guarantees an unverified replica can never replace the readable original.
func (s Store) deleteLegacyOriginal(ctx context.Context, desc oci.Descriptor, legacy, target string) error {
	if err := s.verifyOne(ctx, target, desc); err != nil {
		return err
	}
	info, err := os.Lstat(legacy)
	if errors.Is(err, fs.ErrNotExist) {
		// An earlier run already deleted the original; nothing left to do.
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != desc.Size {
		return fmt.Errorf("legacy original changed before migration removal: %s", desc.Digest)
	}
	if err := os.Remove(legacy); err != nil {
		return err
	}
	return fsx.SyncDir(filepath.Dir(legacy))
}
