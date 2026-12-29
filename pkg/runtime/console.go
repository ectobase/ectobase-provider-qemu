// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"io"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/console"
	"github.com/ectobase/ectobase/eri/eristatus"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

type session struct {
	cancel  context.CancelCauseFunc
	stopped chan struct{}
	reason  error
}

// Stop input before handing off the console. The old handler waits for
// the same lock before returning its final status. Until the replacement
// succeeds it can only report an interrupted connection.
func (r *record) stopConsole() *session {
	c := r.session
	if c != nil {
		c.cancel(status.Error(codes.Unavailable, "console interrupted"))
		<-c.stopped
		r.session = nil
	}
	return c
}

type consoleStream = grpc.BidiStreamingServer[machine.ConsoleRequest, machine.ConsoleResponse]

func (s *server) Console(stream consoleStream) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	ref := first.GetStart().GetRef()
	if ref == nil {
		return status.Error(codes.InvalidArgument, "start with a machine reference")
	}

	r, unlock, err := s.lockActive(stream.Context(), ref)
	if err != nil {
		if eristatus.Reason(err) == eristatus.ReasonModeConflict {
			return status.Error(codes.FailedPrecondition, "migration target has no console")
		}
		return err
	}
	old := r.stopConsole()
	if err := s.serialIdle(stream.Context(), r); err != nil {
		unlock()
		return err
	}
	if err := stream.SendHeader(nil); err != nil {
		unlock()
		return err
	}
	if old != nil {
		old.reason = eristatus.ConsoleTakenOver("another session opened")
	}
	ctx, cancel := context.WithCancelCause(stream.Context())
	defer cancel(nil)
	c := &session{cancel: cancel, stopped: make(chan struct{})}
	r.session = c
	unlock()

	err = c.run(ctx, stream, s.guestSocket(ref.Id, "serial.sock"))
	close(c.stopped)
	release, lockErr := s.lock(context.Background(), ref.MachineId)
	if lockErr != nil {
		return lockErr
	}
	defer release()
	if r.session == c {
		r.session = nil
	}
	if c.reason != nil {
		return c.reason
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

func (c *session) run(ctx context.Context, stream consoleStream, path string) error {
	in := make(chan []byte)
	go func() {
		defer close(in)
		for {
			msg, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				c.cancel(err)
				return
			}
			if _, ok := msg.GetInput().(*machine.ConsoleRequest_Stdin); !ok {
				c.cancel(status.Error(codes.InvalidArgument, "expected console input after start"))
				return
			}
			select {
			case in <- msg.GetStdin():
			case <-ctx.Done():
				return
			}
		}
	}()
	// Output is bounded. A stalled gRPC reader must not block the guest.
	out := console.NewOutput()
	go func() {
		for {
			data := out.Next(ctx)
			if data == nil {
				return
			}
			if err := stream.Send(&machine.ConsoleResponse{Stdout: data}); err != nil {
				c.cancel(err)
				return
			}
		}
	}()
	return pump(ctx, path, in, out)
}
