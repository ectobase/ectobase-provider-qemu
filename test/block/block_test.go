// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build systemhost

// Package block_test runs inside the disposable Linux host in nix/block.py.
package block_test

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	core "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/socket"
)

func host(t *testing.T) (context.Context, machine.MachineRuntimeClient) {
	t.Helper()
	conn, err := socket.Dial("unix:///run/ectobase/eri/machine.sock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	return ctx, machine.NewMachineRuntimeClient(conn)
}

func execution() *machine.CreateMachineRequest {
	return &machine.CreateMachineRequest{
		Ref:  &machine.MachineRef{Id: "run", MachineId: "vm", Epoch: 1},
		Mode: core.GrantMode_GRANT_MODE_ACTIVE,
		Spec: &machine.MachineSpec{
			Power:     machine.Power_POWER_ON,
			Resources: &machine.Resources{CpuMillis: 1000, MemoryBytes: 128 << 20},
			Volumes: []*machine.Volume{{
				Name: "disk", BootOrder: 1, Serial: "staged",
				Device: &core.VolumeDevice{Kind: &core.VolumeDevice_BlockPath{BlockPath: "/dev/mapper/staged"}},
			}},
		},
	}
}

func TestBusy(t *testing.T) {
	ctx, c := host(t)
	req := execution()
	if _, err := c.CreateMachine(ctx, req); status.Code(err) != codes.Unavailable {
		t.Fatalf("boot with in-flight I/O = %v", err)
	}
	got, err := c.GetMachine(ctx, &machine.GetMachineRequest{Id: req.Ref.Id})
	if err != nil || got.GetMachine().GetState() != machine.MachineState_MACHINE_STATE_PENDING {
		t.Fatalf("guest with busy disk = %v, %v", got.GetMachine().GetState(), err)
	}
}

func TestReady(t *testing.T) {
	ctx, c := host(t)
	got, err := c.CreateMachine(ctx, execution())
	if err != nil || got.GetMachine().GetState() != machine.MachineState_MACHINE_STATE_RUNNING {
		t.Fatalf("guest with idle disk = %v, %v", got.GetMachine().GetState(), err)
	}
}

func TestDelete(t *testing.T) {
	ctx, c := host(t)
	if _, err := c.DeleteMachine(ctx, &machine.DeleteMachineRequest{Ref: execution().Ref}); err != nil {
		t.Fatal(err)
	}
}
