// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"regexp"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/eristatus"
	core "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

// Even on an offline-only host, the caller must be able to tell a
// mistaken source or target from an unsupported transfer.
func (s *server) migration(ctx context.Context, ref *machine.MachineRef, mode core.GrantMode) error {
	unlock, err := s.lock(ctx, ref.GetMachineId())
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.tracker.Use(ref.GetMachineId(), ref.GetId(), ref.GetEpoch()); err != nil {
		return err
	}
	if s.lookup(ref.Id).Mode != mode {
		return eristatus.ModeConflict("wrong grant mode for migration")
	}
	return eristatus.Unsupported("this host supports offline moves only")
}

func (s *server) PrepareMigration(ctx context.Context, req *machine.PrepareMigrationRequest) (*machine.PrepareMigrationResponse, error) {
	return nil, s.migration(ctx, req.GetRef(), core.GrantMode_GRANT_MODE_MIGRATION_TARGET)
}

var attemptID = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)

func (s *server) Migrate(ctx context.Context, req *machine.MigrateRequest) (*machine.MigrateResponse, error) {
	if req.GetTargetEndpoint() == "" || !attemptID.MatchString(req.GetAttemptId()) {
		return nil, status.Error(codes.InvalidArgument, "migration requires a target endpoint and valid attempt ID")
	}
	return nil, s.migration(ctx, req.GetRef(), core.GrantMode_GRANT_MODE_ACTIVE)
}
