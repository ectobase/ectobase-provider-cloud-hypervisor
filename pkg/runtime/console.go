// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"io"
	"path/filepath"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/console"
)

// consoleSession is the open console session of a machine.
type consoleSession struct {
	ref *machinev1alpha1.MachineRef
	// pace is the pace of its VM.
	pace *console.Pace
	// end ends it with an error. stopped is closed once nothing of it reaches
	// the VMM any more.
	end     context.CancelCauseFunc
	stopped chan struct{}
}

// endConsole ends machine id's console session, if it has one, with err. When
// it returns, no input of the session reaches the VMM. mu is held.
func (s *Server) endConsole(id string, err error) {
	if c := s.consoles[id]; c != nil {
		c.end(err)
		<-c.stopped
		delete(s.consoles, id)
	}
}

// endStaleConsoles ends the console sessions of subj's holders that may no
// longer act: one that was deleted (NotFound), or whose epoch is over
// (STALE_EPOCH). mu is held.
func (s *Server) endStaleConsoles(subj string) {
	for id, c := range s.consoles {
		if c.ref.GetMachineId() != subj {
			continue
		}
		if err := s.tracker.Use(subj, id, c.ref.GetEpoch()); err != nil {
			s.endConsole(id, err)
		}
	}
}

// migratedAway is why a machine whose migration SUCCEEDED has no console.
func migratedAway(id string) error {
	return eristatus.StaleEpoch("machine %s migrated away", id)
}

// openConsole opens a console session of the machine ref names, which takes
// over from the one before. The session ends with ctx, or through its end.
func (s *Server) openConsole(ctx context.Context, ref *machinev1alpha1.MachineRef) (context.Context, *consoleSession, error) {
	if err := checkRef(ref); err != nil {
		return nil, nil, err
	}
	id := ref.GetId()
	// Under the machine's lock, so that the end of a migration (applySend)
	// comes first or sees the session.
	defer s.lock(id)()
	rec, err := s.use(ref)
	switch {
	case err != nil:
		return nil, nil, err
	case rec.Mode == subject.MigrationTarget:
		return nil, nil, failedPrecondition("machine %s is a migration target that was not promoted", id)
	case rec.Migration != nil && rec.Migration.Phase == phaseSucceeded:
		return nil, nil, migratedAway(id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Once more, now that withSubject cannot end the epoch before the session
	// is known.
	if err := s.tracker.Use(ref.GetMachineId(), id, ref.GetEpoch()); err != nil {
		return nil, nil, err
	}
	s.endConsole(id, eristatus.ConsoleTakenOver("machine %s has a newer console session", id))
	ctx, end := context.WithCancelCause(ctx)
	if s.paces[id] == nil {
		s.paces[id] = &console.Pace{}
	}
	c := &consoleSession{ref: ref, pace: s.paces[id], end: end, stopped: make(chan struct{})}
	s.consoles[id] = c
	return ctx, c, nil
}

// Console is a session on the machine's serial console: stdin goes to the
// guest, the guest's output comes back as stdout. The first message names the
// machine. The headers say that the session is open. A machine has one session:
// a new one takes over. It follows the VM across power cycles, and ends with
// the caller's side, the machine or its epoch.
func (s *Server) Console(stream grpc.BidiStreamingServer[machinev1alpha1.ConsoleRequest, machinev1alpha1.ConsoleResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return status.Error(codes.InvalidArgument, "the first Console message must be start")
	}
	ctx, c, err := s.openConsole(stream.Context(), start.GetRef())
	if err != nil {
		return err
	}
	err = s.serveConsole(ctx, c, stream)
	close(c.stopped)
	s.mu.Lock()
	if id := c.ref.GetId(); s.consoles[id] == c {
		delete(s.consoles, id)
	}
	s.mu.Unlock()
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	c.end(nil)
	return err
}

// serveConsole carries the session c until ctx ends or the caller closes its
// side. No input reaches the VMM after it returned.
func (s *Server) serveConsole(ctx context.Context, c *consoleSession, stream grpc.BidiStreamingServer[machinev1alpha1.ConsoleRequest, machinev1alpha1.ConsoleResponse]) error {
	if err := stream.SendHeader(nil); err != nil {
		return err
	}
	in := make(chan []byte)
	go func() {
		defer close(in)
		for {
			msg, err := stream.Recv()
			switch {
			case errors.Is(err, io.EOF):
				return
			case err == nil && msg.GetStart() != nil:
				err = status.Error(codes.InvalidArgument, "start may only be the first Console message")
			}
			if err != nil {
				c.end(err)
				return
			}
			select {
			case in <- msg.GetStdin():
			case <-ctx.Done():
				return
			}
		}
	}()
	// A caller that does not read blocks Send, and only that: the end of the
	// call unblocks it.
	out := console.NewOutput()
	go func() {
		for {
			b := out.Next(stream.Context())
			if b == nil || stream.Send(&machinev1alpha1.ConsoleResponse{Stdout: b}) != nil {
				return
			}
		}
	}()
	return console.Pump(ctx, filepath.Join(s.store.Dir(c.ref.GetId()), serialSocket), c.pace, in, out.Add)
}
