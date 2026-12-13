// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// lockFile is the state directory's lock: one daemon per state directory.
const lockFile = "lock"

// lockStateDir takes the state directory's lock (flock), which the daemon
// holds until Close. A second daemon on the same directory is refused.
func lockStateDir(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("the state directory %s is in use by another daemon", dir)
		}
		return nil, fmt.Errorf("locking the state directory %s: %w", dir, err)
	}
	return f, nil
}

// checkStateOwned refuses a state directory without node.json while units
// of this launcher (its prefix, in its slice) run: it is not the state of
// those units (a changed --state-dir, one emptied, or a mount missing),
// and adopting it would kill them. A state directory without node.json and
// without units is new: node.json is written, so it is known from then on.
func checkStateOwned(ctx context.Context, store *vmstate.Store, l launcher.Launcher) error {
	ok, err := store.HasSubjects()
	if err != nil || ok {
		return err
	}
	units, err := l.List(ctx)
	if err != nil {
		return err
	}
	var found []string
	for _, u := range units {
		if u.ID != launcher.FreezerCheckID {
			found = append(found, u.ID)
		}
	}
	if len(found) > 0 {
		return fmt.Errorf("the state directory %s has no node.json, but %d units of this unit prefix and slice exist (%v): "+
			"it is not their state directory (changed, emptied or not mounted?); refusing to start, so that none of them is killed",
			store.Root(), len(found), found)
	}
	return store.SaveSubjects(map[string]subject.SubjectState{})
}
