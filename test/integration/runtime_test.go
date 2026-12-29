// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package integration_test

import (
	"context"
	"crypto/rand"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	core "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/conformance"
	identity "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/socket"
)

type host struct {
	setup     string
	flags     []string
	owner     *testing.T
	dir, name string
	cmd       *exec.Cmd
	conn      *grpc.ClientConn
}

func newHost(t *testing.T) *host {
	t.Helper()
	return startHost(t, "")
}

func startHost(t *testing.T, setup string, flags ...string) *host {
	t.Helper()
	dir, err := os.MkdirTemp("", "eq-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	h := &host{setup: setup, flags: flags, owner: t, dir: dir, name: "eq" + rand.Text()[:10]}
	t.Cleanup(func() {
		cmd := exec.Command("systemctl", "--user", "stop", h.name+".slice")
		_ = cmd.Run()
	})
	h.start(t)
	return h
}

func (h *host) start(t *testing.T) {
	t.Helper()
	endpoint := "unix://" + h.dir + "/machine.sock"
	h.cmd = exec.Command(os.Getenv("ECTOBASE_QEMU_RUNTIME"),
		"--endpoint="+endpoint, "--state-dir="+h.dir+"/state",
		"--systemd-user", "--unit-prefix="+h.name+"-", "--slice="+h.name+".slice")
	h.cmd.Args = append(h.cmd.Args, h.flags...)
	if h.setup != "" {
		args := []string{"--user", "--map-root-user", "--net", "--mount", "--", "sh", "-ec", h.setup + "\nexec \"$@\"", "provider"}
		h.cmd = exec.Command("unshare", append(args, h.cmd.Args...)...)
		h.cmd.Env = append(os.Environ(), "STATE_DIR="+h.dir+"/state")
	}
	h.cmd.Stderr = os.Stderr
	if err := h.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	cmd := h.cmd
	h.owner.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	// Wait for bind before gRPC starts exponential backoff.
	until := time.Now().Add(2 * time.Second)
	for time.Now().Before(until) {
		c, err := net.DialTimeout("unix", h.dir+"/machine.sock", time.Second)
		if err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	conn, err := socket.Dial(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	h.conn = conn
	h.owner.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	if _, err := identity.NewIdentityClient(conn).GetInfo(ctx, &identity.GetInfoRequest{}, grpc.WaitForReady(true)); err != nil {
		t.Fatal(err)
	}
}

func TestEndpoint(t *testing.T) {
	h := newHost(t)
	fi, err := os.Stat(h.dir + "/machine.sock")
	if err != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf("socket = %v, %v, want 0600", fi, err)
	}
	conformance.Identity(t, conformance.IdentityFixture{
		Dial:     func(*testing.T) grpc.ClientConnInterface { return h.conn },
		Services: []string{machine.MachineRuntime_ServiceDesc.ServiceName},
	})
}

func (h *host) crash(t *testing.T) {
	t.Helper()
	h.kill(t)
	h.start(t)
}

func (h *host) kill(t *testing.T) {
	t.Helper()
	if err := h.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = h.cmd.Wait()
}

func (h *host) client() machine.MachineRuntimeClient { return machine.NewMachineRuntimeClient(h.conn) }

func (h *host) pid(t *testing.T, id string) string {
	t.Helper()
	b, err := exec.CommandContext(t.Context(), "systemctl", "--user", "show", "-p", "MainPID", "--value", h.name+"-"+id+".service").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func poweredOn() *machine.CreateMachineRequest {
	return &machine.CreateMachineRequest{
		Ref:  &machine.MachineRef{Id: "run", MachineId: "vm", Epoch: 1},
		Mode: core.GrantMode_GRANT_MODE_ACTIVE,
		Spec: &machine.MachineSpec{
			Resources: &machine.Resources{CpuMillis: 1000, MemoryBytes: 128 << 20},
			Power:     machine.Power_POWER_ON,
		},
	}
}

func TestGuestSurvivesProviderCrash(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	created, err := h.client().CreateMachine(t.Context(), req)
	if err != nil || created.GetMachine().GetState() != machine.MachineState_MACHINE_STATE_RUNNING {
		t.Fatalf("create = %v, %v", created.GetMachine().GetState(), err)
	}
	pid := h.pid(t, "run")
	if pid == "" || pid == "0" {
		t.Fatal("no guest process")
	}
	h.crash(t)
	got, err := h.client().GetMachine(t.Context(), &machine.GetMachineRequest{Id: "run"})
	if err != nil || got.GetMachine().GetState() != machine.MachineState_MACHINE_STATE_RUNNING {
		t.Fatalf("after crash = %v, %v", got.GetMachine().GetState(), err)
	}
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if after := h.pid(t, "run"); after != pid {
		t.Fatalf("guest PID changed from %s to %s", pid, after)
	}
	if _, err := h.client().DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: req.Ref}); err != nil {
		t.Fatal(err)
	}
	if after := h.pid(t, "run"); after != "0" {
		t.Fatalf("guest process %s still present after delete", after)
	}
}

func TestLongStateDirectory(t *testing.T) {
	// QEMU binds socket names relative to the unit's working directory.
	// The same legal execution ID must still work when the user's absolute
	// directory makes the full name longer than a Unix socket address.
	h := startHost(t, "", "--state-dir="+t.TempDir()+"/ectobase-qemu")
	req := poweredOn()
	req.Ref.Id = strings.Repeat("x", 63)
	req.Spec.Volumes = []*machine.Volume{bootDisk(t, "root")}
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	h.crash(t)
	until := time.Now().Add(5 * time.Second)
	for !booted(t, req.Spec.Volumes[0]) {
		if time.Now().After(until) {
			t.Fatal("no boot marker")
		}
		time.Sleep(10 * time.Millisecond)
	}
	c, err := h.console(t, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Send(typeBytes([]byte("!"))); err != nil {
		t.Fatal(err)
	}
	for {
		msg, err := c.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(msg.GetStdout()), "!") {
			break
		}
	}
	if _, err := h.client().DeleteMachine(t.Context(), &machine.DeleteMachineRequest{Ref: req.Ref}); err != nil {
		t.Fatal(err)
	}
}

func TestLostGuestCannotRestart(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if err := exec.CommandContext(t.Context(), "systemctl", "--user", "stop", h.name+"-run.service").Run(); err != nil {
		t.Fatal(err)
	}
	h.crash(t)
	got, err := h.client().CreateMachine(t.Context(), req)
	if err != nil || got.GetMachine().GetState() != machine.MachineState_MACHINE_STATE_TERMINATED || got.GetMachine().GetExecutionState() != machine.ExecutionState_EXECUTION_STATE_LOST {
		t.Fatalf("replayed create after loss = %v, %v", got.GetMachine().GetState(), err)
	}
	for _, p := range []machine.Power{machine.Power_POWER_ON, machine.Power_POWER_OFF, machine.Power_POWER_ON} {
		if _, err := h.client().UpdatePower(t.Context(), &machine.UpdatePowerRequest{Ref: req.Ref, Power: p}); status.Code(err) != codes.FailedPrecondition {
			t.Errorf("power on a lost execution = %v, want FailedPrecondition", err)
		}
	}
	if pid := h.pid(t, "run"); pid != "0" {
		t.Errorf("runtime restarted lost guest as %s", pid)
	}
}

func TestPowerOrderSurvivesRestart(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	power := func(p machine.Power, gen int64, want machine.MachineState) {
		t.Helper()
		got, err := h.client().UpdatePower(t.Context(), &machine.UpdatePowerRequest{Ref: req.Ref, Power: p, Generation: gen})
		if err != nil || got.GetMachine().GetState() != want || got.GetMachine().GetPower() != p {
			t.Fatalf("power %v at %d = %v, %v", p, gen, got.GetMachine().GetState(), err)
		}
	}
	power(machine.Power_POWER_OFF, 2, machine.MachineState_MACHINE_STATE_STOPPED)
	if pid := h.pid(t, "run"); pid != "0" {
		t.Fatalf("guest %s still present when stopped", pid)
	}
	h.crash(t)
	for _, gen := range []int64{1, 2} {
		_, err := h.client().UpdatePower(t.Context(), &machine.UpdatePowerRequest{Ref: req.Ref, Power: machine.Power_POWER_ON, Generation: gen})
		if gen == 1 && status.Code(err) != codes.FailedPrecondition || gen == 2 && status.Code(err) != codes.AlreadyExists {
			t.Fatalf("stale power at %d = %v", gen, err)
		}
	}
	again, err := h.client().CreateMachine(t.Context(), req)
	if err != nil || again.GetMachine().GetState() != machine.MachineState_MACHINE_STATE_STOPPED {
		t.Fatalf("replayed create = %v, %v", again.GetMachine().GetState(), err)
	}
	power(machine.Power_POWER_ON, 3, machine.MachineState_MACHINE_STATE_RUNNING)
	pid := h.pid(t, "run")
	power(machine.Power_POWER_ON, 3, machine.MachineState_MACHINE_STATE_RUNNING)
	if pid == "0" || pid != h.pid(t, "run") {
		t.Fatalf("power request did not keep one guest")
	}
}

func TestUnresponsiveGuestDoesNotBlockHost(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	h.signal(t, "STOP")
	defer h.signal(t, "CONT")
	stuck := make(chan error, 1)
	go func() {
		_, err := h.client().GetMachine(t.Context(), &machine.GetMachineRequest{Id: req.Ref.Id})
		stuck <- err
	}()
	h.waitForMonitorClient(t, req.Ref.Id)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	probe, err := identity.NewIdentityClient(h.conn).Probe(ctx, &identity.ProbeRequest{})
	if err != nil || !probe.GetReady() {
		t.Errorf("one blocked monitor affected the provider probe: %v, %v", probe, err)
	}
	other := poweredOn()
	other.Ref.Id = "other"
	other.Ref.MachineId = "other-vm"
	other.Spec.Power = machine.Power_POWER_OFF
	if _, err := h.client().CreateMachine(ctx, other); err != nil {
		t.Errorf("one blocked monitor affected a separate machine: %v", err)
	}
	if err := <-stuck; status.Code(err) != codes.Unavailable {
		t.Fatalf("unresponsive guest = %v, want Unavailable", err)
	}
}

// SIGSTOP leaves connections queued in the listener. Wait for the
// provider to actually block on QMP before testing another machine.
func (h *host) waitForMonitorClient(t *testing.T, id string) {
	t.Helper()
	pid := "pid=" + h.pid(t, id) + ","
	until := time.Now().Add(time.Second)
	for time.Now().Before(until) {
		b, err := exec.CommandContext(t.Context(), "ss", "-Hxlnp").Output()
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(string(b), "\n") {
			if strings.Contains(line, pid) && strings.Contains(line, "qmp.sock") {
				if fields := strings.Fields(line); len(fields) >= 3 && fields[2] != "0" {
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("provider never reached the blocked monitor")
}

func TestRestartCannotLoseOwnership(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	before := h.pid(t, "run")
	h.kill(t)
	for _, change := range []string{"--unit-prefix=" + h.name + "-other-", "--slice=" + h.name + "other.slice", "--state-dir=" + h.dir + "/different"} {
		t.Run(change, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			args := append([]string{}, h.cmd.Args[1:]...)
			cmd := exec.CommandContext(ctx, h.cmd.Path, append(args, change)...)
			b, err := cmd.CombinedOutput()
			if ctx.Err() != nil || err == nil {
				t.Fatalf("started with a mismatched unit owner: %s", b)
			}
			if pid := h.pid(t, "run"); pid != before {
				t.Fatalf("unexpected guest PID %s, want %s", pid, before)
			}
		})
	}
	h.start(t)
	got, err := h.client().GetMachine(t.Context(), &machine.GetMachineRequest{Id: "run"})
	if err != nil || got.GetMachine().GetState() != machine.MachineState_MACHINE_STATE_RUNNING {
		t.Fatalf("recovered = %v, %v", got.GetMachine().GetState(), err)
	}
}

func TestUnorderedPowerCannotChangeNumberedHistory(t *testing.T) {
	h := newHost(t)
	req := poweredOn()
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	set := func(gen int64, p machine.Power) error {
		_, err := h.client().UpdatePower(t.Context(), &machine.UpdatePowerRequest{Ref: req.Ref, Generation: gen, Power: p})
		return err
	}
	if err := set(7, machine.Power_POWER_OFF); err != nil {
		t.Fatal(err)
	}
	if err := set(0, machine.Power_POWER_ON); err != nil {
		t.Fatal(err)
	}
	h.crash(t)
	if err := set(7, machine.Power_POWER_ON); status.Code(err) != codes.AlreadyExists {
		t.Errorf("changed generation 7: %v", err)
	}
	if err := set(7, machine.Power_POWER_OFF); err != nil {
		t.Errorf("replayed original generation 7: %v", err)
	}
}
func (h *host) signal(t *testing.T, name string) {
	t.Helper()
	if b, err := exec.Command("systemctl", "--user", "kill", "--signal="+name, h.name+"-run.service").CombinedOutput(); err != nil {
		t.Fatalf("%s: %v: %s", name, err, b)
	}
}

func TestEndpointRefusesUnsafeConfiguration(t *testing.T) {
	h := newHost(t)
	file := h.dir + "/keep"
	if err := os.WriteFile(file, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{"tcp://localhost:0", "unix://" + file, "unix://" + h.dir + "/machine.sock", "unix://" + h.dir + "/ambiguous.sock?other=true"} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		args := append([]string{}, h.cmd.Args[1:]...)
		out, err := exec.CommandContext(ctx, h.cmd.Path, append(args, "--endpoint="+endpoint, "--state-dir="+h.dir+"/second")...).CombinedOutput()
		if ctx.Err() != nil || err == nil {
			t.Errorf("accepted endpoint %s: %s", endpoint, out)
		}
		cancel()
	}
	b, err := os.ReadFile(file)
	if err != nil || string(b) != "existing" {
		t.Fatal("overwrote a non-socket endpoint")
	}
	if _, err := h.client().ListMachines(t.Context(), &machine.ListMachinesRequest{}); err != nil {
		t.Fatalf("interrupted original provider: %v", err)
	}
}
