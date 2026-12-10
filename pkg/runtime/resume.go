// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import "github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"

// resume picks up a machine's migration after a restart. Nothing yet:
// live migration comes with plan Tasks 15 and 16.
func (s *Server) resume(*vmstate.Record) {}

// withdrawReceive unregisters a migration target's token (plan Task 15).
func (s *Server) withdrawReceive(*vmstate.Record) {}
