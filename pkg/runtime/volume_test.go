// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime_test

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/ectobase/ectobase/eri/eristatus"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

func TestStoppedDiskAttachment(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	req := create("disk")
	if _, err := client.CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	v := rawDisk("os")
	v.AttachmentId = "current"
	attach := func(v *machine.Volume, order uint64) error {
		_, err := client.AttachVolume(t.Context(), &machine.AttachVolumeRequest{Ref: req.Ref, Volume: v, Order: order})
		return err
	}
	if err := attach(v, 0); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unordered attach = %v", err)
	}
	for _, order := range []uint64{1, 1, 2} {
		if err := attach(v, order); err != nil {
			t.Fatal(err)
		}
	}
	other := proto.CloneOf(v)
	other.AttachmentId = "other"
	if err := attach(other, 3); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("reuse of attached name = %v", err)
	}
	got, err := client.GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id})
	if err != nil || len(got.GetMachine().GetVolumes()) != 1 || !proto.Equal(got.Machine.Volumes[0], v) {
		t.Fatalf("expected one disk after retries: %d disks, %v", len(got.GetMachine().GetVolumes()), err)
	}
}

func TestDetachBeforeAttachSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	req := create("disk")
	v := rawDisk("os")
	v.AttachmentId = "first"
	req.Spec.Volumes = []*machine.Volume{v}
	t.Run("detach", func(t *testing.T) {
		client := machine.NewMachineRuntimeClient(endpointAt(t, dir))
		if _, err := client.CreateMachine(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		detach := func(name, id string, order uint64) error {
			_, err := client.DetachVolume(t.Context(), &machine.DetachVolumeRequest{Ref: req.Ref, Name: name, AttachmentId: id, Order: order})
			return err
		}
		if err := detach("os", "first", 0); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("unordered detach = %v", err)
		}
		if err := detach("os", "wrong", 4); eristatus.Reason(err) != eristatus.ReasonConflict {
			t.Fatalf("wrong attachment = %v", err)
		}
		got, err := client.GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id})
		if err != nil || len(got.GetMachine().GetVolumes()) != 1 || got.Machine.VolumeOrder != 4 {
			t.Fatalf("after conflict: %d disks, %v", len(got.GetMachine().GetVolumes()), err)
		}
		if err := detach("missing", "never", 9); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := detach("os", "first", 5); err != nil {
				t.Fatal(err)
			}
		}
	})
	client := machine.NewMachineRuntimeClient(endpointAt(t, dir))
	got, err := client.GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id})
	if err != nil || len(got.GetMachine().GetVolumes()) != 0 || got.GetMachine().GetVolumeOrder() != 9 {
		t.Fatalf("after restart: %d disks, %v", len(got.GetMachine().GetVolumes()), err)
	}
	for _, disk := range []*machine.Volume{v, rawDisk("other")} {
		if _, err := client.AttachVolume(t.Context(), &machine.AttachVolumeRequest{Ref: req.Ref, Volume: disk, Order: 8}); status.Code(err) != codes.FailedPrecondition || eristatus.Reason(err) != "" {
			t.Fatalf("late attach = %v", err)
		}
	}
	if _, err := client.AttachVolume(t.Context(), &machine.AttachVolumeRequest{Ref: req.Ref, Volume: v, Order: 10}); err != nil {
		t.Fatal(err)
	}
}

func TestOneNamePerAttachment(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	req := create("guest")
	v := rawDisk("a")
	v.AttachmentId = "disk"
	nic := tap("nic1")
	req.Spec.Volumes = []*machine.Volume{v}
	req.Spec.Interfaces = []*machine.Interface{nic}
	if _, err := client.CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	second := rawDisk("b")
	second.AttachmentId = "disk"
	if _, err := client.AttachVolume(t.Context(), &machine.AttachVolumeRequest{Ref: req.Ref, Volume: second, Order: 1}); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Errorf("same disk attachment got two names: %v", err)
	}
	for _, kind := range []string{"disk", "nic"} {
		bad := create(kind)
		bad.Ref.MachineId = kind
		if kind == "disk" {
			bad.Spec.Volumes = []*machine.Volume{v, second}
		} else {
			next := tap("nic2")
			next.Device.GetTap().Name = "tap1"
			next.Mac = "02:11:22:33:44:77"
			bad.Spec.Interfaces = []*machine.Interface{nic, next}
		}
		if _, err := client.CreateMachine(t.Context(), bad); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s reused attachment on initial create: %v", kind, err)
		}
	}
}
