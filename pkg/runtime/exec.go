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

// Exec attaches to the machine's serial console: stdin goes to the guest,
// the guest's output comes back as stdout. The first message names the
// machine and is epoch-checked. One session per machine at a time; it
// follows the VM across power cycles and ends when the client closes its
// side.
func (s *Server) Exec(stream grpc.BidiStreamingServer[machinev1alpha1.ExecRequest, machinev1alpha1.ExecResponse]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return status.Error(codes.InvalidArgument, "the first Exec message must be start")
	}
	unlock := s.lock(start.GetRef().GetId())
	rec, err := s.use(start.GetRef())
	unlock()
	if err != nil {
		return err
	}
	release, ok := s.sessions.Acquire(rec.Ref.ID)
	if !ok {
		return failedPrecondition("machine %s already has a console session", rec.Ref.ID)
	}
	defer release()

	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	// Close ends the sessions too.
	defer context.AfterFunc(s.ctx, cancel)()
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
				cancel()
				return
			}
			select {
			case in <- msg.GetStdin():
			case <-ctx.Done():
				return
			}
		}
	}()
	err = console.Pump(ctx, filepath.Join(s.store.Dir(rec.Ref.ID), serialSocket), in, func(b []byte) error {
		return stream.Send(&machinev1alpha1.ExecResponse{Stdout: b})
	})
	select {
	case rerr := <-recvErr:
		return rerr
	default:
	}
	if errors.Is(err, context.Canceled) && stream.Context().Err() == nil {
		return nil
	}
	return err
}
