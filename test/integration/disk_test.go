// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package integration_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	core "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

func bootDisk(t *testing.T, name string) *machine.Volume {
	t.Helper()
	dir := t.TempDir()
	path := dir + "/boot,raw"
	for _, cmd := range []*exec.Cmd{
		exec.CommandContext(t.Context(), "as", "--32", "-o", dir+"/boot.o", "testdata/boot.S"),
		exec.CommandContext(t.Context(), "ld", "-m", "elf_i386", "-Ttext", "0x7c00", "--oformat", "binary", "-o", path, dir+"/boot.o"),
	} {
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("building boot sector: %v: %s", err, b)
		}
	}
	if err := os.Truncate(path, 4<<20); err != nil {
		t.Fatal(err)
	}
	return &machine.Volume{
		Name: name, Serial: name + ",$1", AttachmentId: "attach-" + name,
		Device: &core.VolumeDevice{Kind: &core.VolumeDevice_BlockPath{BlockPath: path}},
	}
}

func booted(t *testing.T, v *machine.Volume) bool {
	t.Helper()
	f, err := os.Open(v.Device.GetBlockPath())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	data := make([]byte, 512)
	if _, err := f.ReadAt(data, 512); err != nil {
		t.Fatal(err)
	}
	return bytes.HasPrefix(data, []byte("QEMU booted"))
}

func waitForBootMarker(t *testing.T, v *machine.Volume) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for !booted(t, v) {
		if time.Now().After(until) {
			t.Fatal("no boot marker")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGuestBootsSelectedVolume(t *testing.T) {
	checkBoot(t, newHost(t), true)
}

func TestTCGGuest(t *testing.T) {
	checkBoot(t, startHost(t, "", "--tcg"), false)
}

func checkBoot(t *testing.T, h *host, kvm bool) {
	t.Helper()
	req := poweredOn()
	first, second := bootDisk(t, "data"), bootDisk(t, "os")
	second.BootOrder = 1
	req.Spec.Volumes = []*machine.Volume{first, second}
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(5 * time.Second)
	for !booted(t, second) {
		if booted(t, first) {
			t.Fatal("booted the first disk instead of boot order 1")
		}
		if time.Now().After(until) {
			t.Fatal("guest did not write the marker to its selected boot disk")
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.crash(t)
	got, err := h.client().GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id})
	if err != nil || len(got.GetMachine().GetVolumes()) != 2 || got.Machine.Volumes[1].Serial != second.Serial {
		t.Fatalf("volumes after provider restart = %d disks, %v", len(got.GetMachine().GetVolumes()), err)
	}
	h.inspect(t, req.Ref.Id, func(q query) {
		var info struct{ Enabled bool }
		q("query-kvm", nil, &info)
		if info.Enabled != kvm {
			t.Errorf("KVM enabled = %t, want %t", info.Enabled, kvm)
		}
	})
}

func TestPrivateSeedUsesFirstCreation(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	original := []byte("#cloud-config\n# original \x00 bytes\n")
	req.Spec.UserData = original
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	req.Spec.UserData = []byte("replacement")
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	h.crash(t)
	for _, p := range []machine.Power{machine.Power_POWER_OFF, machine.Power_POWER_ON} {
		if _, err := h.client().UpdatePower(t.Context(), &machine.UpdatePowerRequest{Ref: req.Ref, Power: p}); err != nil {
			t.Fatal(err)
		}
	}
	path := h.dir + "/state/vm/run/seed.img"
	if info, err := os.Stat(path); err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatalf("private seed = %v, %v", info, err)
	}
	b, err := exec.CommandContext(t.Context(), "mcopy", "-i", path, "::user-data", "-").Output()
	if err != nil || !bytes.Equal(b, original) {
		t.Fatalf("NoCloud data differs from original bytes: %v", err)
	}
	if _, err := h.client().DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: req.Ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("seed retained after delete")
	}
}

func TestHotDiskIdentity(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	v := bootDisk(t, "system")
	v.BootOrder = 1
	req.Spec.Volumes = []*machine.Volume{v}
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if got := h.disks(t, req.Ref.Id); got[v.Name] != v.Serial {
		t.Fatalf("QEMU boot disk = %v", got)
	}
	second := bootDisk(t, "data")
	for _, order := range []uint64{1, 2} {
		if _, err := h.client().AttachVolume(t.Context(), &machine.AttachVolumeRequest{Ref: req.Ref, Volume: second, Order: order}); err != nil {
			t.Fatal(err)
		}
		h.crash(t)
		if got := h.disks(t, req.Ref.Id); len(got) != 2 || got[second.Name] != second.Serial {
			t.Fatalf("QEMU disks after hotplug and restart = %v", got)
		}
	}
}

func TestDiskRetryChecksOpenedFile(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	disk := bootDisk(t, "extra")
	attach := &machine.AttachVolumeRequest{Ref: req.Ref, Volume: disk, Order: 1}
	if _, err := h.client().AttachVolume(t.Context(), attach); err != nil {
		t.Fatal(err)
	}
	// QEMU retains its open descriptor when staging replaces the path.
	// Even the same ERI spec then names a different file.
	h.kill(t)
	if err := os.Rename(bootDisk(t, "extra").Device.GetBlockPath(), disk.Device.GetBlockPath()); err != nil {
		t.Fatal(err)
	}
	h.start(t)
	attach.Order++
	if _, err := h.client().AttachVolume(t.Context(), attach); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("retry on a replaced staging path: %v, want CONFLICT", err)
	}
}

func TestOnlyOpenedDiskReachesQEMU(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	v := bootDisk(t, "os")
	v.ReadOnly = true
	req.Spec.Volumes = []*machine.Volume{v}
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	h.inspect(t, req.Ref.Id, func(q query) {
		var disks []struct {
			Qdev     string
			Inserted struct {
				File string
				RO   bool
			}
		}
		q("query-block", nil, &disks)
		seen := false
		for _, disk := range disks {
			if !strings.Contains(disk.Qdev, "disk-os") {
				continue
			}
			seen = true
			if !disk.Inserted.RO || strings.Contains(disk.Inserted.File, v.Device.GetBlockPath()) {
				t.Fatalf("QEMU was given the writable disk or host path: %+v", disk)
			}
		}
		if !seen {
			t.Fatal("no disk attached")
		}
		var sets []struct{ Fds []struct{ Fd int } }
		q("query-fdsets", nil, &sets)
		for _, s := range sets {
			if len(s.Fds) > 0 {
				t.Fatal("extra copy of disk descriptor retained")
			}
		}
	})
}

func TestDetachPendingAtRestart(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	v := bootDisk(t, "system")
	req.Spec.Volumes = []*machine.Volume{v}
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	detach := &machine.DetachVolumeRequest{Ref: req.Ref, Name: v.Name, AttachmentId: v.AttachmentId, Order: 5}
	_, err := h.client().DetachVolume(t.Context(), detach)
	switch status.Code(err) {
	case codes.OK:
		if len(h.disks(t, req.Ref.Id)) != 0 {
			t.Fatal("detach acknowledged while QEMU still has the disk")
		}
	case codes.Unavailable:
		got, err := h.client().GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id})
		if err != nil || len(got.GetMachine().GetVolumes()) != 1 {
			t.Fatalf("pending detach hid the disk: %d disks, %v", len(got.GetMachine().GetVolumes()), err)
		}
	default:
		t.Fatal(err)
	}
	h.crash(t)
	if _, err := h.client().AttachVolume(t.Context(), &machine.AttachVolumeRequest{Ref: req.Ref, Volume: v, Order: 4}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("late attach after restart: %v", err)
	}
	for _, p := range []machine.Power{machine.Power_POWER_OFF, machine.Power_POWER_ON} {
		if _, err := h.client().UpdatePower(t.Context(), &machine.UpdatePowerRequest{Ref: req.Ref, Power: p}); err != nil {
			t.Fatal(err)
		}
	}
	if got := h.disks(t, req.Ref.Id); len(got) != 0 {
		t.Fatalf("power cycle reattached a retiring disk: %v", got)
	}
	if _, err := h.client().DetachVolume(t.Context(), detach); err != nil {
		t.Fatal(err)
	}
}

func TestRetryAfterDiskBecomesAvailable(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	v := bootDisk(t, "system")
	path := v.Device.GetBlockPath()
	if err := os.Rename(path, path+".held"); err != nil {
		t.Fatal(err)
	}
	req.Spec.Volumes = []*machine.Volume{v}
	_, err := h.client().CreateMachine(t.Context(), req)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("missing disk = %v", err)
	}
	h.crash(t)
	if err := os.Rename(path+".held", path); err != nil {
		t.Fatal(err)
	}
	if got, err := h.client().GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id}); status.Code(err) != codes.NotFound && (err != nil || got.GetMachine().GetState() != machine.MachineState_MACHINE_STATE_PENDING) {
		t.Fatalf("observation resumed the guest or reported definitive loss: %v, %v", got.GetMachine().GetState(), err)
	}
	got, err := h.client().CreateMachine(t.Context(), req)
	if err != nil || got.GetMachine().GetState() != machine.MachineState_MACHINE_STATE_RUNNING {
		t.Fatalf("explicit retry with disk now staged = %v, %v", got.GetMachine().GetState(), err)
	}
	if got := h.disks(t, req.Ref.Id); got["system"] != v.Serial {
		t.Fatalf("recovered guest disks = %v", got)
	}
}

func TestDetachBeforeFirstBoot(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	osDisk, extra := bootDisk(t, "os"), bootDisk(t, "extra")
	extra.Device.Kind = &core.VolumeDevice_BlockPath{BlockPath: h.dir + "/missing"}
	req.Spec.Volumes = []*machine.Volume{osDisk, extra}
	if _, err := h.client().CreateMachine(t.Context(), req); status.Code(err) != codes.Unavailable {
		t.Fatal(err)
	}
	h.crash(t)
	for i, v := range []*machine.Volume{extra, osDisk} {
		_, err := h.client().DetachVolume(t.Context(), &machine.DetachVolumeRequest{
			Ref: req.Ref, Name: v.Name, AttachmentId: v.AttachmentId, Order: uint64(i + 1),
		})
		if err != nil {
			t.Fatalf("detach %s during interrupted first boot: %v", v.Name, err)
		}
	}
	got, err := h.client().CreateMachine(t.Context(), req)
	if err != nil || got.GetMachine().GetState() != machine.MachineState_MACHINE_STATE_RUNNING || len(h.disks(t, req.Ref.Id)) != 0 {
		t.Fatalf("retry without the detached devices = %v, %v", got.GetMachine().GetState(), err)
	}
}

func TestDiskWaitsForPreviousWriter(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	v := bootDisk(t, "system")
	req.Spec.Volumes = []*machine.Volume{v}
	f, err := os.OpenFile(v.Device.GetBlockPath(), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client().CreateMachine(t.Context(), req); status.Code(err) != codes.Unavailable {
		t.Fatalf("started before the writer released its disk: %v", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
			t.Fatalf("QEMU does not hold disk lock: %v", err)
		}
		h.crash(t)
	}
	if _, err := h.client().DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: req.Ref}); err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatalf("writer still holds the disk: %v", err)
	}
}

func TestFailedHotplugIsNotAnAttachment(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	v := bootDisk(t, "extra")
	path := v.Device.GetBlockPath()
	if err := os.Rename(path, path+".held"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client().AttachVolume(t.Context(), &machine.AttachVolumeRequest{Ref: req.Ref, Volume: v, Order: 1}); status.Code(err) != codes.Unavailable {
		t.Fatalf("missing disk: %v", err)
	}
	check := func() {
		t.Helper()
		got, err := h.client().ListMachines(t.Context(), &machine.ListMachinesRequest{})
		if err != nil || len(got.GetMachines()) != 1 || len(got.Machines[0].Volumes) > 0 {
			t.Errorf("phantom attachment: %d machines, %v", len(got.GetMachines()), err)
		}
	}
	check()
	h.crash(t)
	check()
	if err := os.Rename(path+".held", path); err != nil {
		t.Fatal(err)
	}
	for _, p := range []machine.Power{machine.Power_POWER_OFF, machine.Power_POWER_ON} {
		if _, err := h.client().UpdatePower(t.Context(), &machine.UpdatePowerRequest{Ref: req.Ref, Power: p}); err != nil {
			t.Fatal(err)
		}
	}
	if len(h.disks(t, req.Ref.Id)) != 0 {
		t.Fatal("failed attachment became a disk on next power on")
	}
	if _, err := h.client().AttachVolume(t.Context(), &machine.AttachVolumeRequest{Ref: req.Ref, Volume: v, Order: 2}); err != nil {
		t.Fatal(err)
	}
}

func TestExitCancelsUnconfirmedDisk(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	v := bootDisk(t, "extra")
	v.Device.Kind = &core.VolumeDevice_BlockPath{BlockPath: h.dir + "/missing"}
	if _, err := h.client().AttachVolume(t.Context(), &machine.AttachVolumeRequest{Ref: req.Ref, Volume: v, Order: 1}); status.Code(err) != codes.Unavailable {
		t.Fatal(err)
	}
	if err := exec.CommandContext(t.Context(), "systemctl", "--user", "stop", h.name+"-run.service").Run(); err != nil {
		t.Fatal(err)
	}
	h.crash(t)
	got, err := h.client().GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id})
	if err != nil || got.GetMachine().GetState() != machine.MachineState_MACHINE_STATE_TERMINATED || len(got.GetMachine().GetVolumes()) != 0 {
		t.Errorf("inventory on exit = %v, %v", got.GetMachine().GetState(), err)
	}
	if _, err := h.client().DetachVolume(t.Context(), &machine.DetachVolumeRequest{Ref: req.Ref, Name: v.Name, AttachmentId: v.AttachmentId, Order: 2}); err != nil {
		t.Errorf("absent disk on an exited VM: %v", err)
	}
}

func TestHotplugCannotClaimUnknownDisk(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	old := bootDisk(t, "extra")
	h.plugUnrecorded(t, req.Ref.Id, old)
	other := bootDisk(t, "extra")
	other.Serial = "different"
	other.AttachmentId = "next"
	if _, err := h.client().AttachVolume(t.Context(), &machine.AttachVolumeRequest{Ref: req.Ref, Volume: other, Order: 1}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("adoption under a new identity: %v", err)
	}
	if got := h.disks(t, req.Ref.Id); got["extra"] != old.Serial {
		t.Fatalf("unrelated device changed: %v", got)
	}
}

func TestFailedPlugReleasesItsName(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	disk := bootDisk(t, "extra")
	disk.Device.Kind = &core.VolumeDevice_BlockPath{BlockPath: h.dir + "/missing"}
	if _, err := h.client().AttachVolume(t.Context(), &machine.AttachVolumeRequest{Ref: req.Ref, Volume: disk, Order: 1}); status.Code(err) != codes.Unavailable {
		t.Fatal(err)
	}
	h.crash(t)
	got, err := h.client().GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id})
	if err != nil || len(got.GetMachine().GetVolumes()) != 0 {
		t.Fatalf("inventory after failed plug = %d disks, %v", len(got.GetMachine().GetVolumes()), err)
	}
	next := bootDisk(t, "extra")
	next.AttachmentId = "replacement"
	if _, err := h.client().AttachVolume(t.Context(), &machine.AttachVolumeRequest{Ref: req.Ref, Volume: next, Order: 2}); err != nil {
		t.Fatalf("absent disk still reserves a name and a port: %v", err)
	}
}

func TestInterruptedPlugChecksDiskIdentity(t *testing.T) {
	for _, mode := range []string{"different serial", "same serial", "no serial"} {
		t.Run(mode, func(t *testing.T) { interruptedDisk(t, mode) })
	}
}

func interruptedDisk(t *testing.T, mode string) {
	t.Helper()
	h := newHost(t)
	req := poweredOn()
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	disk := bootDisk(t, "extra")
	if mode == "no serial" {
		disk.Serial = ""
	}
	path := disk.Device.GetBlockPath()
	if err := os.Rename(path, path+".held"); err != nil {
		t.Fatal(err)
	}
	attach := &machine.AttachVolumeRequest{Ref: req.Ref, Volume: disk, Order: 1}
	if _, err := h.client().AttachVolume(t.Context(), attach); status.Code(err) != codes.Unavailable {
		t.Fatal(err)
	}
	h.kill(t)
	other := bootDisk(t, "extra")
	other.Serial = disk.Serial
	if mode == "different serial" {
		other.Serial = "wrong-disk"
	}
	h.plugUnrecorded(t, req.Ref.Id, other)
	if err := os.Rename(path+".held", path); err != nil {
		t.Fatal(err)
	}
	h.start(t)
	if _, err := h.client().AttachVolume(t.Context(), attach); status.Code(err) != codes.AlreadyExists {
		t.Errorf("adopted a different disk on retry: %v", err)
	}
	got, err := h.client().GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id})
	if err == nil && len(got.GetMachine().GetVolumes()) != 0 {
		t.Error("reported a different disk as our attachment")
	}
}
