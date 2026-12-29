// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// One in-band command is outstanding at a time. QMP can interleave events
// with any reply, including the RESUME event before cont returns.
type monitor struct {
	conn net.Conn
	in   *json.Decoder
}

func connect(ctx context.Context, path string) (*monitor, error) {
	var d net.Dialer
	for {
		c, err := d.DialContext(ctx, "unix", path)
		if err == nil {
			m := &monitor{conn: c, in: json.NewDecoder(c)}
			if deadline, ok := ctx.Deadline(); ok {
				_ = c.SetDeadline(deadline)
			}
			var hello struct{ QMP json.RawMessage }
			if err = m.in.Decode(&hello); err == nil && hello.QMP != nil {
				if err = m.execute("qmp_capabilities", nil, nil); err == nil {
					return m, nil
				}
			}
			m.close()
			return nil, errors.New("QMP handshake failed")
		}
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (m *monitor) close() { _ = m.conn.Close() }

func (m *monitor) execute(command string, args map[string]any, result any) error {
	msg := map[string]any{"execute": command}
	if args != nil {
		msg["arguments"] = args
	}
	if err := json.NewEncoder(m.conn).Encode(msg); err != nil {
		return err
	}
	return m.reply(command, result)
}

func (m *monitor) sendFile(command string, args map[string]any, f *os.File) error {
	payload, err := json.Marshal(map[string]any{"execute": command, "arguments": args})
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	n, _, err := m.conn.(*net.UnixConn).WriteMsgUnix(payload, unix.UnixRights(int(f.Fd())), nil)
	runtime.KeepAlive(f)
	if err != nil {
		return err
	}
	if n != len(payload) {
		return io.ErrShortWrite
	}
	return m.reply(command, nil)
}

type commandError struct{ command, class string }

func (e *commandError) Error() string { return e.command + ": " + e.class }

func (m *monitor) reply(command string, result any) error {
	for {
		var reply struct {
			Event  string
			Return json.RawMessage
			Error  *struct{ Class string }
		}
		if err := m.in.Decode(&reply); err != nil {
			return err
		}
		if reply.Event != "" {
			continue
		}
		if reply.Error != nil {
			return &commandError{command, reply.Error.Class}
		}
		if reply.Return == nil {
			return fmt.Errorf("%s: missing QMP reply", command)
		}
		if result != nil {
			return json.Unmarshal(reply.Return, result)
		}
		return nil
	}
}

func (m *monitor) state() (string, error) {
	var resp struct{ Status string }
	err := m.execute("query-status", nil, &resp)
	return resp.Status, err
}

func (m *monitor) peripherals() (map[string]bool, error) {
	var children []struct{ Name string }
	if err := m.execute("qom-list", map[string]any{"path": "/machine/peripheral"}, &children); err != nil {
		return nil, status.Errorf(codes.Unavailable, "inspect guest devices: %v", err)
	}
	names := make(map[string]bool)
	for _, child := range children {
		names[child.Name] = true
	}
	return names, nil
}
