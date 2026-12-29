// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/ectobase/ectobase/eri/eristatus"

	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	core "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-qemu/pkg/runtime"
	"github.com/ectobase/ectobase/eri/capability"
	"github.com/ectobase/ectobase/eri/conformance"
	identity "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

// Stopped-machine tests have no systemd or VMM. Live guests run against
// the executable and the real host in test/integration.
type emptyHost struct{}

func (emptyHost) List(context.Context) ([]launcher.Unit, error) { return nil, nil }
func (emptyHost) Status(context.Context, string) (launcher.Status, error) {
	return launcher.Status{}, nil
}
func (emptyHost) Start(context.Context, string, launcher.Spec) error {
	return status.Error(codes.Unavailable, "no VMM on test host")
}
func (emptyHost) Stop(context.Context, string) error { return nil }

func stoppedConfig(dir string) runtime.Config {
	return runtime.Config{StateDir: dir, Manager: emptyHost{}, QEMU: "/usr/bin/qemu-system-x86_64"}
}

func endpoint(t *testing.T) *grpc.ClientConn {
	return endpointAt(t, t.TempDir())
}

func endpointAt(t *testing.T, dir string) *grpc.ClientConn {
	t.Helper()
	return endpointWith(t, stoppedConfig(dir))
}

func endpointWith(t *testing.T, cfg runtime.Config) *grpc.ClientConn {
	t.Helper()
	server := grpc.NewServer()
	closeDir, err := runtime.Register(server, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeDir)
	listener := bufconn.Listen(1 << 20)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///runtime",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestIdentity(t *testing.T) {
	conn := endpoint(t)
	conformance.Identity(t, conformance.IdentityFixture{
		Dial:     func(*testing.T) grpc.ClientConnInterface { return conn },
		Services: []string{identity.Identity_ServiceDesc.ServiceName, machine.MachineRuntime_ServiceDesc.ServiceName},
	})
}

type managerWithOutage struct {
	emptyHost
	down atomic.Bool
}

func (m *managerWithOutage) Status(ctx context.Context, id string) (launcher.Status, error) {
	if m.down.Load() {
		return launcher.Status{}, context.DeadlineExceeded
	}
	return m.emptyHost.Status(ctx, id)
}

func (m *managerWithOutage) List(ctx context.Context) ([]launcher.Unit, error) {
	if m.down.Load() {
		return nil, context.DeadlineExceeded
	}
	return m.emptyHost.List(ctx)
}

func TestProbeFollowsUnitManagerAvailability(t *testing.T) {
	manager := &managerWithOutage{}
	cfg := stoppedConfig(t.TempDir())
	cfg.Manager = manager
	client := identity.NewIdentityClient(endpointWith(t, cfg))
	for _, down := range []bool{false, true, false} {
		manager.down.Store(down)
		got, err := client.Probe(t.Context(), &identity.ProbeRequest{})
		if err != nil || got.GetReady() == down {
			t.Errorf("manager down %t: probe = %v, %v", down, got, err)
		}
	}
}

func create(id string) *machine.CreateMachineRequest {
	return &machine.CreateMachineRequest{
		Ref:  &machine.MachineRef{Id: id, MachineId: "vm", Epoch: 1},
		Mode: core.GrantMode_GRANT_MODE_ACTIVE,
		Spec: &machine.MachineSpec{
			Resources: &machine.Resources{CpuMillis: 1000, MemoryBytes: 128 << 20},
			Power:     machine.Power_POWER_OFF,
		},
	}
}

func TestCreateOff(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	req := create("first")
	want := &machine.Machine{Ref: req.Ref, Mode: req.Mode, State: machine.MachineState_MACHINE_STATE_STOPPED, Power: machine.Power_POWER_OFF}
	created, err := client.CreateMachine(t.Context(), req)
	if err != nil || !proto.Equal(created.GetMachine(), want) {
		t.Fatalf("create = %v, %v, want %v", created.GetMachine().GetState(), err, want.GetState())
	}
	got, err := client.GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id})
	if err != nil || !proto.Equal(got.GetMachine(), want) {
		t.Fatalf("get = %v, %v, want %v", got.GetMachine().GetState(), err, want.GetState())
	}
	list, err := client.ListMachines(t.Context(), &machine.ListMachinesRequest{})
	if err != nil || len(list.GetMachines()) != 1 || !proto.Equal(list.Machines[0], want) {
		t.Fatalf("list of the stopped machine has %d entries, err = %v", len(list.GetMachines()), err)
	}
}

func TestCreateIdentity(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	req := create("first")
	req.Spec.UserData = make([]byte, 1<<20)
	first, err := client.CreateMachine(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	req.Spec.UserData = append(req.Spec.UserData, 1)
	req.Spec.Power = machine.Power_POWER_ON
	req.Spec.Volumes = []*machine.Volume{{Name: "never-open"}}
	req.Spec.Interfaces = []*machine.Interface{{Name: "missing"}}
	again, err := client.CreateMachine(t.Context(), req)
	if err != nil || !proto.Equal(again, first) {
		t.Fatalf("repeat changes the first creation, err = %v", err)
	}
	for name, change := range map[string]func(*machine.CreateMachineRequest){
		"resources": func(r *machine.CreateMachineRequest) { r.Spec.Resources.MemoryBytes++ },
		"owner":     func(r *machine.CreateMachineRequest) { r.Ref.MachineId = "other" },
		"epoch":     func(r *machine.CreateMachineRequest) { r.Ref.Epoch++ },
		"mode":      func(r *machine.CreateMachineRequest) { r.Mode = core.GrantMode_GRANT_MODE_MIGRATION_TARGET },
	} {
		other := proto.CloneOf(req)
		change(other)
		if _, err := client.CreateMachine(t.Context(), other); eristatus.Reason(err) != eristatus.ReasonConflict || status.Code(err) != codes.AlreadyExists {
			t.Errorf("changed %s = %v, want CONFLICT", name, err)
		}
	}
}

func TestInvalidCreateLeavesNoMachine(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	for name, change := range map[string]func(*machine.CreateMachineRequest){
		"no ref":       func(r *machine.CreateMachineRequest) { r.Ref = nil },
		"bad id":       func(r *machine.CreateMachineRequest) { r.Ref.Id = "../vm" },
		"no owner":     func(r *machine.CreateMachineRequest) { r.Ref.MachineId = "" },
		"epoch":        func(r *machine.CreateMachineRequest) { r.Ref.Epoch = 0 },
		"mode":         func(r *machine.CreateMachineRequest) { r.Mode = 99 },
		"no spec":      func(r *machine.CreateMachineRequest) { r.Spec = nil },
		"no resources": func(r *machine.CreateMachineRequest) { r.Spec.Resources = nil },
		"cpu":          func(r *machine.CreateMachineRequest) { r.Spec.Resources.CpuMillis = -1 },
		"memory":       func(r *machine.CreateMachineRequest) { r.Spec.Resources.MemoryBytes = 0 },
		"power":        func(r *machine.CreateMachineRequest) { r.Spec.Power = machine.Power_POWER_UNSPECIFIED },
		"oversize":     func(r *machine.CreateMachineRequest) { r.Spec.UserData = make([]byte, 1<<20+1) },
	} {
		req := create("bad")
		req.Ref.Epoch = 2
		change(req)
		if _, err := client.CreateMachine(t.Context(), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s = %v, want InvalidArgument", name, err)
		}
	}
	list, err := client.ListMachines(t.Context(), &machine.ListMachinesRequest{})
	if err != nil || len(list.GetMachines()) != 0 {
		t.Fatalf("machines after rejection = %d, err = %v", len(list.GetMachines()), err)
	}
	if _, err := client.CreateMachine(t.Context(), create("ok")); err != nil {
		t.Fatalf("refused request took the higher epoch, %v", err)
	}
}

func TestOnlyOneActiveHolderPerEpoch(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	current := create("current")
	current.Ref.Epoch = 2
	if _, err := client.CreateMachine(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	for epoch, reason := range map[int64]string{1: eristatus.ReasonStaleEpoch, 2: eristatus.ReasonConflict} {
		other := create("other")
		other.Ref.Epoch = epoch
		if _, err := client.CreateMachine(t.Context(), other); eristatus.Reason(err) != reason {
			t.Errorf("epoch %d = %v, want %s", epoch, err, reason)
		}
	}
}

func TestStaleCreatePrecedesConflict(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	earlier, current := create("earlier"), create("current")
	current.Ref.Epoch = 2
	for _, req := range []*machine.CreateMachineRequest{earlier, current} {
		if _, err := client.CreateMachine(t.Context(), req); err != nil {
			t.Fatal(err)
		}
	}
	earlier.Spec.Resources.CpuMillis++
	for _, req := range []*machine.CreateMachineRequest{create("current"), earlier} {
		if _, err := client.CreateMachine(t.Context(), req); eristatus.Reason(err) != eristatus.ReasonStaleEpoch {
			t.Errorf("stale retry of %s: %v", req.Ref.Id, err)
		}
	}
}

func TestGrantConflictPrecedesCapacity(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	active := create("active")
	if _, err := client.CreateMachine(t.Context(), active); err != nil {
		t.Fatal(err)
	}
	large, many := create("large"), create("many")
	large.Spec.Resources.CpuMillis = 255001
	for i := range 29 {
		many.Spec.Volumes = append(many.Spec.Volumes, rawDisk("d"+strconv.Itoa(i)))
	}
	for _, req := range []*machine.CreateMachineRequest{large, many} {
		if _, err := client.CreateMachine(t.Context(), req); eristatus.Reason(err) != eristatus.ReasonConflict {
			t.Errorf("occupied epoch for %s: %v, want CONFLICT", req.Ref.Id, err)
		}
	}
	if _, err := client.DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: active.Ref}); err != nil {
		t.Fatal(err)
	}
	active.Spec.Resources.MemoryBytes = 1 << 62
	if _, err := client.CreateMachine(t.Context(), active); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Errorf("retired ID: %v, want CONFLICT", err)
	}
}

func TestDeleteSupersedesLateCreate(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	for _, id := range []string{"before", "after"} {
		req := create(id)
		if id == "after" {
			if _, err := client.CreateMachine(t.Context(), req); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			if _, err := client.DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: req.Ref}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := client.GetMachine(t.Context(), &machine.GetMachineRequest{Id: id}); status.Code(err) != codes.NotFound {
			t.Errorf("deleted id %s still visible, err = %v", id, err)
		}
		for _, owner := range []string{"vm", "unrelated"} {
			req.Ref.MachineId = owner
			if _, err := client.CreateMachine(t.Context(), req); eristatus.Reason(err) != eristatus.ReasonConflict {
				t.Errorf("late creation of %s as %s = %v, want CONFLICT", id, owner, err)
			}
		}
	}
}

func TestRestartKeepsMachinesAndEpochs(t *testing.T) {
	dir := t.TempDir()
	first, second := create("first"), create("second")
	second.Ref.Epoch = 2
	var instance string
	t.Run("before", func(t *testing.T) {
		conn := endpointAt(t, dir)
		info, err := identity.NewIdentityClient(conn).GetInfo(t.Context(), &identity.GetInfoRequest{})
		if err != nil {
			t.Fatal(err)
		}
		instance = info.InstanceId
		client := machine.NewMachineRuntimeClient(conn)
		for _, req := range []*machine.CreateMachineRequest{first, second} {
			if _, err := client.CreateMachine(t.Context(), req); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := client.DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: first.Ref}); err != nil {
			t.Fatal(err)
		}
	})
	conn := endpointAt(t, dir)
	info, err := identity.NewIdentityClient(conn).GetInfo(t.Context(), &identity.GetInfoRequest{})
	if err != nil || info.GetInstanceId() == instance || info.GetProvider() != "qemu.ectobase.dev" {
		t.Fatalf("restarted provider = %v, %v", info, err)
	}
	client := machine.NewMachineRuntimeClient(conn)
	got, err := client.ListMachines(t.Context(), &machine.ListMachinesRequest{})
	if err != nil || len(got.GetMachines()) != 1 || !proto.Equal(got.Machines[0].Ref, second.Ref) {
		t.Fatalf("inventory after restart = %d machines, %v", len(got.GetMachines()), err)
	}
	if _, err := client.CreateMachine(t.Context(), first); eristatus.Reason(err) != eristatus.ReasonStaleEpoch {
		t.Errorf("superseded create = %v, want STALE_EPOCH", err)
	}
}

func TestDeleteChecksOwner(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	req := create("first")
	if _, err := client.CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []*machine.MachineRef{
		{Id: "first", MachineId: "other", Epoch: 1},
		{Id: "absent", MachineId: ".", Epoch: 1},
	} {
		if _, err := client.DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: ref}); err == nil {
			t.Errorf("delete with mismatched or invalid ref %v succeeded", ref)
		}
	}
	if _, err := client.GetMachine(t.Context(), &machine.GetMachineRequest{Id: "first"}); err != nil {
		t.Fatal(err)
	}
}

func TestOneWriterPerStateDirectory(t *testing.T) {
	dir := t.TempDir()
	endpointAt(t, dir)
	if _, err := runtime.Register(grpc.NewServer(), stoppedConfig(dir)); err == nil {
		t.Fatal("two runtimes can change the same machines")
	}
}

func TestFailedWriteDoesNotAcknowledgeAReplay(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	conn := endpointAt(t, dir)
	// Lose the mount between registration and creation.
	if err := os.Rename(dir, filepath.Join(filepath.Dir(dir), "unmounted")); err != nil {
		t.Fatal(err)
	}
	client := machine.NewMachineRuntimeClient(conn)
	for range 2 {
		if _, err := client.CreateMachine(t.Context(), create("first")); status.Code(err) != codes.Unavailable {
			t.Errorf("creation without durable state = %v, want Unavailable", err)
		}
	}
	probe, err := identity.NewIdentityClient(conn).Probe(t.Context(), &identity.ProbeRequest{})
	if err != nil || probe.GetReady() {
		t.Fatalf("probe = %v, %v", probe, err)
	}
}

func TestDeleteRequiresOriginalStateDirectory(t *testing.T) {
	root := t.TempDir()
	dir, saved := filepath.Join(root, "state"), filepath.Join(root, "original")
	conn := endpointAt(t, dir)
	client := machine.NewMachineRuntimeClient(conn)
	req := create("first")
	req.Spec.UserData = []byte("only in the original snapshot")
	if _, err := client.CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	// A lost mount can expose a writable directory at the same path.
	if err := os.Rename(dir, saved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := client.DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: req.Ref}); status.Code(err) != codes.Unavailable {
		t.Errorf("delete without the original disk: %v", err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Errorf("changes to replacement directory: %v, %v", files, err)
	}
	probe, err := identity.NewIdentityClient(conn).Probe(t.Context(), &identity.ProbeRequest{})
	if err != nil || probe.GetReady() {
		t.Fatalf("probe = %v, %v", probe, err)
	}
}

func TestOfflineHostValidatesMigrate(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	active := create("source")
	if _, err := client.CreateMachine(t.Context(), active); err != nil {
		t.Fatal(err)
	}
	req := &machine.MigrateRequest{Ref: active.Ref, TargetEndpoint: "test://target"}
	for _, id := range []string{"", "a_b", strings.Repeat("x", 65)} {
		req.AttemptId = id
		if _, err := client.Migrate(t.Context(), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("attempt %q: %v, want InvalidArgument", id, err)
		}
	}
	req.AttemptId = strings.Repeat("A-b1", 16)
	if _, err := client.Migrate(t.Context(), req); eristatus.Reason(err) != eristatus.ReasonUnsupported {
		t.Errorf("valid attempt: %v, want UNSUPPORTED", err)
	}
	req.TargetEndpoint = ""
	if _, err := client.Migrate(t.Context(), req); status.Code(err) != codes.InvalidArgument {
		t.Errorf("missing endpoint: %v, want InvalidArgument", err)
	}
}

func TestMigrationTargetNeverBoots(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	req := create("target")
	req.Mode = core.GrantMode_GRANT_MODE_MIGRATION_TARGET
	req.Spec.Power = machine.Power_POWER_ON
	resp, err := client.CreateMachine(t.Context(), req)
	if err != nil || resp.GetMachine().GetState() != machine.MachineState_MACHINE_STATE_AWAITING_MIGRATION {
		t.Fatalf("migration target = %v, %v", resp.GetMachine().GetState(), err)
	}
	for _, power := range []machine.Power{machine.Power_POWER_ON, machine.Power_POWER_OFF} {
		if _, err := client.UpdatePower(t.Context(), &machine.UpdatePowerRequest{Ref: req.Ref, Power: power}); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("update target = %v, want FailedPrecondition", err)
		}
	}
}

func TestOnlyStagedDevicesReachTheMachine(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	const secret = "synthetic credential: must stay private"
	for name, modify := range map[string]func(*machine.MachineSpec){
		"native connection": func(s *machine.MachineSpec) {
			s.Volumes = []*machine.Volume{{Name: "boot", Device: &core.VolumeDevice{Kind: &core.VolumeDevice_Connection{Connection: &core.VolumeConnection{Credential: []byte(secret)}}}}}
		},
		"encryption": func(s *machine.MachineSpec) {
			s.Volumes = []*machine.Volume{{Name: "boot", Encryption: &core.AtRestKey{WrappedKey: []byte(secret)}}}
		},
		"virtual function": func(s *machine.MachineSpec) {
			s.Interfaces = []*machine.Interface{{Name: "eth0", Device: &core.NetworkDevice{Kind: &core.NetworkDevice_Vf{Vf: &core.PCIDevice{Address: "0000:03:00.1"}}}}}
		},
	} {
		req := create("bad")
		modify(req.Spec)
		if _, err := client.CreateMachine(t.Context(), req); eristatus.Reason(err) != eristatus.ReasonUnsupported || strings.Contains(err.Error(), secret) {
			t.Errorf("%s refused incorrectly, code %v", name, status.Code(err))
		}
	}
	list, err := client.ListMachines(t.Context(), &machine.ListMachinesRequest{})
	if err != nil || len(list.GetMachines()) != 0 {
		t.Fatal("refusal left a machine or made the inventory unavailable")
	}
}

func rawDisk(name string) *machine.Volume {
	return &machine.Volume{
		Name: name, Serial: "disk-1",
		Device: &core.VolumeDevice{Kind: &core.VolumeDevice_BlockPath{BlockPath: "/dev/staged-" + name}},
	}
}

func TestDiskValidationBeforeReservation(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	for name, modify := range map[string]func(*machine.Volume){
		"missing path":     func(v *machine.Volume) { v.Device = nil },
		"relative path":    func(v *machine.Volume) { v.Device.Kind = &core.VolumeDevice_BlockPath{BlockPath: "../disk"} },
		"empty name":       func(v *machine.Volume) { v.Name = "" },
		"boot order":       func(v *machine.Volume) { v.BootOrder = 2 },
		"non-ASCII serial": func(v *machine.Volume) { v.Serial = "disqué" },
		"space in serial":  func(v *machine.Volume) { v.Serial = "disk 1" },
		"too long serial":  func(v *machine.Volume) { v.Serial = strings.Repeat("x", 21) },
	} {
		req := create("disk")
		v := rawDisk("os")
		modify(v)
		req.Spec.Volumes = []*machine.Volume{v}
		if _, err := client.CreateMachine(t.Context(), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: got %v, want InvalidArgument", name, err)
		}
	}
	req := create("disk")
	v := rawDisk("os")
	req.Spec.Volumes = []*machine.Volume{v, v}
	if _, err := client.CreateMachine(t.Context(), req); status.Code(err) != codes.InvalidArgument {
		t.Errorf("duplicate disk name: got %v", err)
	}
	v.BootOrder = 1
	other := rawDisk("data")
	other.BootOrder = 1
	req.Spec.Volumes[1] = other
	if _, err := client.CreateMachine(t.Context(), req); status.Code(err) != codes.InvalidArgument {
		t.Errorf("two boot disks: got %v", err)
	}
	list, err := client.ListMachines(t.Context(), &machine.ListMachinesRequest{})
	if err != nil || len(list.GetMachines()) != 0 {
		t.Fatal("validation consumed a reservation")
	}
}

func TestFirstDisksSurviveRetriesAndRestart(t *testing.T) {
	dir := t.TempDir()
	req := create("volumes")
	v := rawDisk("os")
	v.Serial = "1.,$XYZ"
	v.BootOrder = 1
	v.AttachmentId = "first"
	req.Spec.Volumes = []*machine.Volume{v}
	t.Run("create", func(t *testing.T) {
		client := machine.NewMachineRuntimeClient(endpointAt(t, dir))
		got, err := client.CreateMachine(t.Context(), req)
		if err != nil || len(got.GetMachine().GetVolumes()) != 1 || !proto.Equal(got.Machine.Volumes[0], v) {
			t.Fatalf("disk missing at create: %d disks, %v", len(got.GetMachine().GetVolumes()), err)
		}
	})
	client := machine.NewMachineRuntimeClient(endpointAt(t, dir))
	req.Spec.Volumes = []*machine.Volume{nil}
	got, err := client.CreateMachine(t.Context(), req)
	if err != nil || len(got.GetMachine().GetVolumes()) != 1 || !proto.Equal(got.Machine.Volumes[0], v) {
		t.Fatalf("replayed create did not preserve original disk: %d disks, %v", len(got.GetMachine().GetVolumes()), err)
	}
}

func TestCapacityRefusalLeavesNothing(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	for _, adjust := range []func(*machine.MachineSpec){
		func(s *machine.MachineSpec) { s.Resources.CpuMillis = 1 << 62 },
		func(s *machine.MachineSpec) { s.Resources.MemoryBytes = 1 << 62 },
		func(s *machine.MachineSpec) {
			for i := range 29 {
				s.Volumes = append(s.Volumes, rawDisk("d"+strconv.Itoa(i)))
			}
		},
	} {
		req := create("large")
		adjust(req.Spec)
		_, err := client.CreateMachine(t.Context(), req)
		if status.Code(err) != codes.ResourceExhausted || eristatus.Reason(err) != eristatus.ReasonInsufficientCapacity {
			t.Errorf("capacity refusal = %v", err)
		}
	}
	list, err := client.ListMachines(t.Context(), &machine.ListMachinesRequest{})
	if err != nil || len(list.GetMachines()) != 0 {
		t.Fatal("capacity refusal left a machine")
	}
	if _, err := client.CreateMachine(t.Context(), create("fits")); err != nil {
		t.Fatalf("capacity refusal took epoch: %v", err)
	}
}

func TestMemoryIsReservedAcrossMachinesAndRestarts(t *testing.T) {
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	first, next := create("first"), create("next")
	next.Ref.MachineId = "other"
	for _, req := range []*machine.CreateMachineRequest{first, next} {
		req.Spec.Resources.MemoryBytes = int64(info.Totalram * uint64(info.Unit) / 5 * 3)
	}
	t.Run("admit first", func(t *testing.T) {
		client := machine.NewMachineRuntimeClient(endpointAt(t, dir))
		if _, err := client.CreateMachine(t.Context(), first); err != nil {
			t.Fatal(err)
		}
	})
	client := machine.NewMachineRuntimeClient(endpointAt(t, dir))
	if _, err := client.CreateMachine(t.Context(), next); eristatus.Reason(err) != eristatus.ReasonInsufficientCapacity {
		t.Errorf("overcommit = %v", err)
	}
	if _, err := client.GetMachine(t.Context(), &machine.GetMachineRequest{Id: next.Ref.Id}); status.Code(err) != codes.NotFound {
		t.Fatalf("refused machine visible: %v", err)
	}
	if _, err := client.DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: first.Ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateMachine(t.Context(), next); err != nil {
		t.Fatalf("deletion did not free the reservation: %v", err)
	}
}

func TestConsoleTakeoverWhileOff(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	req := create("console")
	if _, err := client.CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	open := func() machine.MachineRuntime_ConsoleClient {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		t.Cleanup(cancel)
		stream, err := client.Console(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.Send(&machine.ConsoleRequest{Input: &machine.ConsoleRequest_Start{Start: &machine.ConsoleStart{Ref: req.Ref}}}); err != nil {
			t.Fatal(err)
		}
		if header, err := stream.Header(); err != nil || header == nil {
			_, end := stream.Recv()
			t.Fatalf("no headers on a silent console: %v, %v", err, end)
		}
		return stream
	}
	one, two := open(), open()
	if _, err := one.Recv(); eristatus.Reason(err) != eristatus.ReasonConsoleTakenOver {
		t.Fatalf("first session ended with %v", err)
	}
	if _, err := client.DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: req.Ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := two.Recv(); status.Code(err) != codes.NotFound {
		t.Fatalf("second session ended with %v", err)
	}
}

func TestAdvertisedSupport(t *testing.T) {
	info, err := identity.NewIdentityClient(endpoint(t)).GetInfo(t.Context(), &identity.GetInfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	caps := info.GetCapabilities()
	if caps[capability.DeviceKinds] != "DEVICE_KIND_TAP" || caps[capability.LiveMigration] != "false" || caps[capability.MigrationGroup] != "" || capability.LiveMigrationEligible(caps) {
		t.Errorf("capabilities = %v, want TAP and offline moves only", caps)
	}
	for _, op := range []string{capability.SafeRetryCreateMachine, capability.SafeRetryUpdatePower, capability.SafeRetryAttachVolume, capability.SafeRetryAttachInterface} {
		if !capability.SafeRetries(caps, op) {
			t.Errorf("missing retry contract for %s", op)
		}
	}
}

func TestDeleteDoesNotChangeRetiredOwner(t *testing.T) {
	dir := t.TempDir()
	req := create("same-id")
	t.Run("delete", func(t *testing.T) {
		client := machine.NewMachineRuntimeClient(endpointAt(t, dir))
		if _, err := client.DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: req.Ref}); err != nil {
			t.Fatal(err)
		}
		other := proto.CloneOf(req.Ref)
		other.MachineId = "other"
		if _, err := client.DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: other}); eristatus.Reason(err) != eristatus.ReasonConflict {
			t.Fatalf("delete as different owner = %v", err)
		}
	})
	client := machine.NewMachineRuntimeClient(endpointAt(t, dir))
	if _, err := client.CreateMachine(t.Context(), req); eristatus.Reason(err) != eristatus.ReasonConflict {
		t.Fatalf("owner lost its tombstone: %v", err)
	}
}

func TestManagerIsRequired(t *testing.T) {
	closeDir, err := runtime.Register(grpc.NewServer(), runtime.Config{StateDir: t.TempDir(), QEMU: "/usr/bin/qemu-system-x86_64"})
	if err == nil {
		closeDir()
		t.Fatal("provider ready without a unit manager")
	}
}

func TestHostFirmwareMustBeStable(t *testing.T) {
	dir := t.TempDir()
	firmware := filepath.Join(t.TempDir(), "firmware")
	if err := os.WriteFile(firmware, []byte("first-boot ROM"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := stoppedConfig(dir)
	cfg.Firmware = firmware
	t.Run("with firmware", func(t *testing.T) {
		client := machine.NewMachineRuntimeClient(endpointWith(t, cfg))
		if _, err := client.CreateMachine(t.Context(), create("vm")); err != nil {
			t.Fatal(err)
		}
	})
	if err := os.WriteFile(firmware, []byte("different ROM"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", firmware, "relative/path", dir, firmware + ".missing"} {
		if path != "" && path != firmware {
			cfg.StateDir = t.TempDir()
		}
		cfg.Firmware = path
		if closeDir, err := runtime.Register(grpc.NewServer(), cfg); err == nil {
			closeDir()
			t.Errorf("accepted changed or missing ROM %q", path)
		}
	}
}

func TestDamagedStateNeverBecomesReady(t *testing.T) {
	dir := t.TempDir()
	t.Run("create", func(t *testing.T) {
		client := machine.NewMachineRuntimeClient(endpointAt(t, dir))
		if _, err := client.CreateMachine(t.Context(), create("first")); err != nil {
			t.Fatal(err)
		}
	})
	path := filepath.Join(dir, "vm.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, before, after string }{
		{"missing resources", `"resources":{"cpuMillis":"1000","memoryBytes":"134217728"}`, `"resources":null`},
		{"zero CPU", `"cpuMillis":"1000"`, `"cpuMillis":"0"`},
		{"invalid port", `"Ports":null`, `"Ports":{"disk-extra":-1}`},
		{"power contradiction", `"Starting":false`, `"Starting":true`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			damaged := bytes.Replace(b, []byte(tc.before), []byte(tc.after), 1)
			if bytes.Equal(damaged, b) {
				t.Fatal("test did not damage the snapshot")
			}
			if err := os.WriteFile(path, damaged, 0600); err != nil {
				t.Fatal(err)
			}
			closeDir, err := runtime.Register(grpc.NewServer(), stoppedConfig(dir))
			if err == nil {
				closeDir()
				t.Fatal("provider ready with damaged state")
			}
		})
	}
}

func TestDeleteErasesInterruptedSnapshot(t *testing.T) {
	dir := t.TempDir()
	req := create("vm")
	req.Spec.UserData = []byte("synthetic private data")
	t.Run("interrupted write", func(t *testing.T) {
		client := machine.NewMachineRuntimeClient(endpointAt(t, dir))
		if _, err := client.CreateMachine(t.Context(), req); err != nil {
			t.Fatal(err)
		}
		// Leave a second copy, as SIGKILL before the atomic rename does.
		b, err := os.ReadFile(filepath.Join(dir, "vm.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".tmp-vm.json-123456"), b, 0600); err != nil {
			t.Fatal(err)
		}
	})
	client := machine.NewMachineRuntimeClient(endpointAt(t, dir))
	if _, err := client.DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: req.Ref}); err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if bytes.Contains(b, []byte(base64.StdEncoding.EncodeToString(req.Spec.UserData))) || bytes.Contains(b, req.Spec.UserData) {
			t.Errorf("deleted user data survives at %s", d.Name())
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

type lostStop struct{ emptyHost }

func (lostStop) Stop(context.Context, string) error { return context.DeadlineExceeded }

func TestStoppedAfterLostStopReply(t *testing.T) {
	dir := t.TempDir()
	req := create("guest")
	req.Spec.Volumes = []*machine.Volume{rawDisk("os")}
	req.Spec.Power = machine.Power_POWER_ON
	t.Run("uncertain", func(t *testing.T) {
		cfg := stoppedConfig(dir)
		cfg.Manager = lostStop{}
		client := machine.NewMachineRuntimeClient(endpointWith(t, cfg))
		if _, err := client.CreateMachine(t.Context(), req); status.Code(err) != codes.Unavailable {
			t.Fatal(err)
		}
		if _, err := client.UpdatePower(t.Context(), &machine.UpdatePowerRequest{Ref: req.Ref, Power: machine.Power_POWER_OFF, Generation: 1}); status.Code(err) != codes.Unavailable {
			t.Fatal(err)
		}
	})
	client := machine.NewMachineRuntimeClient(endpointAt(t, dir))
	got, err := client.GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id})
	if err != nil || got.GetMachine().GetState() != machine.MachineState_MACHINE_STATE_STOPPED {
		t.Fatalf("guest = %v, %v", got.GetMachine().GetState(), err)
	}
	if _, err := client.DetachVolume(t.Context(), &machine.DetachVolumeRequest{Ref: req.Ref, Name: "os", Order: 1}); err != nil {
		t.Fatalf("a stopped guest cannot hold a disk: %v", err)
	}
}

func TestConsoleRefusesTargetWithoutHeadersOrReason(t *testing.T) {
	client := machine.NewMachineRuntimeClient(endpoint(t))
	req := create("target")
	req.Mode = core.GrantMode_GRANT_MODE_MIGRATION_TARGET
	if _, err := client.CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	stream, err := client.Console(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&machine.ConsoleRequest{Input: &machine.ConsoleRequest_Start{Start: &machine.ConsoleStart{Ref: req.Ref}}}); err != nil {
		t.Fatal(err)
	}
	if header, _ := stream.Header(); header != nil {
		t.Fatalf("unauthorized console headers = %v", header)
	}
	if _, err := stream.Recv(); status.Code(err) != codes.FailedPrecondition || eristatus.Reason(err) != "" {
		t.Fatalf("target console = %v, reason %v", err, eristatus.Reason(err))
	}
}
