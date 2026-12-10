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

// resume picks up a target's migration after a restart: its token is
// registered again while it is valid, and its receive watched. (The
// source's comes with plan Task 16.)
func (s *Server) resume(rec *vmstate.Record) {
	id := rec.Ref.ID
	if r := rec.Receive; r != nil && r.Outcome == "" && s.cfg.Migration != nil {
		if _, token, err := migration.ParseEndpoint(r.Endpoint); err == nil && time.Now().Before(r.Expires) {
			s.cfg.Migration.Listener.Register(migration.HashToken(token), s.relayTarget(rec))
		}
		s.goBackground("watch-recv/"+id, func(ctx context.Context) { s.watchReceive(ctx, id) })
	}
}
