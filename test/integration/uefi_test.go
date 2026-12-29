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
	if _, err := h.client().DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: req.Ref}); err != nil {
		t.Fatal(err)
	}
}
