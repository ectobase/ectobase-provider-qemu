// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/ectobase/ectobase/eri/eristatus"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

type attachment interface {
	proto.Message
	GetName() string
	GetAttachmentId() string
}

// An attachment ID is immutable. A repeat can arrive even when there
// are no free ports, so check the existing devices before capacity.
func repeated[T attachment](devices []T, want T) (bool, error) {
	for _, d := range devices {
		if d.GetName() == want.GetName() || d.GetAttachmentId() != "" && d.GetAttachmentId() == want.GetAttachmentId() {
			if !proto.Equal(d, want) {
				return false, eristatus.Conflict("device name or attachment in use")
			}
			return true, nil
		}
	}
	return false, nil
}

// A device has a guest-visible PCI function and a host backend. The two
// can have different lifetimes across a crash or guest-assisted eject.
type device interface {
	key() string
	identity() (property, value string)
	addTo(*machine.MachineSpec)
	removeFrom(*machine.MachineSpec)
	plug(context.Context, *monitor, int) error
	release(*monitor, int) error
}

// A QOM path identifies a slot by name. Check the guest-visible identity
// too before crediting an earlier device_add to this request.
func (m *monitor) confirm(d device) error {
	property, want := d.identity()
	if want == "" {
		return nil
	}
	var actual string
	if err := m.execute("qom-get", map[string]any{"path": "/machine/peripheral/" + d.key(), "property": property}, &actual); err != nil {
		return status.Errorf(codes.Unavailable, "inspect device identity: %v", err)
	}
	if actual != want {
		return eristatus.Conflict("guest device has a different identity")
	}
	return nil
}

func (m *monitor) ensureDevice(ctx context.Context, d device, port int, present bool) error {
	if present {
		return m.confirm(d)
	}
	// A previous attempt can have created a backend without a frontend.
	if err := d.release(m, port); err != nil {
		return err
	}
	return d.plug(ctx, m, port)
}

func (r *record) devices() []device {
	var out []device
	for _, v := range orderedVolumes(r.Spec.Volumes) {
		out = append(out, volumeDevice{v})
	}
	for _, n := range r.Spec.Interfaces {
		out = append(out, networkDevice{n})
	}
	return out
}

func (r *record) forget(d device) {
	delete(r.PendingAdds, d.key())
	delete(r.PendingEjects, d.key())
	delete(r.Ports, d.key())
	d.removeFrom(r.Spec)
}

// A crash can separate device_add from the write that confirms it. Take
// QEMU's answer before publishing an attachment or freeing its port.
func (s *server) settlePlugs(r *record, m *monitor) error {
	if len(r.PendingAdds) == 0 {
		return nil
	}
	attached, err := m.peripherals()
	if err != nil {
		return err
	}
	var absent []device
	for _, d := range r.devices() {
		if !r.PendingAdds[d.key()] {
			continue
		}
		if attached[d.key()] {
			if err := m.confirm(d); err != nil {
				return status.Error(codes.Unavailable, "cannot confirm attached device")
			}
		} else {
			if err := d.release(m, r.Ports[d.key()]); err != nil {
				return err
			}
			absent = append(absent, d)
		}
	}
	for _, d := range absent {
		r.forget(d)
	}
	r.PendingAdds = nil
	return s.save(r.Ref.MachineId)
}

// Until the first snapshot succeeds, no command can have reached QEMU.
// A definite space refusal leaves both the inventory and the port free.
func (s *server) recordAttachment(r *record, d device, next *machine.MachineSpec) error {
	r.Spec.Volumes, r.Spec.Interfaces = next.Volumes, next.Interfaces
	if r.Spec.Power == machine.Power_POWER_ON {
		if r.PendingAdds == nil {
			r.PendingAdds = make(map[string]bool)
		}
		r.PendingAdds[d.key()] = true
		r.port(d.key())
	}
	data, err := s.encode(r.Ref.MachineId)
	if err == nil {
		err = s.writeSnapshot(r.Ref.MachineId, data, true)
	}
	if err != nil {
		r.forget(d)
	}
	return err
}

func (s *server) attach(ctx context.Context, r *record, d device, known bool) error {
	if r.Stopping || r.PendingEjects[d.key()] {
		return status.Error(codes.Unavailable, "guest is stopping or ejecting this device")
	}
	next := &machine.MachineSpec{Volumes: r.Spec.Volumes, Interfaces: r.Spec.Interfaces}
	if !known {
		d.addTo(next)
		if err := validateDevices(next); err != nil {
			return err
		}
	}
	if r.Spec.Power == machine.Power_POWER_OFF {
		if known {
			return nil
		}
		return s.recordAttachment(r, d, next)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	m, state, err := s.deviceMonitor(ctx, r)
	if err != nil {
		return err
	}
	if m == nil {
		return status.Error(codes.FailedPrecondition, "guest is not running")
	}
	defer m.close()
	if state != "running" {
		return status.Error(codes.Unavailable, "guest is starting")
	}
	attached, err := m.peripherals()
	if err != nil {
		return err
	}
	if attached[d.key()] && !known {
		return eristatus.Conflict("device exists without a matching attachment")
	}
	if !known {
		if err := s.recordAttachment(r, d, next); err != nil {
			return err
		}
	}
	if err := m.ensureDevice(ctx, d, r.port(d.key()), attached[d.key()]); err != nil {
		return err
	}
	if r.PendingAdds[d.key()] {
		delete(r.PendingAdds, d.key())
		return s.save(r.Ref.MachineId)
	}
	return nil
}

func (s *server) detach(ctx context.Context, r *record, d device, known bool) error {
	if r.Stopping {
		return status.Error(codes.Unavailable, "guest is stopping")
	}
	if r.Spec.Power == machine.Power_POWER_ON {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		m, state, err := s.deviceMonitor(ctx, r)
		if err != nil {
			return err
		}
		if m != nil {
			defer m.close()
			if state == "prelaunch" {
				// No guest has executed to answer an eject. Discard the
				// paused unit and leave the grant pending for a retry.
				r.Starting = true
				if err := s.save(r.Ref.MachineId); err != nil {
					return err
				}
				if err := s.stop(ctx, r.Ref.Id); err != nil {
					return err
				}
				r.stopped()
			} else if err := s.eject(r, m, d, known); err != nil {
				return err
			}
		}
	}
	if !known {
		return nil
	}
	r.forget(d)
	return s.save(r.Ref.MachineId)
}

func (s *server) eject(r *record, m *monitor, d device, known bool) error {
	if known && !r.PendingEjects[d.key()] {
		r.markForEject(d.key())
		if err := s.save(r.Ref.MachineId); err != nil {
			return err
		}
	}
	// Check the VMM even when our own record says nothing was plugged.
	if err := m.unplug(d.key()); err != nil {
		return err
	}
	return d.release(m, r.Ports[d.key()])
}
