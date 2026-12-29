// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/tapdev"
	"github.com/ectobase/ectobase-provider-qemu/internal/stagedtap"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

type networkDevice struct{ *machine.Interface }

func (d networkDevice) key() string { return "nic-" + d.GetName() }

// Names and MACs can be reused. Bind the QEMU backend to the attachment
// that owns the queues, or to the staged TAP for callers without IDs.
func (d networkDevice) backend() string {
	identity := "id:" + d.AttachmentId
	if d.AttachmentId == "" {
		identity = "tap:" + d.GetDevice().GetTap().GetName()
	}
	digest := sha256.Sum256(fmt.Appendf(nil, "%q %q", d.Name, identity))
	return fmt.Sprintf("net-%x", digest[:12])
}

func (d networkDevice) confirm(m *monitor) error {
	mac, _ := net.ParseMAC(d.GetMac())
	if err := m.checkProperty(d, "mac", mac.String()); err != nil {
		return err
	}
	return m.checkProperty(d, "netdev", d.backend())
}

func (d networkDevice) addTo(spec *machine.MachineSpec) {
	spec.Interfaces = append(slices.Clone(spec.Interfaces), d.Interface)
}

func (d networkDevice) removeFrom(spec *machine.MachineSpec) {
	spec.Interfaces = slices.DeleteFunc(slices.Clone(spec.Interfaces), func(n *machine.Interface) bool { return n.Name == d.Name })
}

// The network plugin owns the TAP. Check that the selected link exists
// before and after opening its queues. QEMU gets descriptors, never a
// device name, a helper script or permission to create a network.
func (d networkDevice) plug(_ context.Context, m *monitor, port int) error {
	n := d.Interface
	tap := n.Device.GetTap()
	link, err := net.InterfaceByName(tap.Name)
	if err != nil {
		return status.Error(codes.Unavailable, "staged TAP is missing")
	}
	queues := max(1, int(tap.Queues))
	files, err := stagedtap.Open(tap.Name, queues)
	if err != nil {
		return status.Errorf(codes.Unavailable, "cannot open TAP queues: %v", err)
	}
	defer tapdev.Close(files)
	again, err := net.InterfaceByName(tap.Name)
	if err != nil || again.Index != link.Index {
		return status.Error(codes.Unavailable, "TAP changed while opening queues")
	}
	var names []string
	for i, f := range files {
		name := fmt.Sprintf("tap%d", i)
		if err := m.sendFile("getfd", map[string]any{"fdname": name}, f); err != nil {
			return status.Errorf(codes.Unavailable, "pass TAP queue: %v", err)
		}
		names = append(names, name)
	}
	backend := d.backend()
	if err := m.execute("netdev_add", map[string]any{"type": "tap", "id": backend, "fds": strings.Join(names, ":"), "vhost": false}, nil); err != nil {
		return status.Errorf(codes.Unavailable, "add TAP backend: %v", err)
	}
	dev := map[string]any{"driver": "virtio-net-pci", "id": d.key(), "bus": "port" + strconv.Itoa(port), "netdev": backend}
	if queues > 1 {
		dev["mq"] = true
		dev["vectors"] = 2*queues + 2
	}
	if n.Mtu != 0 {
		dev["host_mtu"] = n.Mtu
	}
	if n.Mac != "" {
		mac, _ := net.ParseMAC(n.Mac)
		dev["mac"] = mac.String()
	}
	if err := m.execute("device_add", dev, nil); err != nil {
		return status.Errorf(codes.Unavailable, "attach NIC: %v", err)
	}
	return nil
}

func (d networkDevice) release(m *monitor, _ int) error {
	n := d.Interface
	err := m.execute("netdev_del", map[string]any{"id": d.backend()}, nil)
	if err == nil {
		return nil
	}
	if e, ok := err.(*commandError); !ok || e.class != "DeviceNotFound" {
		return status.Errorf(codes.Unavailable, "release TAP backend: %v", err)
	}
	// A crash can strand getfd names in the monitor before netdev_add
	// consumes them. QMP has no query for these names and closefd uses a
	// generic error for absence. Replacing a name closes its old file.
	// Only one plug per VM can be in progress under the owner lock.
	tap := n.GetDevice().GetTap()
	if tap == nil {
		return nil
	}
	empty, err := os.Open(os.DevNull)
	if err != nil {
		return status.Error(codes.Unavailable, "cannot clear pending TAP queues")
	}
	defer func() { _ = empty.Close() }()
	for i := range max(1, int(tap.Queues)) {
		args := map[string]any{"fdname": fmt.Sprintf("tap%d", i)}
		if err := m.sendFile("getfd", args, empty); err != nil {
			return status.Errorf(codes.Unavailable, "replace pending TAP queue: %v", err)
		}
		if err := m.execute("closefd", args, nil); err != nil {
			return status.Errorf(codes.Unavailable, "clear pending TAP queue: %v", err)
		}
	}
	return nil
}
