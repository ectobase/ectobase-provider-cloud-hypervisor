// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"time"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/migration"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
)

// withdrawReceive unregisters rec's token.
func (s *Server) withdrawReceive(rec *vmstate.Record) {
	if rec.Receive == nil || s.cfg.Migration == nil {
		return
	}
	if _, token, err := migration.ParseEndpoint(rec.Receive.Endpoint); err == nil {
		s.cfg.Migration.Listener.Unregister(migration.HashToken(token))
	}
}

// resume picks up a machine's migration after a restart. A source's is
// resolved by its VMM, never assumed: the relay died with the old
// process, so the watch asks the VMM whether it still migrates (and
// cancels what nothing relays), then reads the outcome from its event
// monitor, its API and its unit (sendOutcome). A target's token is
// registered again while it is valid, and its receive watched.
func (s *Server) resume(rec *vmstate.Record) {
	id := rec.Ref.ID
	if m := rec.Migration; m != nil && m.Phase == phaseRunning {
		s.goBackground("send/"+id, func(ctx context.Context) { s.watchSend(ctx, id, true) })
	}
	if r := rec.Receive; r != nil && r.Outcome == "" && s.cfg.Migration != nil {
		if _, token, err := migration.ParseEndpoint(r.Endpoint); err == nil && time.Now().Before(r.Expires) {
			s.cfg.Migration.Listener.Register(migration.HashToken(token), s.relayTarget(rec))
		}
		s.goBackground("watch-recv/"+id, func(ctx context.Context) { s.watchReceive(ctx, id) })
	}
}
