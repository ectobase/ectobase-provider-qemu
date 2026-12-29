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

func (s *server) AttachInterface(ctx context.Context, req *machine.AttachInterfaceRequest) (*machine.AttachInterfaceResponse, error) {
	r, unlock, err := s.lockActive(ctx, req.GetRef())
	if err != nil {
		return nil, err
	}
	defer unlock()
	nic := req.Interface
	if r.DetachedInterfaceIDs[nic.GetAttachmentId()] {
		return nil, eristatus.Conflict("attachment has been released")
	}
	known, err := repeated(r.Spec.Interfaces, nic)
	if err != nil {
		return nil, err
	}
	if err := s.attach(ctx, r, networkDevice{nic}, known); err != nil {
		return nil, err
	}
	return &machine.AttachInterfaceResponse{}, nil
}

func (s *server) DetachInterface(ctx context.Context, req *machine.DetachInterfaceRequest) (*machine.DetachInterfaceResponse, error) {
	r, unlock, err := s.lockActive(ctx, req.GetRef())
	if err != nil {
		return nil, err
	}
	defer unlock()
	if !vmstate.ValidID(req.Name) {
		return nil, status.Error(codes.InvalidArgument, "invalid interface name")
	}
	id := req.AttachmentId
	i := slices.IndexFunc(r.Spec.Interfaces, func(n *machine.Interface) bool { return n.Name == req.Name })
	if id == "" && i >= 0 {
		id = r.Spec.Interfaces[i].AttachmentId
	}
	if id != "" && !r.DetachedInterfaceIDs[id] {
		for _, n := range r.Spec.Interfaces {
			if n.Name != req.Name && n.AttachmentId == id {
				return nil, eristatus.Conflict("attachment belongs to a different interface")
			}
		}
		if r.DetachedInterfaceIDs == nil {
			r.DetachedInterfaceIDs = make(map[string]bool)
		}
		r.DetachedInterfaceIDs[id] = true
		if err := s.save(r.Ref.MachineId); err != nil {
			return nil, err
		}
	}
	if i >= 0 && id != r.Spec.Interfaces[i].AttachmentId {
		return nil, eristatus.Conflict("different attachment for this interface name")
	}
	d := networkDevice{&machine.Interface{Name: req.Name, AttachmentId: id}}
	if i >= 0 {
		d = networkDevice{r.Spec.Interfaces[i]}
	}
	if err := s.detach(ctx, r, d, i >= 0); err != nil {
		return nil, err
	}
	return &machine.DetachInterfaceResponse{}, nil
}
