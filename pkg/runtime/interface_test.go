// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime_test

import (
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	core "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

func tap(name string) *machine.Interface {
	return &machine.Interface{Name: name, Mac: "02:11:22:33:44:55", Mtu: 1500, AttachmentId: "first", Model: "virtio",
		Device: &core.NetworkDevice{Kind: &core.NetworkDevice_Tap{Tap: &core.TapDevice{Name: "tap0", Queues: 2}}},
	}
}

func TestTapValidation(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	for name, change := range map[string]func(*machine.Interface){
		"path":            func(n *machine.Interface) { n.Device.GetTap().Name = "../wrong" },
		"missing tap":     func(n *machine.Interface) { n.Device = nil },
		"multicast MAC":   func(n *machine.Interface) { n.Mac = "ff:ff:ff:ff:ff:ff" },
		"bad MAC":         func(n *machine.Interface) { n.Mac = "bad" },
		"too many queues": func(n *machine.Interface) { n.Device.GetTap().Queues = 1 << 20 },
		"MTU":             func(n *machine.Interface) { n.Mtu = 1 << 20 },
	} {
		req := create("bad")
		nic := tap("nic")
		change(nic)
		req.Spec.Interfaces = []*machine.Interface{nic}
		if _, err := client.CreateMachine(t.Context(), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s = %v", name, err)
		}
	}
	req := create("valid")
	req.Spec.Interfaces = []*machine.Interface{tap("nic")}
	got, err := client.CreateMachine(t.Context(), req)
	if err != nil || len(got.GetMachine().GetInterfaces()) != 1 || !proto.Equal(got.Machine.Interfaces[0], req.Spec.Interfaces[0]) {
		t.Fatalf("valid TAP = %d interfaces, %v", len(got.GetMachine().GetInterfaces()), err)
	}
}

func TestDetachedNICCannotReappear(t *testing.T) {
	dir := t.TempDir()
	req := create("guest")
	v := tap("nic")
	t.Run("detach", func(t *testing.T) {
		client := machine.NewMachineRuntimeClient(endpointAt(t, dir))
		if _, err := client.CreateMachine(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := client.AttachInterface(t.Context(), &machine.AttachInterfaceRequest{Ref: req.Ref, Interface: v}); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range []string{"wrong-id", "first", "first", "missing"} {
			_, err := client.DetachInterface(t.Context(), &machine.DetachInterfaceRequest{Ref: req.Ref, Name: v.Name, AttachmentId: id})
			if id == "wrong-id" && status.Code(err) != codes.AlreadyExists || id != "wrong-id" && err != nil {
				t.Fatalf("detach %s = %v", id, err)
			}
		}
	})
	client := machine.NewMachineRuntimeClient(endpointAt(t, dir))
	for _, id := range []string{"first", "missing", "wrong-id"} {
		v.AttachmentId = id
		if _, err := client.AttachInterface(t.Context(), &machine.AttachInterfaceRequest{Ref: req.Ref, Interface: v}); err == nil {
			t.Fatalf("attachment %s came back", id)
		}
	}
	v.AttachmentId = "next"
	if _, err := client.AttachInterface(t.Context(), &machine.AttachInterfaceRequest{Ref: req.Ref, Interface: v}); err != nil {
		t.Fatal(err)
	}
	got, err := client.GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id})
	if err != nil || len(got.GetMachine().GetInterfaces()) != 1 || !proto.Equal(got.Machine.Interfaces[0], v) {
		t.Fatalf("after name reuse: %d interfaces, %v", len(got.GetMachine().GetInterfaces()), err)
	}
}
