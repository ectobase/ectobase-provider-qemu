// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/configdisk"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	core "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

func (s *server) vmDir(id string) string { return filepath.Join(s.root(), "vm", id) }

// QEMU binds relative to the unit directory. Dial through the directory
// we keep locked so even a long --state-dir fits Linux's sockaddr_un.
func (s *server) guestSocket(id, name string) string {
	return filepath.Join(s.vmDir(id), name)
}

func (s *server) unit(ctx context.Context, id string) (launcher.Status, error) {
	st, err := s.cfg.Manager.Status(ctx, id)
	if err != nil || (st.State != launcher.Unknown && st.Stamp != s.dir.Name()) {
		return launcher.Status{}, status.Error(codes.Unavailable, "cannot confirm ownership of QEMU unit")
	}
	return st, nil
}

func (s *server) launch(ctx context.Context, r *record) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	id := r.Ref.Id
	dir := s.vmDir(id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return status.Error(codes.Unavailable, "cannot prepare VM directory")
	}
	res := r.Spec.Resources
	cpus := 1 + (res.CpuMillis-1)/1000
	accel, cpu := "kvm", "host"
	if s.cfg.TCG {
		accel, cpu = "tcg", "max"
	}
	args := []string{s.cfg.QEMU, "-nodefaults", "-display", "none", "-machine", "q35,accel=" + accel, "-cpu", cpu,
		"-smp", strconv.FormatInt(cpus, 10), "-m", strconv.FormatInt(r.guestMiB(), 10),
		"-S", "-serial", "unix:serial.sock,server=on,wait=off", "-qmp", "unix:qmp.sock,server=on,wait=off"}
	if s.cfg.Firmware != "" {
		args = append(args, "-bios", s.cfg.Firmware)
	}
	args = rootPorts(args)
	if len(r.Spec.UserData) > 0 {
		meta := configdisk.Meta{InstanceID: r.Ref.MachineId, Hostname: r.Ref.MachineId}
		if err := (configdisk.Builder{}).Build(ctx, filepath.Join(dir, "seed.img"), r.Spec.UserData, meta); err != nil {
			return status.Error(codes.Unavailable, "cannot create config disk")
		}
		args = append(args, "-drive", "if=none,id=seed,file=seed.img,format=raw,readonly=on", "-device", "virtio-blk-pci,drive=seed,id=config-disk,serial=seed")
	}
	unit := launcher.Spec{Argv: args, Dir: filepath.Join(s.dir.Name(), "vm", id), Stamp: s.dir.Name(), Limits: launcher.Limits{
		CPUQuota: time.Duration(res.CpuMillis) * time.Millisecond, MemoryMax: r.memoryLimit(),
	}}
	if !s.cfg.Units.User {
		unit.Sandbox = &launcher.Sandbox{WritablePaths: []string{unit.Dir}}
		if !s.cfg.TCG {
			unit.Sandbox.Devices = []string{"/dev/kvm"}
		}
	}
	r.Ports = nil
	for _, d := range r.devices() {
		r.port(d.key())
	}
	if err := s.save(r.Ref.MachineId); err != nil {
		return err
	}
	if err := s.cfg.Manager.Start(ctx, id, unit); err != nil {
		return status.Errorf(codes.Unavailable, "start QEMU unit: %v", err)
	}
	m, err := connect(ctx, s.guestSocket(id, "qmp.sock"))
	if err != nil {
		return status.Errorf(codes.Unavailable, "connect to QEMU: %v", err)
	}
	defer m.close()
	return s.boot(ctx, r, m)
}

// Only an explicit retry of an active execution can complete a boot.
// A state query, a process restart or a migration target never does.
func (s *server) replay(ctx context.Context, r *record) (*machine.Machine, error) {
	got, err := s.observe(ctx, r)
	if err != nil || got.State != machine.MachineState_MACHINE_STATE_PENDING || r.Spec.Power != machine.Power_POWER_ON {
		return got, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	st, err := s.unit(ctx, r.Ref.Id)
	if err != nil {
		return nil, err
	}
	if st.State == launcher.Running {
		m, err := connect(ctx, s.guestSocket(r.Ref.Id, "qmp.sock"))
		if err != nil {
			return nil, status.Errorf(codes.Unavailable, "inspect pending guest: %v", err)
		}
		err = s.boot(ctx, r, m)
		m.close()
		if err != nil {
			return nil, err
		}
	} else if r.Starting {
		if st.State == launcher.Exited {
			if err := s.stop(ctx, r.Ref.Id); err != nil {
				return nil, err
			}
		}
		if err := s.launch(ctx, r); err != nil {
			return nil, err
		}
	}
	return s.observe(ctx, r)
}

func (s *server) boot(ctx context.Context, r *record, m *monitor) error {
	if state, err := m.state(); err != nil || state != "prelaunch" || r.Mode != core.GrantMode_GRANT_MODE_ACTIVE {
		return status.Error(codes.Unavailable, "cannot confirm a paused initial boot")
	}
	devices, err := m.peripherals()
	if err != nil {
		return err
	}
	for _, d := range r.devices() {
		if r.PendingEjects[d.key()] {
			return status.Error(codes.Unavailable, "device is being ejected")
		}
		if err := m.ensureDevice(ctx, d, r.port(d.key()), devices[d.key()]); err != nil {
			return err
		}
	}
	// Once cont may have reached QEMU, an absent VMM means lost state.
	// An observed prelaunch on this exact unit can still settle a retry.
	r.Starting = false
	if err := s.save(r.Ref.MachineId); err != nil {
		return err
	}
	if err := m.execute("cont", nil, nil); err != nil {
		return status.Errorf(codes.Unavailable, "start guest: %v", err)
	}
	return nil
}

func (s *server) observe(ctx context.Context, r *record) (*machine.Machine, error) {
	out := &machine.Machine{Ref: r.Ref, Mode: r.Mode, VolumeOrder: r.VolumeOrder, Volumes: r.Spec.Volumes, Interfaces: r.Spec.Interfaces, Power: machine.Power_POWER_OFF, State: machine.MachineState_MACHINE_STATE_STOPPED}
	if r.Mode == core.GrantMode_GRANT_MODE_MIGRATION_TARGET {
		out.State = machine.MachineState_MACHINE_STATE_AWAITING_MIGRATION
		return out, nil
	}
	if r.Spec.Power == machine.Power_POWER_OFF && !r.Stopping {
		return out, nil
	}
	id := r.Ref.Id
	st, err := s.unit(ctx, id)
	if err != nil {
		return nil, err
	}
	if st.State != launcher.Running {
		if r.Stopping {
			if err := s.finishStop(ctx, r, st); err != nil {
				return nil, err
			}
			out.Volumes, out.Interfaces = r.Spec.Volumes, r.Spec.Interfaces
			return out, nil
		}
		if r.Starting {
			out.State, out.Power = machine.MachineState_MACHINE_STATE_PENDING, machine.Power_POWER_UNSPECIFIED
			return out, nil
		}
		if len(r.PendingAdds)+len(r.PendingEjects) > 0 {
			r.stopped()
			if err := s.save(r.Ref.MachineId); err != nil {
				return nil, err
			}
			out.Volumes, out.Interfaces = r.Spec.Volumes, r.Spec.Interfaces
		}
		out.State = machine.MachineState_MACHINE_STATE_TERMINATED
		out.ExecutionState = machine.ExecutionState_EXECUTION_STATE_LOST
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	m, err := connect(ctx, s.guestSocket(id, "qmp.sock"))
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "inspect QEMU: %v", err)
	}
	defer m.close()
	state, err := m.state()
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "query QEMU: %v", err)
	}
	switch state {
	case "running":
		if err := s.settlePlugs(r, m); err != nil {
			return nil, err
		}
		out.Volumes, out.Interfaces = r.Spec.Volumes, r.Spec.Interfaces
		out.State, out.Power = machine.MachineState_MACHINE_STATE_RUNNING, machine.Power_POWER_ON
	case "prelaunch":
		out.State, out.Power = machine.MachineState_MACHINE_STATE_PENDING, machine.Power_POWER_UNSPECIFIED
	default:
		return nil, status.Error(codes.Unavailable, fmt.Sprintf("QEMU is %s", state))
	}
	return out, nil
}

func (s *server) stop(ctx context.Context, id string) error {
	if _, err := s.unit(ctx, id); err != nil {
		return err
	}
	if err := s.cfg.Manager.Stop(ctx, id); err != nil {
		return status.Errorf(codes.Unavailable, "stop QEMU: %v", err)
	}
	return nil
}

// A stop reply can be lost after the last task exits. Finish the
// recorded operation without relying on the caller to repeat power off.
func (s *server) finishStop(ctx context.Context, r *record, st launcher.Status) error {
	if st.State == launcher.Running {
		return nil
	}
	if st.State == launcher.Exited {
		if err := s.stop(ctx, r.Ref.Id); err != nil {
			return err
		}
	}
	r.stopped()
	return s.save(r.Ref.MachineId)
}
