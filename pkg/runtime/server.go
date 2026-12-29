// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package runtime runs QEMU guests for an ectobase computelet.
package runtime

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"google.golang.org/grpc"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase/eri/capability"
	identity "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"
)

// Manager is the subset of the systemd launcher needed on a single host.
type Manager interface {
	Start(context.Context, string, launcher.Spec) error
	Stop(context.Context, string) error
	Status(context.Context, string) (launcher.Status, error)
	List(context.Context) ([]launcher.Unit, error)
}

// Config describes one host's QEMU installation and unit manager.
type Config struct {
	StateDir string
	Manager  Manager
	QEMU     string
	Firmware string
	TCG      bool
	Units    launcher.SystemdOptions
}

type server struct {
	cfg      Config
	space    diskBudget
	failed   error
	dir      *os.File
	released map[string]string
	busy     map[string]chan struct{}
	tracker  *subject.Tracker
	mu       sync.Mutex
	machines map[string]*record
	instance string
	identity.UnimplementedIdentityServer
	machine.UnimplementedMachineRuntimeServer
}

// Register serves one host. Call the returned close function after the
// gRPC server and its handlers have stopped.
func Register(g grpc.ServiceRegistrar, cfg Config) (func(), error) {
	if cfg.Manager == nil || !filepath.IsAbs(cfg.QEMU) {
		return nil, fmt.Errorf("require a unit manager and absolute QEMU path")
	}
	dir := cfg.StateDir
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("state directory must be absolute")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lock, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	closeDir := func() { _ = lock.Close() }
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		closeDir()
		return nil, fmt.Errorf("lock state directory: %w", err)
	}
	s := &server{
		cfg: cfg, dir: lock, instance: rand.Text(),
		tracker:  subject.NewTracker(subject.NodeTier),
		released: make(map[string]string),
		busy:     make(map[string]chan struct{}),
		machines: make(map[string]*record),
	}
	if err := s.restore(); err != nil {
		closeDir()
		return nil, err
	}
	if err := s.checkUnits(); err != nil {
		closeDir()
		return nil, err
	}
	identity.RegisterIdentityServer(g, s)
	machine.RegisterMachineRuntimeServer(g, s)
	return closeDir, nil
}

func (s *server) GetInfo(context.Context, *identity.GetInfoRequest) (*identity.GetInfoResponse, error) {
	return &identity.GetInfoResponse{
		Capabilities: map[string]string{
			capability.DeviceKinds:   "DEVICE_KIND_TAP",
			capability.LiveMigration: "false",
			capability.SafeRetry:     strings.Join([]string{capability.SafeRetryCreateMachine, capability.SafeRetryUpdatePower, capability.SafeRetryAttachVolume, capability.SafeRetryAttachInterface}, ","),
		},
		Provider:        "qemu.ectobase.dev",
		Version:         "dev",
		ContractVersion: "v1alpha1",
		InstanceId:      s.instance,
		Services:        []string{identity.Identity_ServiceDesc.ServiceName, machine.MachineRuntime_ServiceDesc.ServiceName},
	}, nil
}

func (s *server) Probe(ctx context.Context, _ *identity.ProbeRequest) (*identity.ProbeResponse, error) {
	// Use a reserved launcher ID, so the heartbeat checks one round trip
	// to systemd even on an empty host and never waits on a guest's QMP.
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, err := s.cfg.Manager.Status(ctx, launcher.FreezerCheckID)
	if err == nil {
		err = s.checkRoot()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return &identity.ProbeResponse{Ready: s.failed == nil && err == nil, InstanceId: s.instance}, nil
}
