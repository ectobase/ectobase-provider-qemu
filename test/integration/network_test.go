// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration && (network || conformance || uefi)

package integration_test

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	core "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	identity "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

// Only the provider sees this private namespace. As a plugin would,
// grant the TAP to the provider's mapped UID. The VMM runs in its own
// systemd unit and must receive open queues from the provider.
const tapSetup = `
for i in 0 1; do
	ip tuntap add dev eqtest$i mode tap vnet_hdr multi_queue user 0
	ip link set eqtest$i up
done`

func stagedTap(name, device, mac string) *machine.Interface {
	return &machine.Interface{
		Name: name, Mac: mac, Mtu: 1450, Model: "virtio", AttachmentId: "id-" + name,
		Device: &core.NetworkDevice{Kind: &core.NetworkDevice_Tap{Tap: &core.TapDevice{Name: device, Queues: 2}}},
	}
}

func TestGuestUsesStagedTap(t *testing.T) {
	h := startHost(t, tapSetup)
	req := poweredOn()
	n := stagedTap("lan", "eqtest0", "02:00:00:01:02:03")
	req.Spec.Interfaces = []*machine.Interface{n}
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	h.checkNIC(t, req.Ref.Id, n)
}

func (h *host) checkNIC(t *testing.T, id string, n *machine.Interface) {
	t.Helper()
	h.inspect(t, id, func(q query) {
		for property, want := range map[string]any{"mac": n.Mac, "host_mtu": float64(n.Mtu), "mq": true, "vectors": float64(6)} {
			var got any
			q("qom-get", map[string]any{"path": "/machine/peripheral/nic-" + n.Name, "property": property}, &got)
			if got != want {
				t.Errorf("%s = %v, want %v", property, got, want)
			}
		}
	})
}

func TestHotNetwork(t *testing.T) {
	h := startHost(t, tapSetup)
	req := poweredOn()
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	n := stagedTap("lan", "eqtest1", "02:00:00:01:02:05")
	for range 2 {
		if _, err := h.client().AttachInterface(t.Context(), &machine.AttachInterfaceRequest{Ref: req.Ref, Interface: n}); err != nil {
			t.Fatal(err)
		}
		h.checkNIC(t, req.Ref.Id, n)
	}
	detach := &machine.DetachInterfaceRequest{Ref: req.Ref, Name: n.Name, AttachmentId: n.AttachmentId}
	if _, err := h.client().DetachInterface(t.Context(), detach); err != nil && status.Code(err) != codes.Unavailable {
		t.Fatal(err)
	}
	if _, err := h.client().UpdatePower(t.Context(), &machine.UpdatePowerRequest{Ref: req.Ref, Power: machine.Power_POWER_OFF}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client().DetachInterface(t.Context(), detach); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client().UpdatePower(t.Context(), &machine.UpdatePowerRequest{Ref: req.Ref, Power: machine.Power_POWER_ON}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client().DetachInterface(t.Context(), detach); err != nil {
		t.Fatalf("repeat of detach on running guest: %v", err)
	}
}

func TestFailedTapIsNotAnAttachment(t *testing.T) {
	h := startHost(t, tapSetup)
	req := poweredOn()
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	n := stagedTap("lan", "missing", "02:00:00:01:02:06")
	if _, err := h.client().AttachInterface(t.Context(), &machine.AttachInterfaceRequest{Ref: req.Ref, Interface: n}); status.Code(err) != codes.Unavailable {
		t.Fatalf("missing TAP = %v", err)
	}
	h.crash(t)
	got, err := h.client().GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id})
	if err != nil || len(got.GetMachine().GetInterfaces()) != 0 {
		t.Fatalf("phantom TAP: %d interfaces, %v", len(got.GetMachine().GetInterfaces()), err)
	}
	for _, p := range []machine.Power{machine.Power_POWER_OFF, machine.Power_POWER_ON} {
		if _, err := h.client().UpdatePower(t.Context(), &machine.UpdatePowerRequest{Ref: req.Ref, Power: p}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInterruptedPlugChecksNetworkBackend(t *testing.T) {
	h := startHost(t, tapSetup)
	req := poweredOn()
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	n := stagedTap("lan", "missing", "02:00:00:01:02:06")
	attach := &machine.AttachInterfaceRequest{Ref: req.Ref, Interface: n}
	if _, err := h.client().AttachInterface(t.Context(), attach); status.Code(err) != codes.Unavailable {
		t.Fatal(err)
	}
	h.kill(t)
	// A stale backend can reuse both the interface name and guest MAC.
	h.inspect(t, req.Ref.Id, func(q query) {
		q("netdev_add", map[string]any{"type": "hubport", "id": "net-lan", "hubid": 0}, nil)
		q("device_add", map[string]any{"driver": "virtio-net-pci", "id": "nic-lan", "bus": "port1", "netdev": "net-lan", "mac": n.Mac}, nil)
	})
	h.start(t)
	if _, err := h.client().AttachInterface(t.Context(), attach); status.Code(err) != codes.AlreadyExists {
		t.Errorf("adopted a different backend on retry: %v", err)
	}
	got, err := h.client().GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id})
	if err == nil && len(got.GetMachine().GetInterfaces()) != 0 {
		t.Error("reported a different network as our attachment")
	}
}

func TestDetachClosesInterruptedQueueTransfer(t *testing.T) {
	h := startHost(t, tapSetup)
	req := poweredOn()
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	n := stagedTap("lan", "missing", "02:00:00:01:02:06")
	if _, err := h.client().AttachInterface(t.Context(), &machine.AttachInterfaceRequest{Ref: req.Ref, Interface: n}); status.Code(err) != codes.Unavailable {
		t.Fatalf("missing TAP = %v", err)
	}
	h.kill(t)
	// Reproduce a lost QMP connection after getfd and before netdev_add.
	// QEMU treats the descriptor as opaque until netdev_add. Send a pipe
	// so its writer can tell when QEMU gives up the last reference.
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	h.inspectWithFile(t, req.Ref.Id, reader, func(q query) {
		q("getfd", map[string]any{"fdname": "tap1"}, nil)
	})
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	h.start(t)
	if _, err := h.client().GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client().DetachInterface(t.Context(), &machine.DetachInterfaceRequest{Ref: req.Ref, Name: n.Name, AttachmentId: n.AttachmentId}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("still open")); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("QEMU retains a queue after successful detach, pipe write = %v", err)
	}
}

func TestRemoveMissingTapBeforeBoot(t *testing.T) {
	h := startHost(t, tapSetup)
	req := poweredOn()
	n := stagedTap("lan", "missing", "02:00:00:01:02:06")
	req.Spec.Interfaces = []*machine.Interface{n}
	if _, err := h.client().CreateMachine(t.Context(), req); status.Code(err) != codes.Unavailable {
		t.Fatal(err)
	}
	if _, err := h.client().DetachInterface(t.Context(), &machine.DetachInterfaceRequest{Ref: req.Ref, Name: n.Name, AttachmentId: n.AttachmentId}); err != nil {
		t.Fatal(err)
	}
	h.crash(t)
	got, err := h.client().CreateMachine(t.Context(), req)
	if err != nil || got.GetMachine().GetState() != machine.MachineState_MACHINE_STATE_RUNNING || len(got.GetMachine().GetInterfaces()) != 0 {
		t.Fatalf("boot after detach = %v, %v", got.GetMachine().GetState(), err)
	}
}

func TestFullStateDiskRefusesBeforeTakingEpoch(t *testing.T) {
	h := startHost(t, `
		mkdir -p "$STATE_DIR"
		mount -t tmpfs -o size=512k,mode=0700 none "$STATE_DIR"
	`)
	req := poweredOn()
	req.Ref.Epoch = 2
	for _, p := range []machine.Power{machine.Power_POWER_OFF, machine.Power_POWER_ON} {
		req.Spec.Power = p
		n := 1 << 20
		if p == machine.Power_POWER_ON {
			n = 128 << 10
		}
		req.Spec.UserData = make([]byte, n)
		if _, err := h.client().CreateMachine(t.Context(), req); eristatus.Reason(err) != eristatus.ReasonInsufficientCapacity {
			t.Errorf("%s on a full disk: %v", p, err)
		}
	}
	got, err := h.client().ListMachines(t.Context(), &machine.ListMachinesRequest{})
	if err != nil || len(got.GetMachines()) != 0 {
		t.Errorf("after refusal: %d machines, %v", len(got.GetMachines()), err)
	}
	probe, err := identity.NewIdentityClient(h.conn).Probe(t.Context(), &identity.ProbeRequest{})
	if err != nil || !probe.GetReady() {
		t.Errorf("after refusal: %v, %v", probe, err)
	}
	other := poweredOn()
	other.Ref.Id = "smaller"
	other.Spec.Power = machine.Power_POWER_OFF
	if _, err := h.client().CreateMachine(t.Context(), other); err != nil {
		t.Errorf("refusal took epoch: %v", err)
	}
}

func TestNoInodesDoesNotTakeAnEpoch(t *testing.T) {
	// Enough inodes for the directory, supervisor and first snapshot.
	// There is plenty of space for the bytes, but no room for a VM.
	h := startHost(t, `
		mkdir -p "$STATE_DIR"
		mount -t tmpfs -o size=32m,nr_inodes=3,mode=0700 none "$STATE_DIR"
	`)
	req := poweredOn()
	req.Ref.Epoch = 2
	if _, err := h.client().CreateMachine(t.Context(), req); eristatus.Reason(err) != eristatus.ReasonInsufficientCapacity {
		t.Errorf("shortage of inodes = %v", err)
	}
	if got, err := h.client().ListMachines(t.Context(), &machine.ListMachinesRequest{}); err != nil || len(got.GetMachines()) != 0 {
		t.Errorf("inventory after refusal = %d machines, %v", len(got.GetMachines()), err)
	}
	other := poweredOn()
	other.Spec.Power = machine.Power_POWER_OFF
	if _, err := h.client().CreateMachine(t.Context(), other); err != nil {
		t.Errorf("refusal held the ID or epoch: %v", err)
	}
}

func TestNoSpaceForAttachment(t *testing.T) {
	// The first snapshot consumes the last inode. Even a small change
	// to the powered-off Machine needs another one for its atomic write.
	h := startHost(t, `
		mkdir -p "$STATE_DIR"
		mount -t tmpfs -o size=32m,nr_inodes=3,mode=0700 none "$STATE_DIR"
	`)
	req := poweredOn()
	req.Spec.Power = machine.Power_POWER_OFF
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	disk := &machine.AttachVolumeRequest{Ref: req.Ref, Volume: bootDisk(t, "disk"), Order: 1}
	nic := &machine.AttachInterfaceRequest{Ref: req.Ref, Interface: stagedTap("lan", "eqtest0", "02:00:00:01:02:06")}
	if _, err := h.client().AttachVolume(t.Context(), disk); eristatus.Reason(err) != eristatus.ReasonInsufficientCapacity {
		t.Errorf("no room for disk: %v", err)
	}
	if _, err := h.client().AttachInterface(t.Context(), nic); eristatus.Reason(err) != eristatus.ReasonInsufficientCapacity {
		t.Errorf("no room for NIC: %v", err)
	}
	got, err := h.client().GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id})
	if err != nil || len(got.GetMachine().GetVolumes())+len(got.GetMachine().GetInterfaces()) != 0 {
		t.Errorf("expected unchanged inventory after refusal: %v", err)
	}
}

func TestConcurrentCreatesReserveSpaceForTheSeed(t *testing.T) {
	// Stall the external formatter after the snapshot but before the
	// seed allocation. The second machine must not spend that space.
	h := startHost(t, `
		mkdir -p "$STATE_DIR"
		mount -t tmpfs -o size=6m,mode=0700 none "$STATE_DIR"
		root=$(dirname "$STATE_DIR")
		cat > "$root/mkfs.vfat" <<EOF
#!/bin/sh
touch "$root/entered"
exec sleep 30
EOF
		chmod +x "$root/mkfs.vfat"
		export PATH="$root:$PATH"
	`)
	first := poweredOn()
	first.Spec.UserData = make([]byte, 1<<20)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = h.client().CreateMachine(ctx, first)
	}()
	defer func() { cancel(); <-done }()
	until := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(h.dir + "/entered"); err == nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal("first machine did not reach seed creation")
		}
		time.Sleep(10 * time.Millisecond)
	}
	second := poweredOn()
	second.Ref.MachineId, second.Ref.Id = "second", "other"
	second.Spec.Power, second.Spec.UserData = machine.Power_POWER_OFF, make([]byte, 1<<20)
	if _, err := h.client().CreateMachine(t.Context(), second); eristatus.Reason(err) != eristatus.ReasonInsufficientCapacity {
		t.Errorf("a concurrent create can spend the first guest's space: %v", err)
	}
}
