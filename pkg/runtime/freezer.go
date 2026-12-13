// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
)

// freezerCheckTimeout bounds the freezer check.
const freezerCheckTimeout = 30 * time.Second

// checkFreezer checks that l can freeze this host's units, which live
// migration needs: a source relay freezes its VMM before Complete leaves
// (Decision 37). It starts a VMM without a VM (cloud-hypervisor waiting on
// an API socket in dir) in a unit of its own, freezes it, checks that it
// is frozen, thaws it, and kills it, whatever the outcome.
func checkFreezer(ctx context.Context, l launcher.Launcher, chBinary, dir string, sb *launcher.Sandbox) (err error) {
	ctx, cancel := context.WithTimeout(ctx, freezerCheckTimeout)
	defer cancel()
	sock := filepath.Join(dir, "freezer-check.sock")
	_ = os.Remove(sock)
	if err := l.Start(ctx, launcher.FreezerCheckID, launcher.Spec{Argv: []string{chBinary, "--api-socket", "path=" + sock}, Dir: dir, Stamp: dir, Sandbox: sb}); err != nil {
		return fmt.Errorf("starting a unit to freeze: %w", err)
	}
	defer func() {
		// Kill thaws a unit it finds frozen.
		kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), freezerCheckTimeout)
		defer cancel()
		if kerr := l.Kill(kctx, launcher.FreezerCheckID); kerr != nil && err == nil {
			err = fmt.Errorf("killing the unit it froze: %w", kerr)
		}
		_ = os.Remove(sock)
	}()
	if err := l.Freeze(ctx, launcher.FreezerCheckID); err != nil {
		_ = l.Thaw(ctx, launcher.FreezerCheckID)
		return fmt.Errorf("freezing a unit: %w", err)
	}
	st, err := l.Status(ctx, launcher.FreezerCheckID)
	switch {
	case err != nil:
		_ = l.Thaw(ctx, launcher.FreezerCheckID)
		return fmt.Errorf("the frozen unit's state: %w", err)
	case st.State != launcher.Running:
		return fmt.Errorf("the unit to freeze is %v, not running", st.State)
	case !st.Frozen:
		return errors.New("the unit is not frozen after Freeze")
	}
	if err := l.Thaw(ctx, launcher.FreezerCheckID); err != nil {
		return fmt.Errorf("thawing the frozen unit: %w", err)
	}
	switch st, err := l.Status(ctx, launcher.FreezerCheckID); {
	case err != nil:
		return fmt.Errorf("the thawed unit's state: %w", err)
	case st.Frozen:
		return errors.New("the unit is still frozen after Thaw")
	}
	return nil
}

// freezerRetry is how often a failed freezer check is retried.
var freezerRetry = 30 * time.Second

// setNoFreezer records why the freezer does not work; "" once it does.
func (s *Server) setNoFreezer(why string) {
	s.freezerMu.Lock()
	defer s.freezerMu.Unlock()
	s.noFreezer = why
}

// freezerProblem is why the freezer does not work, or "".
func (s *Server) freezerProblem() string {
	s.freezerMu.Lock()
	defer s.freezerMu.Unlock()
	return s.noFreezer
}

// retryFreezer runs the freezer check every freezerRetry until it
// succeeds: then live migration is advertised and allowed. A host whose
// freezer came up late (a manager started after the daemon) needs no
// restart.
func (s *Server) retryFreezer(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(freezerRetry):
		}
		if err := checkFreezer(ctx, s.cfg.Launcher, s.cfg.CloudHypervisor, s.cfg.StateDir, s.vmmSandbox()); err != nil {
			if ctx.Err() == nil {
				s.setNoFreezer(err.Error())
				s.log.Debug("the freezer check failed again", "error", err)
			}
			continue
		}
		s.setNoFreezer("")
		s.log.Info("the cgroup freezer works now: live migration is available (live-migration is advertised \"true\")")
		return
	}
}
