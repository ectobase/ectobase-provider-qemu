// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/configdisk"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
	"github.com/ectobase/ectobase/eri/eristatus"
	core "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"

	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

func validateResourcesAndPower(spec *machine.MachineSpec) error {
	if spec.GetPower() != machine.Power_POWER_ON && spec.GetPower() != machine.Power_POWER_OFF {
		return status.Error(codes.InvalidArgument, "power must be ON or OFF")
	}
	if spec.GetResources().GetCpuMillis() <= 0 || spec.GetResources().GetMemoryBytes() <= 0 {
		return status.Error(codes.InvalidArgument, "cpu and memory must be positive")
	}
	return nil
}

func (s *server) CreateMachine(ctx context.Context, req *machine.CreateMachineRequest) (*machine.CreateMachineResponse, error) {
	ref, spec := req.GetRef(), req.GetSpec()
	if !vmstate.ValidID(ref.GetId()) || !vmstate.ValidID(ref.GetMachineId()) || ref.GetEpoch() < 1 {
		return nil, status.Error(codes.InvalidArgument, "invalid machine reference")
	}
	if req.Mode != core.GrantMode_GRANT_MODE_ACTIVE && req.Mode != core.GrantMode_GRANT_MODE_MIGRATION_TARGET {
		return nil, status.Error(codes.InvalidArgument, "invalid grant mode")
	}
	if err := validateResourcesAndPower(spec); err != nil {
		return nil, err
	}
	unlock, err := s.lock(ctx, ref.MachineId)
	if err != nil {
		return nil, err
	}
	defer unlock()
	// ERI checks staleness before deciding if a holder is a replay or a
	// conflict. The same snapshot lets us undo a refused new admission.
	before, _ := s.tracker.Snapshot(ref.MachineId)
	if ref.Epoch < before.Active {
		return nil, eristatus.StaleEpoch("machine has a newer active epoch")
	}
	if r := s.lookup(ref.Id); r != nil {
		if !proto.Equal(r.Ref, req.Ref) || r.Mode != req.Mode || !proto.Equal(r.Spec.GetResources(), req.Spec.GetResources()) {
			return nil, eristatus.Conflict("machine already exists with another identity or resources")
		}
		if err := s.tracker.Use(ref.MachineId, ref.Id, ref.Epoch); err != nil {
			return nil, err
		}
		got, err := s.replay(ctx, r)
		return &machine.CreateMachineResponse{Machine: got}, err
	}
	if len(spec.UserData) > configdisk.MaxUserData {
		return nil, status.Error(codes.InvalidArgument, "user data exceeds 1 MiB")
	}
	if err := validateDevices(spec); err != nil {
		return nil, err
	}
	r := &record{CreateMachineRequest: req}
	r.Starting = spec.Power == machine.Power_POWER_ON && req.Mode == core.GrantMode_GRANT_MODE_ACTIVE
	if err := s.admit(ctx, r, before); err != nil {
		return nil, err
	}
	got, err := s.observe(ctx, r)
	return &machine.CreateMachineResponse{Machine: got}, err
}

func (s *server) GetMachine(ctx context.Context, req *machine.GetMachineRequest) (*machine.GetMachineResponse, error) {
	id := req.GetId()
	r := s.lookup(id)
	if r == nil {
		if _, err := s.inventory(); err != nil {
			return nil, err
		}
		return nil, status.Error(codes.NotFound, "unknown machine")
	}
	unlock, err := s.lock(ctx, r.Ref.MachineId)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if s.lookup(id) != r {
		return nil, status.Error(codes.NotFound, "deleted machine")
	}
	got, err := s.observe(ctx, r)
	return &machine.GetMachineResponse{Machine: got}, err
}

func (s *server) ListMachines(ctx context.Context, _ *machine.ListMachinesRequest) (*machine.ListMachinesResponse, error) {
	ids, err := s.inventory()
	if err != nil {
		return nil, err
	}
	out := &machine.ListMachinesResponse{}
	for _, id := range ids {
		got, err := s.GetMachine(ctx, &machine.GetMachineRequest{Id: id})
		if status.Code(err) == codes.NotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		out.Machines = append(out.Machines, got.Machine)
	}
	return out, nil
}

func (s *server) DeleteMachine(ctx context.Context, req *machine.DeleteMachineRequest) (*machine.DeleteMachineResponse, error) {
	id, owner := req.GetRef().GetId(), req.GetRef().GetMachineId()
	if !vmstate.ValidID(id) || !vmstate.ValidID(owner) {
		return nil, status.Error(codes.InvalidArgument, "invalid machine reference")
	}
	unlock, err := s.lock(ctx, owner)
	if err != nil {
		return nil, err
	}
	defer unlock()
	r := s.lookup(id)
	if r != nil && r.Ref.MachineId != owner {
		return nil, eristatus.Conflict("machine belongs to another owner")
	}
	if r != nil && r.Mode == core.GrantMode_GRANT_MODE_ACTIVE {
		if r.Spec.Power == machine.Power_POWER_ON || r.Stopping {
			if err := s.stop(ctx, id); err != nil {
				return nil, err
			}
		}
		if err := s.removeGuest(id); err != nil {
			return nil, status.Error(codes.Unavailable, "remove guest directory")
		}
	}
	if err := s.retire(req.Ref); err != nil {
		return nil, err
	}
	var old *session
	if r != nil {
		old = r.stopConsole()
	}
	if err := s.save(owner); err != nil {
		return nil, err
	}
	if old != nil {
		old.reason = status.Error(codes.NotFound, "machine deleted")
	}
	return &machine.DeleteMachineResponse{}, nil
}

// Keep the epoch check and the operation under the same owner lock.
func (s *server) lockActive(ctx context.Context, ref *machine.MachineRef) (*record, func(), error) {
	unlock, err := s.lock(ctx, ref.GetMachineId())
	if err != nil {
		return nil, nil, err
	}
	if err := s.tracker.Use(ref.GetMachineId(), ref.GetId(), ref.GetEpoch()); err != nil {
		unlock()
		return nil, nil, err
	}
	r := s.lookup(ref.Id)
	if r.Mode == core.GrantMode_GRANT_MODE_MIGRATION_TARGET {
		unlock()
		return nil, nil, eristatus.ModeConflict("machine is a migration target")
	}
	return r, unlock, nil
}

func (s *server) UpdatePower(ctx context.Context, req *machine.UpdatePowerRequest) (*machine.UpdatePowerResponse, error) {
	r, unlock, err := s.lockActive(ctx, req.GetRef())
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := r.checkPower(req); err != nil {
		return nil, err
	}
	id := r.Ref.Id
	if r.Spec.Power == machine.Power_POWER_ON {
		st, err := s.unit(ctx, id)
		if err != nil {
			return nil, err
		}
		if st.State != launcher.Running && !r.Starting {
			return nil, status.Error(codes.FailedPrecondition, "QEMU has exited, delete this execution")
		}
	}
	if r.Stopping && req.Power == machine.Power_POWER_ON {
		if err := s.stop(ctx, id); err != nil {
			return nil, err
		}
		r.stopped()
	}
	changed := req.Power != r.Spec.Power
	if changed || req.Generation > r.Generation {
		r.setPower(req)
		if err := s.save(r.Ref.MachineId); err != nil {
			return nil, err
		}
	}
	if r.Stopping {
		if err := s.stop(ctx, id); err != nil {
			return nil, err
		}
		r.stopped()
		if err := s.save(r.Ref.MachineId); err != nil {
			return nil, err
		}
	} else if changed {
		if err := s.launch(ctx, r); err != nil {
			return nil, err
		}
	}
	got, err := s.replay(ctx, r)
	return &machine.UpdatePowerResponse{Machine: got}, err
}

func (r *record) checkPower(req *machine.UpdatePowerRequest) error {
	if req.Power != machine.Power_POWER_ON && req.Power != machine.Power_POWER_OFF || req.Generation < 0 {
		return status.Error(codes.InvalidArgument, "invalid power or generation")
	}
	if req.Generation > 0 {
		if req.Generation < r.Generation {
			return status.Error(codes.FailedPrecondition, "older power generation")
		}
		if req.Generation == r.Generation && req.Power != r.NumberedPower {
			return eristatus.Conflict("power changed at the same generation")
		}
	}
	return nil
}

// An unordered request can change desired power, but cannot change the
// answer to a replay of a numbered request.
func (r *record) setPower(req *machine.UpdatePowerRequest) {
	if req.Generation > r.Generation {
		r.Generation, r.NumberedPower = req.Generation, req.Power
	}
	if req.Power != r.Spec.Power {
		r.Spec.Power = req.Power
		r.Starting = req.Power == machine.Power_POWER_ON
		r.Stopping = req.Power == machine.Power_POWER_OFF
	}
}
