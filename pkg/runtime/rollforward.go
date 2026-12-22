// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// RollForward is the operator's resolution of a source migration stuck
// after Complete (complete-forwarded without complete-acked) whose target
// received the guest (paused): the operator checked that the target's event
// monitor has migration-receive-finished. It records complete-acked in the
// source's VM directory under stateDir, as the relay would have on the
// target's OK, and the daemon (running or started later) then reports the
// migration SUCCEEDED. The source VMM stays frozen until DeleteMachine
// kills it. A migration already acknowledged or SUCCEEDED is left as it
// is; one whose Complete was never forwarded is refused: it ends by itself.
//
// Never roll forward without migration-receive-finished on the target: a
// target that did not receive the guest holds no copy that a Promote could
// resume.
func RollForward(stateDir, id string) error {
	if !vmstate.ValidID(id) {
		return fmt.Errorf("%q is not a machine id", id)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "node.json")); err != nil {
		return fmt.Errorf("%s is not a state directory: %w", stateDir, err)
	}
	store, err := vmstate.Open(stateDir)
	if err != nil {
		return err
	}
	rec, err := store.Load(id)
	if err != nil {
		return fmt.Errorf("machine %s: %w", id, err)
	}
	m := rec.Migration
	switch {
	case m == nil:
		return fmt.Errorf("machine %s has no migration", id)
	case m.Phase == phaseSucceeded:
		return nil
	case m.Phase != phaseRunning:
		return fmt.Errorf("machine %s's migration is %s, not running", id, m.Phase)
	}
	dir := store.Dir(id)
	has := func(name string) (bool, error) {
		_, err := os.Stat(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	switch acked, err := has(migration.AckedFile); {
	case err != nil:
		return err
	case acked:
		return nil
	}
	switch forwarded, err := has(migration.ForwardedFile); {
	case err != nil:
		return err
	case !forwarded:
		return fmt.Errorf("machine %s's migration never forwarded Complete: the target cannot run the guest, and the migration ends by itself", id)
	}
	return vmstate.WriteFileAtomic(filepath.Join(dir, migration.AckedFile),
		[]byte(time.Now().UTC().Format(time.RFC3339Nano)+" rolled forward by the operator\n"))
}
