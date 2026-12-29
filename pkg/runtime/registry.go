// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"maps"
	"slices"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"
)

// One lock covers all epochs of a Machine, the unit of persistence.
// Never hold the index lock across systemd, QMP or filesystem I/O.
func (s *server) lock(ctx context.Context, owner string) (func(), error) {
	if err := s.checkRoot(); err != nil {
		return nil, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		s.mu.Lock()
		if s.failed != nil {
			err := s.failed
			s.mu.Unlock()
			return nil, err
		}
		done := s.busy[owner]
		if done == nil {
			s.busy[owner] = make(chan struct{})
			s.mu.Unlock()
			return func() {
				s.mu.Lock()
				close(s.busy[owner])
				delete(s.busy, owner)
				s.mu.Unlock()
			}, nil
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		case <-done:
		}
	}
}

// A record's reference and resources are immutable. Other fields are read and
// written only under the owner's lock.
func (s *server) lookup(id string) *record {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.machines[id]
}

func (s *server) inventory() ([]string, error) {
	if err := s.checkRoot(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.machines)), s.failed
}

func (s *server) admit(ctx context.Context, r *record, before subject.SubjectState, known bool) error {
	ref := r.Ref
	// A conflicting holder must never be told to retry on a larger host.
	// This grant stays private under the owner lock until commit.
	if err := s.tracker.Acquire(ref.MachineId, ref.Id, ref.Epoch, subject.Mode(r.Mode)); err != nil {
		return err
	}
	rollback := func(err error) error {
		s.mu.Lock()
		if s.machines[ref.Id] == r {
			delete(s.machines, ref.Id)
		}
		s.mu.Unlock()
		if !known {
			s.tracker.Forget(ref.MachineId)
			return err
		}
		if restoreErr := s.tracker.Restore(ref.MachineId, before); restoreErr != nil {
			return s.fail(status.Error(codes.Internal, "cannot roll back admission"))
		}
		return err
	}
	if err := s.reserveID(r); err != nil {
		return rollback(err)
	}
	data, err := s.encode(ref.MachineId)
	if err != nil {
		return rollback(err)
	}
	release, err := s.reserveSpace(r, len(data))
	if err != nil {
		return rollback(err)
	}
	defer release()
	if err := s.commitAdmission(ctx, ref.MachineId, before.ActiveID, data); err != nil {
		return rollback(err)
	}
	// Once the grant is durable a launch error leaves it for a retry.
	if r.Starting {
		return s.launch(ctx, r)
	}
	return nil
}

func (s *server) commitAdmission(ctx context.Context, owner, previousActive string, data []byte) error {
	// A target grant can coexist with the active holder. Only drain
	// the console of an active holder made stale by this admission.
	var prior *session
	var reason error
	if previousActive != "" {
		old := s.lookup(previousActive)
		reason = s.tracker.Use(owner, previousActive, old.Ref.Epoch)
		if reason != nil {
			prior = old.stopConsole()
			if err := s.serialIdle(ctx, old); err != nil {
				return err
			}
		}
	}
	if err := s.writeSnapshot(owner, data, true); err != nil {
		return err
	}
	if prior != nil {
		prior.reason = reason
	}
	return nil
}

func (r *record) guestMiB() int64 {
	return 1 + (r.Spec.Resources.MemoryBytes-1)/(1<<20)
}

// Charge the same ceiling enforced by systemd, including VMM overhead.
// A stopped guest still needs enough room for its next power on.
func (r *record) memoryLimit() uint64 {
	return uint64(r.guestMiB()+256) << 20
}

// The index includes both restored grants and admissions whose first
// snapshot is not yet durable. Check and insert under the same lock.
func (s *server) reserveID(r *record) error {
	ref := r.Ref
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		return status.Error(codes.Unavailable, "cannot determine host memory")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.machines[ref.Id] != nil {
		return eristatus.Conflict("execution id in use")
	}
	if _, ok := s.released[ref.Id]; ok {
		return eristatus.Conflict("execution id was deleted")
	}
	if err := validateDevices(r.Spec); err != nil {
		return err
	}
	room := info.Totalram * uint64(info.Unit)
	if r.Spec.Resources.CpuMillis > 255000 || r.memoryLimit() > room {
		return eristatus.InsufficientCapacity("guest exceeds CPU or memory limit")
	}
	room -= r.memoryLimit()
	for _, held := range s.machines {
		if held.memoryLimit() > room {
			return eristatus.InsufficientCapacity("host memory is reserved")
		}
		room -= held.memoryLimit()
	}
	s.machines[ref.Id] = r
	return nil
}

func (s *server) retire(ref *machine.MachineRef) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, owner := ref.Id, ref.MachineId
	if r := s.machines[id]; r != nil && r.Ref.MachineId != owner {
		return eristatus.Conflict("execution belongs to another machine")
	}
	if old, ok := s.released[id]; ok {
		if owner != old {
			return eristatus.Conflict("execution belonged to another machine")
		}
		return nil
	}
	s.tracker.Tombstone(owner, id)
	s.released[id] = owner
	delete(s.machines, id)
	return nil
}

func (s *server) fail(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = err
	return err
}
