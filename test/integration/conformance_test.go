// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration && conformance

package integration_test

import (
	"context"
	"sync"
	"testing"

	"google.golang.org/grpc"

	"github.com/ectobase/ectobase/eri/conformance"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

// The upstream suite includes live migration. The offline subset is
// selected in the Makefile, keeping the complete suite runnable too.
func TestMachineRuntime(t *testing.T) {
	source, target := startHost(t, tapSetup), newHost(t)
	var delayed *heldCreate
	conformance.MachineRuntime(t, conformance.MachineFixture{
		Source: func(*testing.T) grpc.ClientConnInterface {
			if delayed != nil {
				return delayed
			}
			return source.conn
		},
		HoldCreate: func(t *testing.T, id string) (<-chan struct{}, func()) {
			c := &heldCreate{ClientConnInterface: source.conn, id: id, arrived: make(chan struct{}), release: make(chan struct{})}
			delayed = c
			t.Cleanup(func() { delayed = nil })
			return c.arrived, sync.OnceFunc(func() { close(c.release) })
		},
		Target:    func(*testing.T) grpc.ClientConnInterface { return target.conn },
		NewSpec:   func(*testing.T) *machine.MachineSpec { return poweredOn().Spec },
		NewVolume: bootDisk,
		NewInterface: func(t *testing.T, name string) *machine.Interface {
			return stagedTap(name, "eqtest0", "02:00:00:00:11:01")
		},
		Disks:          source.disks,
		PlugUnrecorded: source.plugUnrecorded,
		ConsoleSpec: func(t *testing.T) *machine.MachineSpec {
			spec := poweredOn().Spec
			v := bootDisk(t, "console")
			v.BootOrder = 1
			spec.Volumes = []*machine.Volume{v}
			return spec
		},
		VolumeSlots: 28,
		Restart:     source.crash,
	})
}

// Hold a real Create at the client transport while Delete overtakes it.
type heldCreate struct {
	grpc.ClientConnInterface
	id               string
	arrived, release chan struct{}
	once             sync.Once
}

func (c *heldCreate) Invoke(ctx context.Context, method string, req, resp any, opts ...grpc.CallOption) error {
	if r, ok := req.(*machine.CreateMachineRequest); ok && r.Ref.Id == c.id {
		c.once.Do(func() { close(c.arrived) })
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.release:
		}
	}
	return c.ClientConnInterface.Invoke(ctx, method, req, resp, opts...)
}
