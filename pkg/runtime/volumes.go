// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
	"github.com/ectobase/ectobase/eri/eristatus"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

func (s *server) AttachVolume(ctx context.Context, req *machine.AttachVolumeRequest) (*machine.AttachVolumeResponse, error) {
	r, unlock, err := s.lockActive(ctx, req.GetRef())
	if err != nil {
		return nil, err
	}
	defer unlock()
	if req.Order == 0 {
		return nil, status.Error(codes.InvalidArgument, "volume order is required")
	}
	if req.Order < r.VolumeOrder {
		return nil, status.Error(codes.FailedPrecondition, "older volume order")
	}
	known, err := repeated(r.Spec.Volumes, req.Volume)
	if err != nil {
		return nil, err
	}
	if err := s.attach(ctx, r, volumeDevice{req.Volume}, known); err != nil {
		return nil, err
	}
	return &machine.AttachVolumeResponse{}, nil
}

func (s *server) DetachVolume(ctx context.Context, req *machine.DetachVolumeRequest) (*machine.DetachVolumeResponse, error) {
	r, unlock, err := s.lockActive(ctx, req.GetRef())
	if err != nil {
		return nil, err
	}
	defer unlock()
	if req.Order == 0 || !vmstate.ValidID(req.Name) {
		return nil, status.Error(codes.InvalidArgument, "volume name and order are required")
	}
	// Even an unsuccessful detach retires every earlier attach. A late
	// attach could otherwise open a disk that has already changed owners.
	if req.Order > r.VolumeOrder {
		r.VolumeOrder = req.Order
		if err := s.save(r.Ref.MachineId); err != nil {
			return nil, err
		}
	}
	i := slices.IndexFunc(r.Spec.Volumes, func(v *machine.Volume) bool { return v.Name == req.Name })
	if i >= 0 && req.AttachmentId != "" && req.AttachmentId != r.Spec.Volumes[i].AttachmentId {
		return nil, eristatus.Conflict("different attachment for this disk name")
	}
	d := volumeDevice{&machine.Volume{Name: req.Name}}
	if err := s.detach(ctx, r, d, i >= 0); err != nil {
		return nil, err
	}
	return &machine.DetachVolumeResponse{}, nil
}
