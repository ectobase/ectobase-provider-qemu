// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"fmt"
	"net"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
	"github.com/ectobase/ectobase/eri/eristatus"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

// Reserve one hotpluggable root port per guest device.
const ports = 28

// Check devices before committing an epoch or writing any part of the spec.
// In particular a native connection can contain volume credentials.
func validateDevices(spec *machine.MachineSpec) error {
	if len(spec.Volumes)+len(spec.Interfaces) > ports {
		return eristatus.InsufficientCapacity("no free PCIe port")
	}
	seen := map[string]bool{}
	ids := map[string]bool{}
	boots := 0
	for _, v := range spec.Volumes {
		if v.GetEncryption() != nil || v.GetDevice().GetConnection() != nil || v.GetDevice().GetVhostUserBlkSocket() != "" {
			return eristatus.Unsupported("only staged raw disks are supported")
		}
		if v.GetBus() != "" && v.GetBus() != "virtio" {
			return eristatus.Unsupported("only virtio disks are supported")
		}
		if !vmstate.ValidID(v.GetName()) || seen[v.Name] {
			return status.Error(codes.InvalidArgument, "invalid or repeated disk name")
		}
		seen[v.Name] = true
		if id := v.AttachmentId; id != "" {
			if ids[id] {
				return status.Error(codes.InvalidArgument, "duplicate disk attachment")
			}
			ids[id] = true
		}
		path := v.GetDevice().GetBlockPath()
		if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
			return status.Error(codes.InvalidArgument, "disk path must be absolute")
		}
		if len(v.Serial) > 20 || strings.IndexFunc(v.Serial, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
			return status.Error(codes.InvalidArgument, "invalid virtio disk serial")
		}
		boots += int(v.BootOrder)
		if boots > 1 {
			return status.Error(codes.InvalidArgument, "one disk may have boot order 1")
		}
	}
	clear(seen)
	clear(ids)
	taps := map[string]bool{}
	for _, nic := range spec.Interfaces {
		if !vmstate.ValidID(nic.GetName()) || seen[nic.Name] || nic.GetDevice().GetKind() == nil {
			return status.Error(codes.InvalidArgument, "invalid network interface")
		}
		seen[nic.Name] = true
		if id := nic.AttachmentId; id != "" {
			if ids[id] {
				return status.Error(codes.InvalidArgument, "duplicate network attachment")
			}
			ids[id] = true
		}
		dev := nic.Device.GetTap()
		if dev == nil || nic.Model != "" && nic.Model != "virtio" {
			return eristatus.Unsupported("only virtio on staged TAP interfaces is supported")
		}
		if !vmstate.ValidID(dev.Name) || len(dev.Name) >= unix.IFNAMSIZ || taps[dev.Name] || dev.Queues > 256 {
			return status.Error(codes.InvalidArgument, "invalid or repeated TAP")
		}
		taps[dev.Name] = true
		if nic.Mtu > 65535 || nic.Mtu > 0 && nic.Mtu < 68 {
			return status.Error(codes.InvalidArgument, "invalid MTU")
		}
		if nic.Mac != "" {
			mac, err := net.ParseMAC(nic.Mac)
			if err != nil || len(mac) != 6 || mac[0]&1 != 0 || mac.String() == "00:00:00:00:00:00" {
				return status.Error(codes.InvalidArgument, "invalid unicast MAC")
			}
		}
	}
	return nil
}

func rootPorts(args []string) []string {
	for n := 1; n <= ports; n++ {
		args = append(args, "-device", fmt.Sprintf("pcie-root-port,id=port%d,chassis=%d,slot=%d", n, n, n))
	}
	return args
}

// A port number is stable across retries and provider restarts. On a
// new boot the firmware sees the selected boot disk on the first port.
func (r *record) port(key string) int {
	if r.Ports[key] != 0 {
		return r.Ports[key]
	}
	if r.Ports == nil {
		r.Ports = map[string]int{}
	}
	var used [ports + 1]bool
	for _, p := range r.Ports {
		used[p] = true
	}
	for i := 1; i <= ports; i++ {
		if !used[i] {
			r.Ports[key] = i
			return i
		}
	}
	return 0
}

// A nil monitor without an error proves the unit has no guest tasks.
// A prelaunch unit has never executed guest code and can be rebuilt.
func (s *server) deviceMonitor(ctx context.Context, r *record) (*monitor, string, error) {
	st, err := s.unit(ctx, r.Ref.Id)
	if err != nil {
		return nil, "", err
	}
	if st.State != launcher.Running {
		return nil, "", nil
	}
	if st.Ending || r.Stopping {
		return nil, "", status.Error(codes.Unavailable, "guest is stopping")
	}
	m, err := connect(ctx, s.guestSocket(r.Ref.Id, "qmp.sock"))
	if err != nil {
		return nil, "", status.Errorf(codes.Unavailable, "connect to monitor: %v", err)
	}
	state, err := m.state()
	if err != nil || state != "running" && state != "prelaunch" {
		m.close()
		return nil, "", status.Error(codes.Unavailable, "guest cannot change devices now")
	}
	return m, state, nil
}

func (r *record) markForEject(key string) {
	if r.PendingEjects == nil {
		r.PendingEjects = make(map[string]bool)
	}
	r.PendingEjects[key] = true
}

// The powered-off guest has released every device, including those
// whose guest-side eject had not finished when the unit was stopped.
func (r *record) stopped() {
	r.Stopping = false
	for _, d := range r.devices() {
		if r.PendingEjects[d.key()] || r.PendingAdds[d.key()] {
			r.forget(d)
		}
	}
	r.PendingEjects = nil
	r.PendingAdds = nil
	r.Ports = nil
}

// device_del only requests ejection. The caller must keep both the
// attachment and its backend until the device actually disappears.
func (m *monitor) unplug(key string) error {
	devices, err := m.peripherals()
	if err != nil {
		return err
	}
	if !devices[key] {
		return nil
	}
	if err := m.execute("device_del", map[string]any{"id": key}, nil); err != nil {
		return status.Errorf(codes.Unavailable, "request guest eject: %v", err)
	}
	devices, err = m.peripherals()
	if err != nil {
		return err
	}
	if devices[key] {
		return status.Error(codes.Unavailable, "waiting for guest eject")
	}
	return nil
}
