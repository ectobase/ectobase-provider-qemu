// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration && uefi

package integration_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	core "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

// Use the other runtime's Linux disk unmodified. Its init finds the
// config disk by label, mounts it and prints the digest of the bytes.
func TestSharedUEFIGuest(t *testing.T) {
	image, firmware := os.Getenv("ECTOBASE_TEST_GUEST"), os.Getenv("ECTOBASE_QEMU_FIRMWARE")
	if image == "" || firmware == "" {
		t.Fatal("run make test-uefi in the Nix development shell")
	}
	path := t.TempDir() + "/os.raw"
	if b, err := exec.CommandContext(t.Context(), "cp", "--reflink=auto", image, path).CombinedOutput(); err != nil {
		t.Fatalf("copy test guest: %v: %s", err, b)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	h := startHost(t, "", "--firmware="+firmware)
	req := poweredOn()
	req.Spec.Power = machine.Power_POWER_OFF
	req.Spec.Resources.MemoryBytes = 768 << 20
	req.Spec.UserData = []byte("#cloud-config\n# test of byte-for-byte seed delivery\n")
	req.Spec.Volumes = []*machine.Volume{{
		Name: "system", Serial: "linux-uefi", BootOrder: 1,
		Device: &core.VolumeDevice{Kind: &core.VolumeDevice_BlockPath{BlockPath: path}},
	}}
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	serial, err := h.console(t, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.client().UpdatePower(t.Context(), &machine.UpdatePowerRequest{Ref: req.Ref, Power: machine.Power_POWER_ON}); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("ECTOBASE-USERDATA %x", sha256.Sum256(req.Spec.UserData))
	var out bytes.Buffer
	for !bytes.Contains(out.Bytes(), []byte(want)) {
		msg, err := serial.Recv()
		if err != nil {
			t.Fatalf("no matching seed digest from Linux: %v\n%s", err, out.Bytes())
		}
		out.Write(msg.GetStdout())
		if out.Len() > 128<<10 || bytes.Contains(out.Bytes(), []byte("ECTOBASE-USERDATA-NONE")) {
			t.Fatal("guest did not confirm the requested seed")
		}
	}
	t.Run("HotDisk", func(t *testing.T) {
		disk := bootDisk(t, "extra")
		disk.Serial = "qemu-hotplug"
		if _, err := h.client().AttachVolume(t.Context(), &machine.AttachVolumeRequest{Ref: req.Ref, Volume: disk, Order: 1}); err != nil {
			t.Fatal(err)
		}
		// Check the serial from the guest itself. A firmware-only guest
		// cannot confirm discovery or answer the PCIe eject request.
		linuxDisk(t, serial, true)
		detach := &machine.DetachVolumeRequest{Ref: req.Ref, Name: disk.Name, AttachmentId: disk.AttachmentId, Order: 2}
		until := time.Now().Add(6 * time.Second)
		for {
			_, err := h.client().DetachVolume(t.Context(), detach)
			if err == nil {
				break
			}
			if status.Code(err) != codes.Unavailable || time.Now().After(until) {
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond)
			detach.Order++
		}
		linuxDisk(t, serial, false)
	})
	if _, err := h.client().DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: req.Ref}); err != nil {
		t.Fatal(err)
	}
}

func linuxDisk(t *testing.T, serial machine.MachineRuntime_ConsoleClient, present bool) {
	t.Helper()
	// The boot disk must still be there, so missing sysfs cannot pass.
	want := "gone"
	if present {
		want = "present"
	}
	cmd := "\nseen=unknown; for i in $(seq 1 50); do " +
		"grep -qx linux-uefi /sys/block/vd*/serial || break; " +
		"if grep -qx qemu-hotplug /sys/block/vd*/serial; then seen=present; else seen=gone; fi; " +
		"[ \"$seen\" = " + want + " ] && break; sleep 0.1; done; echo DISK-$seen-END\n"
	if err := serial.Send(typeBytes([]byte(cmd))); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for {
		msg, err := serial.Recv()
		if err != nil || out.Len() > 8192 {
			t.Fatalf("no disk result from Linux: %v, %s", err, out.Bytes())
		}
		out.Write(msg.GetStdout())
		if bytes.Contains(out.Bytes(), []byte("DISK-"+want+"-END")) {
			return
		}
		if bytes.Contains(out.Bytes(), []byte("DISK-present-END")) || bytes.Contains(out.Bytes(), []byte("DISK-gone-END")) || bytes.Contains(out.Bytes(), []byte("DISK-unknown-END")) {
			t.Fatalf("expected disk %s: %s", want, out.Bytes())
		}
	}
}
