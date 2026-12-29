// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"io"
	"net"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/console"
)

// The socket goes away on power off. Preserve a bounded amount of input
// until it comes back. Output is drained even when the caller stops reading.
func pump(ctx context.Context, path string, in <-chan []byte, out *console.Output) error {
	var pending []byte
	var d net.Dialer
	for {
		c, err := d.DialContext(ctx, "unix", path)
		if err != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case data, ok := <-in:
				if !ok {
					return nil
				}
				pending = append(pending, data[:min(len(data), (64<<10)-len(pending))]...)
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		done, err := transfer(ctx, c.(*net.UnixConn), pending, in, out)
		if done {
			return err
		}
		pending = nil
	}
}

func transfer(ctx context.Context, c *net.UnixConn, pending []byte, in <-chan []byte, out *console.Output) (bool, error) {
	defer func() { _ = c.Close() }()
	// A full default socket buffer can take tens of seconds for a UART to
	// consume. Keep writes small so a takeover can drain the previous input.
	if err := c.SetWriteBuffer(4096); err != nil {
		return true, err
	}
	defer context.AfterFunc(ctx, func() { _ = c.SetWriteDeadline(time.Now()) })()
	eof := make(chan struct{})
	go func() {
		defer close(eof)
		buf := make([]byte, 4096)
		for {
			n, err := c.Read(buf)
			if n > 0 {
				out.Add(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	defer func() {
		_ = c.CloseWrite()
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		<-eof
	}()
	for {
		if len(pending) > 0 {
			if _, err := c.Write(pending); err != nil {
				return false, nil
			}
		}
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-eof:
			return false, nil
		case data, ok := <-in:
			if !ok {
				return true, nil
			}
			pending = data
		}
	}
}

// QEMU serves a single serial client at a time. An EOF on a new,
// half-closed connection proves the previous client has been consumed,
// even if a provider restart lost the old socket. A timeout proves nothing.
func (s *server) serialIdle(ctx context.Context, r *record) error {
	if r.Spec.Power == machine.Power_POWER_OFF && !r.Stopping {
		return nil
	}
	st, err := s.unit(ctx, r.Ref.Id)
	if err != nil {
		return err
	}
	if st.State != launcher.Running {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", s.guestSocket(r.Ref.Id, "serial.sock"))
	if err != nil {
		return status.Error(codes.Unavailable, "cannot check serial connection")
	}
	defer func() { _ = c.Close() }()
	deadline, _ := ctx.Deadline()
	if c.SetDeadline(deadline) != nil || c.(*net.UnixConn).CloseWrite() != nil {
		return status.Error(codes.Unavailable, "cannot check serial connection")
	}
	if _, err := io.Copy(io.Discard, c); err != nil {
		return status.Error(codes.Unavailable, "serial input has not drained")
	}
	return nil
}
