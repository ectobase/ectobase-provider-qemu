// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package integration_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

// Inspect the actual VMM independently of the provider's state files.
type query func(command string, args map[string]any, out any)

func (h *host) inspect(t *testing.T, id string, f func(query)) {
	t.Helper()
	h.inspectWithFile(t, id, nil, f)
}

func (h *host) inspectWithFile(t *testing.T, id string, file *os.File, f func(query)) {
	t.Helper()
	c, err := net.DialTimeout("unix", h.dir+"/state/vm/"+id+"/qmp.sock", 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	dec, enc := json.NewDecoder(c), json.NewEncoder(c)
	var greeting map[string]any
	if err := dec.Decode(&greeting); err != nil || greeting["QMP"] == nil {
		t.Fatalf("greeting: %v", err)
	}
	call := func(command string, args map[string]any, out any) {
		t.Helper()
		if args == nil {
			args = map[string]any{}
		}
		request := map[string]any{"execute": command, "arguments": args}
		if command == "getfd" {
			data, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := c.(*net.UnixConn).WriteMsgUnix(append(data, '\n'), unix.UnixRights(int(file.Fd())), nil); err != nil {
				t.Fatal(err)
			}
		} else if err := enc.Encode(request); err != nil {
			t.Fatal(err)
		}
		for {
			msg := map[string]json.RawMessage{}
			if err := dec.Decode(&msg); err != nil {
				t.Fatal(err)
			}
			if msg["event"] != nil {
				continue
			}
			if msg["return"] == nil {
				t.Fatalf("%s: %s", command, msg["error"])
			}
			if out != nil {
				if err := json.Unmarshal(msg["return"], out); err != nil {
					t.Fatal(err)
				}
			}
			return
		}
	}
	call("qmp_capabilities", nil, nil)
	f(call)
}

func (h *host) disks(t *testing.T, id string) map[string]string {
	t.Helper()
	out := map[string]string{}
	h.inspect(t, id, func(q query) {
		var disks []struct{ Qdev string }
		q("query-block", nil, &disks)
		for _, disk := range disks {
			dev := strings.TrimSuffix(disk.Qdev, "/virtio-backend")
			name, ok := strings.CutPrefix(dev, "/machine/peripheral/disk-")
			if !ok {
				continue
			}
			var serial string
			q("qom-get", map[string]any{"path": dev, "property": "serial"}, &serial)
			out[name] = serial
		}
	})
	return out
}

// Create the footprint of a plug that the provider never recorded. Use
// QEMU's public control socket without altering any provider state.
func (h *host) plugUnrecorded(t *testing.T, id string, v *machine.Volume) {
	t.Helper()
	h.inspect(t, id, func(q query) {
		digest := sha256.Sum256([]byte(v.Name))
		node := fmt.Sprintf("volume-%x", digest[:12])
		q("blockdev-add", map[string]any{"driver": "raw", "node-name": node, "file": map[string]any{"driver": "file", "filename": v.Device.GetBlockPath()}}, nil)
		q("device_add", map[string]any{"driver": "virtio-blk-pci", "id": "disk-" + v.Name, "bus": "port1", "drive": node, "serial": v.Serial}, nil)
	})
}
