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

	machinev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/console"
)

// endSession ends machine id's console session, if it has one, with
// NotFound: the machine is deleted. The caller holds id's lock.
func (s *Server) endSession(id string) {
	s.execMu.Lock()
	defer s.execMu.Unlock()
	if cancel, ok := s.execs[id]; ok {
		cancel(status.Errorf(codes.NotFound, "machine %s was deleted", id))
	}
}

// Exec attaches to the machine's serial console: stdin goes to the guest,
// the guest's output comes back as stdout. The first message names the
// machine and is epoch-checked. One session per machine at a time; it
// follows the VM across power cycles and ends when the client closes its
// side, or with NotFound when the machine is deleted.
func (s *Server) Exec(stream grpc.BidiStreamingServer[machinev1alpha1.ExecRequest, machinev1alpha1.ExecResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return status.Error(codes.InvalidArgument, "the first Exec message must be start")
	}
	ref := start.GetRef()
	if err := checkRef(ref); err != nil {
		return err
	}
	id := ref.GetId()
	ctx, cancel := context.WithCancelCause(stream.Context())
	defer cancel(nil)
	// The session opens under the machine's lock, so a DeleteMachine either
	// comes first or sees it.
	unlock := s.lock(id)
	_, err = s.use(ref)
	var release func()
	if err == nil {
		var ok bool
		if release, ok = s.sessions.Acquire(id); ok {
			s.execMu.Lock()
			s.execs[id] = cancel
			s.execMu.Unlock()
		} else {
			err = failedPrecondition("machine %s already has a console session", id)
		}
	}
	unlock()
	if err != nil {
		return err
	}
	defer release()
	defer func() {
		s.execMu.Lock()
		delete(s.execs, id)
		s.execMu.Unlock()
	}()

	// Close ends the sessions too.
	defer context.AfterFunc(s.ctx, func() { cancel(nil) })()
	in := make(chan []byte)
	recvErr := make(chan error, 1)
	go func() {
		defer close(in)
		for {
			msg, err := stream.Recv()
			if err != nil {
				if !errors.Is(err, io.EOF) {
					recvErr <- err
				}
				return
			}
			if msg.GetStart() != nil {
				recvErr <- status.Error(codes.InvalidArgument, "start may only be the first Exec message")
				cancel(nil)
				return
			}
			select {
			case in <- msg.GetStdin():
			case <-ctx.Done():
				return
			}
		}
	}()
	err = console.Pump(ctx, filepath.Join(s.store.Dir(id), serialSocket), in, func(b []byte) error {
		return stream.Send(&machinev1alpha1.ExecResponse{Stdout: b})
	})
	select {
	case rerr := <-recvErr:
		return rerr
	default:
	}
	if errors.Is(err, context.Canceled) && stream.Context().Err() == nil {
		// DeleteMachine's cause, or nil for Close.
		if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
			return cause
		}
		return nil
	}
	return err
}
