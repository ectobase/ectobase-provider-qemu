// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build ignore

// Compiled as a named test file against the pinned core module. This
// keeps the simulator's Kubernetes dependencies out of the provider.
package simulator_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	compute "github.com/ectobase/ectobase/api/compute/v1alpha1"
	hostapi "github.com/ectobase/ectobase/api/runtime/v1alpha1"
	storage "github.com/ectobase/ectobase/api/storage/v1alpha1"
	core "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	identity "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	vp "github.com/ectobase/ectobase/eri/gen/ectobase/eri/volumeplugin/v1alpha1"
	"github.com/ectobase/ectobase/eri/socket"
	"github.com/ectobase/ectobase/pkg/computelet"
	"github.com/ectobase/ectobase/pkg/sim"
)

func api(t *testing.T, cfg *rest.Config) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{compute.AddToScheme, storage.AddToScheme, hostapi.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func provider(t *testing.T, program, firmware string, flags ...string) *grpc.ClientConn {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "eq-")
	if err != nil {
		t.Fatal(err)
	}
	name := "eq" + rand.Text()[:10]
	t.Cleanup(func() {
		if t.Failed() {
			// A later scheduling retry can hide the first VMM exit.
			logs := exec.Command("journalctl", "--user", "--no-pager", "-n", "25", "-u", name+"-*.service")
			if b, err := logs.CombinedOutput(); err == nil {
				t.Logf("%s guest units: %s", name, b)
			}
		}
		_ = exec.Command("systemctl", "--user", "stop", name+".slice").Run()
		_ = os.RemoveAll(dir)
	})
	endpoint := "unix://" + dir + "/eri.sock"
	args := []string{
		"--endpoint=" + endpoint, "--state-dir=" + dir + "/s", "--firmware=" + firmware,
		"--systemd-user", "--unit-prefix=" + name + "-", "--slice=" + name + ".slice",
	}
	cmd := exec.Command(program, append(args, flags...)...)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		if err := cmd.Wait(); err != nil {
			t.Errorf("provider exit: %v", err)
		}
	})
	eventually(t, func() error {
		c, err := net.DialTimeout("unix", dir+"/eri.sock", time.Second)
		if err != nil {
			return err
		}
		return c.Close()
	})
	conn, err := socket.Dial(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	got, err := identity.NewIdentityClient(conn).GetInfo(ctx, &identity.GetInfoRequest{}, grpc.WaitForReady(true))
	if err != nil {
		t.Fatal(err)
	}
	t.Log("serving", got.Provider)
	return conn
}

func eventually(t *testing.T, check func() error) {
	t.Helper()
	until := time.Now().Add(60 * time.Second)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(until) {
			t.Fatal(err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// The simulator grants and stages storage but returns a synthetic
// /dev/fake/... path. After a successful Stage, give each simulated
// volume one private, writable copy of the Linux disk. Leave all ERI
// requests, identities, errors and release operations untouched.
type disks struct {
	dir      string
	mu       sync.Mutex
	byVolume map[string]string
}

func (d *disks) stage(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, call grpc.UnaryInvoker, options ...grpc.CallOption) error {
	if err := call(ctx, method, req, reply, cc, options...); err != nil {
		return err
	}
	stage, ok := req.(*vp.StageRequest)
	if !ok {
		return nil
	}
	result := reply.(*vp.StageResponse)
	if !strings.HasPrefix(result.GetDevice().GetBlockPath(), "/dev/fake/") {
		return fmt.Errorf("expected a simulated staged device")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	path := d.byVolume[stage.VolumeId]
	if path == "" {
		path = filepath.Join(d.dir, rand.Text()+".raw")
		if err := exec.CommandContext(ctx, "cp", "--reflink=auto", os.Getenv("ECTOBASE_TEST_GUEST"), path).Run(); err != nil {
			return err
		}
		if err := os.Chmod(path, 0600); err != nil {
			return err
		}
		d.byVolume[stage.VolumeId] = path
	}
	result.Device.Kind = &core.VolumeDevice_BlockPath{BlockPath: path}
	return nil
}

func (d *disks) plugins(t *testing.T, h *sim.Host) []computelet.PluginEndpoint {
	t.Helper()
	var plugins []computelet.PluginEndpoint
	sockets, err := filepath.Glob(h.PluginDir() + "/*.sock")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range sockets {
		ep := "unix://" + path
		conn, err := socket.Dial(ep, grpc.WithUnaryInterceptor(d.stage))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		plugins = append(plugins, computelet.PluginEndpoint{Endpoint: ep, Conn: conn})
	}
	return plugins
}

// The simulator starts each computelet with its own fake MachineRuntime.
// Keep its host identity, plugins and journal. Limit each host to one VM so
// the same MachineClass tests both providers regardless of placement order.
func (d *disks) replaceComputelet(t *testing.T, env *sim.Env, cell client.Client, h *sim.Host, conn grpc.ClientConnInterface) {
	t.Helper()
	cfg, err := h.Config()
	if err != nil {
		t.Fatal(err)
	}
	boot, err := h.BootID()
	if err != nil {
		t.Fatal(err)
	}
	info := &hostapi.Host{}
	key := client.ObjectKey{Name: h.Name()}
	if err := cell.Get(t.Context(), key, info); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(env.Dir(), "hosts", h.Name())
	if err := h.Kill(t.Context()); err != nil {
		t.Fatal(err)
	}
	worker, err := computelet.New(computelet.Options{
		HostName: h.Name(), Config: cfg, BootID: boot, StorageAddresses: info.Status.Addresses,
		MachineRuntime: conn, Plugins: d.plugins(t, h),
		HostLockFile: filepath.Join(dir, "lock"), JournalDir: filepath.Join(dir, "journal"),
		LeaseDuration: 8 * time.Second, ResyncInterval: time.Second,
		Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- worker.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	eventually(t, func() error {
		select {
		case err := <-done:
			t.Fatalf("computelet stopped: %v", err)
		default:
		}
		if err := cell.Get(t.Context(), key, info); err != nil {
			return err
		}
		if info.Spec.Resources.Cpu().Value() != 1 || info.Labels[hostapi.LabelLiveMigration] != "" || !meta.IsStatusConditionTrue(info.Status.Conditions, hostapi.ConditionReady) {
			return fmt.Errorf("host %s not ready for offline placement: %v", h.Name(), info.Status.Conditions)
		}
		return nil
	})
	t.Log("replacement computelet ready", h.Name())
}

func guest(t *testing.T, central client.Client, name string) *compute.Machine {
	t.Helper()
	v := &storage.Volume{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: storage.VolumeSpec{
		VolumeClassRef: storage.LocalObjectReference{Name: sim.VolumeClass}, Size: resource.MustParse("1Gi")}}
	m := &compute.Machine{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: compute.MachineSpec{
		Power: compute.PowerOn, MachineClassRef: compute.LocalObjectReference{Name: sim.MachineClass},
		Volumes: []compute.MachineVolume{{Name: "root", VolumeRef: compute.LocalObjectReference{Name: name}}},
	}}
	for _, obj := range []client.Object{v, m} {
		if err := central.Create(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

// Echo alone could be the terminal driver. Require the guest shell to
// expand a command with a fresh challenge, even after boot output ends.
func linux(t *testing.T, mr machine.MachineRuntimeClient, ref *machine.MachineRef, initial bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	stream, err := mr.Console(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&machine.ConsoleRequest{Input: &machine.ConsoleRequest_Start{Start: &machine.ConsoleStart{Ref: ref}}}); err != nil {
		t.Fatal(err)
	}
	// Use only the disposable EFI partition of this test guest. A fresh
	// copy of the same Linux image boots but lacks the marker after a drain.
	probe := "cat /cfg/marker"
	if initial {
		probe = "echo " + ref.MachineId + " > /cfg/marker && cat /cfg/marker"
	}
	nonce := rand.Text()
	want := []byte("ECTOBASE-Linux-" + nonce + "-" + ref.MachineId)
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		command := []byte("\nmount -t vfat /dev/vda1 /cfg && { m=$(" + probe + "); " +
			"umount /cfg && echo ECTOBASE-$(uname -s)-" + nonce + "-$m; }\n")
		for {
			if err := stream.Send(&machine.ConsoleRequest{Input: &machine.ConsoleRequest_Stdin{Stdin: command}}); err != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	var output bytes.Buffer
	for !bytes.Contains(output.Bytes(), want) {
		line, err := stream.Recv()
		if err != nil || output.Len() > 128<<10 {
			t.Fatalf("no response from Linux on %s: %v\n%s", ref.Id, err, output.Bytes())
		}
		output.Write(line.GetStdout())
	}
	t.Log("Linux answered on", ref.Id)
}

func remove(t *testing.T, central client.Client, g *compute.Machine, conn *grpc.ClientConn) {
	t.Helper()
	if err := central.Delete(t.Context(), g); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() error {
		err := central.Get(t.Context(), client.ObjectKeyFromObject(g), g)
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("%s still present: %v", g.Name, err)
		}
		return empty(t, conn)
	})
}

func empty(t *testing.T, conn *grpc.ClientConn) error {
	got, err := machine.NewMachineRuntimeClient(conn).ListMachines(t.Context(), &machine.ListMachinesRequest{})
	if err != nil || len(got.GetMachines()) != 0 {
		return fmt.Errorf("expected empty runtime inventory: %d machines, %v", len(got.GetMachines()), err)
	}
	return nil
}

func inventory(t *testing.T, g *compute.Machine, conn *grpc.ClientConn, initial bool) *machine.MachineRef {
	t.Helper()
	mr := machine.NewMachineRuntimeClient(conn)
	got, err := mr.ListMachines(t.Context(), &machine.ListMachinesRequest{})
	if err != nil || len(got.GetMachines()) != 1 || got.Machines[0].GetRef().GetMachineId() != string(g.UID) || got.Machines[0].State != machine.MachineState_MACHINE_STATE_RUNNING {
		t.Fatalf("unexpected runtime inventory for %s on %s: %d machines, %v", g.UID, g.Status.Host, len(got.GetMachines()), err)
	}
	ref := got.Machines[0].Ref
	linux(t, mr, ref, initial)
	return ref
}

func drain(t *testing.T, cell client.Client, host string, on bool) {
	t.Helper()
	h := &hostapi.Host{ObjectMeta: metav1.ObjectMeta{Name: host}}
	if err := cell.Patch(t.Context(), h, client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"spec":{"drain":%t}}`, on))); err != nil {
		t.Fatal(err)
	}
}

// Record every create attempt and acknowledged deletion at its runtime.
// A retry can get a different execution ID for the same Machine.
type runtimeEvent struct {
	host               *grpc.ClientConn
	machine, execution string
	create             bool
}

type handoffs struct {
	mu     sync.Mutex
	events []runtimeEvent
}

func (h *handoffs) record(host *grpc.ClientConn, ref *machine.MachineRef, create bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, runtimeEvent{host, ref.MachineId, ref.Id, create})
}

type observedRuntime struct {
	*grpc.ClientConn
	order *handoffs
}

func (c observedRuntime) Invoke(ctx context.Context, method string, req, reply any, opts ...grpc.CallOption) error {
	create, creating := req.(*machine.CreateMachineRequest)
	if creating {
		c.order.record(c.ClientConn, create.Ref, true)
	}
	err := c.ClientConn.Invoke(ctx, method, req, reply, opts...)
	if creating {
		result := reply.(*machine.CreateMachineResponse)
		// Record only the execution ID, state and error. The Machine can
		// contain credentials and the original request can include secrets.
		fmt.Fprintf(os.Stderr, "CreateMachine %s: %s, %v\n", create.Ref.Id, result.GetMachine().GetState(), err)
	}
	if power, ok := req.(*machine.UpdatePowerRequest); ok && err != nil {
		fmt.Fprintf(os.Stderr, "UpdatePower %s: %s, %v\n", power.Ref.Id, power.Power, err)
	}
	if del, ok := req.(*machine.DeleteMachineRequest); ok && (err == nil || status.Code(err) == codes.NotFound) {
		c.order.record(c.ClientConn, del.Ref, false)
	}
	return err
}

func (h *handoffs) moved(t *testing.T, central client.Client, g *compute.Machine, host string, from, to *grpc.ClientConn, old *machine.MachineRef) *machine.MachineRef {
	t.Helper()
	eventually(t, func() error {
		if err := central.Get(t.Context(), client.ObjectKeyFromObject(g), g); err != nil {
			return err
		}
		if g.Status.Host != host || g.Status.State != compute.MachineStateRunning {
			return fmt.Errorf("waiting for %s on %s: %v", g.Name, host, g.Status.Conditions)
		}
		return empty(t, from)
	})
	next := inventory(t, g, to, false)
	if next.Epoch <= old.Epoch {
		t.Fatalf("epoch on %s = %d, want greater than %d", host, next.Epoch, old.Epoch)
	}
	if err := h.offline(from, to, old, next); err != nil {
		t.Fatal(err)
	}
	t.Log(g.Name, "restarted on", host, "at epoch", next.Epoch)
	return next
}

func (h *handoffs) offline(from, to *grpc.ClientConn, old, next *machine.MachineRef) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	var started, released bool
	for _, event := range h.events {
		if event.machine != old.MachineId {
			continue
		}
		if event.host == from && event.execution == old.Id {
			if event.create {
				started = true
			} else if started {
				released = true
			}
		}
		if started && event.host == to && event.create {
			if !released {
				return fmt.Errorf("destination attempted %s before source released %s", event.execution, old.Id)
			}
			if event.execution == next.Id {
				return nil
			}
		}
	}
	return fmt.Errorf("missing runtime events for %s to %s", old.Id, next.Id)
}

// Negative control for the ordering check. Use stopped machines and the
// same gRPC observer as the computelets, without starting another cell.
func TestMoveRejectsAnEarlyFailedAttempt(t *testing.T) {
	order := &handoffs{}
	runtime := func() (*grpc.ClientConn, machine.MachineRuntimeClient) {
		conn := provider(t, os.Getenv("ECTOBASE_QEMU_RUNTIME"), os.Getenv("ECTOBASE_QEMU_FIRMWARE"))
		return conn, machine.NewMachineRuntimeClient(observedRuntime{conn, order})
	}
	from, src := runtime()
	to, dst := runtime()
	old := &machine.MachineRef{MachineId: "vm", Id: "old", Epoch: 1}
	early := &machine.MachineRef{MachineId: "vm", Id: "early", Epoch: 2}
	next := &machine.MachineRef{MachineId: "vm", Id: "next", Epoch: 3}
	spec := &machine.MachineSpec{Power: machine.Power_POWER_OFF, Resources: &machine.Resources{CpuMillis: 1000, MemoryBytes: 128 << 20}}
	if _, err := src.CreateMachine(t.Context(), &machine.CreateMachineRequest{Ref: old, Mode: core.GrantMode_GRANT_MODE_ACTIVE, Spec: spec}); err != nil {
		t.Fatal(err)
	}
	// The wrong host can acknowledge a deletion for the very same ID.
	if _, err := dst.DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: old}); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.CreateMachine(t.Context(), &machine.CreateMachineRequest{Ref: early, Mode: core.GrantMode_GRANT_MODE_ACTIVE}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected an invalid early attempt, got %v", err)
	}
	if _, err := src.DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: old}); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.CreateMachine(t.Context(), &machine.CreateMachineRequest{Ref: next, Mode: core.GrantMode_GRANT_MODE_ACTIVE, Spec: spec}); err != nil {
		t.Fatal(err)
	}
	if err := order.offline(from, to, old, next); err == nil {
		t.Fatal("later success hid the early destination attempt")
	}
}

func TestMixedCell(t *testing.T) {
	ctrl.SetLogger(logr.Discard())
	disks := &disks{dir: t.TempDir(), byVolume: map[string]string{}}
	qemu := provider(t, os.Getenv("ECTOBASE_QEMU_RUNTIME"), os.Getenv("ECTOBASE_QEMU_FIRMWARE"))
	chFlags := []string{"--vm-writable-paths=" + disks.dir, "--graceful-stop-timeout=3s"}
	// The hosted runner's user manager fails at step CAPABILITIES before
	// it can exec Cloud Hypervisor. Keep the default sandbox on local hosts.
	if os.Getenv("ECTOBASE_TEST_CH_NO_SANDBOX") == "1" {
		chFlags = append(chFlags, "--no-sandbox")
	}
	ch := provider(t, os.Getenv("ECTOBASE_CH_RUNTIME"), os.Getenv("ECTOBASE_CH_FIRMWARE"), chFlags...)
	env, err := sim.Start(t.Context(), sim.Options{Cells: 1, HostsPerCell: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	c := env.Cells()[0]
	cell := api(t, c.Config())
	order := &handoffs{}
	for i, conn := range []*grpc.ClientConn{qemu, ch} {
		disks.replaceComputelet(t, env, cell, c.Hosts()[i], observedRuntime{conn, order})
	}

	central := api(t, env.Central().Config())
	guests := []*compute.Machine{guest(t, central, "first"), guest(t, central, "second")}
	byHost := map[string]*compute.Machine{}
	for _, g := range guests {
		eventually(t, func() error {
			if err := central.Get(t.Context(), client.ObjectKeyFromObject(g), g); err != nil {
				return err
			}
			if g.Status.State != compute.MachineStateRunning {
				return fmt.Errorf("%s on %s is %s: %v", g.Name, g.Status.Host, g.Status.State, g.Status.Conditions)
			}
			return nil
		})
		t.Log(g.Name, "is running on", g.Status.Host)
		byHost[g.Status.Host] = g
	}
	qhost, chost := c.Hosts()[0].Name(), c.Hosts()[1].Name()
	if byHost[qhost] == nil || byHost[chost] == nil {
		t.Fatal("expected one Machine per host")
	}
	g := byHost[qhost]
	ref := inventory(t, g, qemu, true)
	inventory(t, byHost[chost], ch, true)
	remove(t, central, byHost[chost], ch)

	// Free one host, then force the other Machine to change runtime twice.
	drain(t, cell, qhost, true)
	ref = order.moved(t, central, g, chost, qemu, ch, ref)
	drain(t, cell, qhost, false)
	drain(t, cell, chost, true)
	order.moved(t, central, g, qhost, ch, qemu, ref)
	remove(t, central, g, qemu)
}
