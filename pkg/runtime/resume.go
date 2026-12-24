// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"time"

	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// withdrawReceive unroutes rec's token.
func (s *Server) withdrawReceive(rec *vmstate.Record) {
	if rec.Receive == nil || s.cfg.Migration == nil {
		return
	}
	if _, token, err := migration.ParseEndpoint(rec.Receive.Endpoint); err == nil {
		s.cfg.Migration.Listener.Unregister(migration.HashToken(token))
	}
}

// resume picks up a machine's migration after a restart. Its relay unit
// outlived the old process and carries on. A source's outcome is watched
// (sendOutcome), and a guest that a failed send left standing still is taken
// out of it (standstill.go). A target that received the guest only has its receive
// reconciled with its VMM: it stays paused, and one whose VMM ended is
// recorded Lost; nothing resumes it. A target's token is routed again only
// while it is unclaimed, unexpired and its relay runs, and its receive is
// watched.
func (s *Server) resume(ctx context.Context, rec *vmstate.Record) {
	id := rec.Ref.ID
	if m := rec.Migration; m != nil && m.Phase == phaseRunning {
		s.goBackground("send/"+id, func(ctx context.Context) { s.watchSend(ctx, id) })
	}
	if rec.Standstill != nil {
		s.startUnstick(id)
	}
	if s.awaitingPromote(rec) {
		if st, err := s.cfg.Launcher.Status(ctx, id); err == nil && st.State != launcher.Running {
			s.log.Warn("a received migration target lost its guest: its VMM ended before the Promote", "id", id, "attempt", rec.Receive.AttemptID, "exit", exitString(st))
			if err := s.recordLost(rec); err != nil {
				s.log.Warn("recording a lost received target", "id", id, "error", err)
			}
		}
	}
	r := rec.Receive
	if r == nil || r.Outcome != "" || s.cfg.Migration == nil || rec.Mode != subject.MigrationTarget {
		return
	}
	if !s.claimed(rec) {
		_, token, err := migration.ParseEndpoint(r.Endpoint)
		relay, serr := s.cfg.Launcher.Status(ctx, launcher.RelayID(id))
		if err == nil && serr == nil && relay.State == launcher.Running && time.Now().Before(r.Expires) {
			s.cfg.Migration.Listener.Register(migration.HashToken(token), s.route(rec))
		}
	} else if err := s.store.Save(rec); err != nil {
		s.log.Warn("saving a claim", "id", id, "error", err)
	}
	endpoint := r.Endpoint
	s.goBackground("watch-recv/"+id, func(ctx context.Context) { s.watchReceive(ctx, id, endpoint) })
}
