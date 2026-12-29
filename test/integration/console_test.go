// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

func (h *host) console(t *testing.T, ref *machine.MachineRef) (machine.MachineRuntime_ConsoleClient, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	c, err := h.client().Console(ctx)
	if err != nil {
		return nil, err
	}
	if err := c.Send(&machine.ConsoleRequest{Input: &machine.ConsoleRequest_Start{Start: &machine.ConsoleStart{Ref: ref}}}); err != nil {
		return nil, err
	}
	header, err := c.Header()
	if err != nil {
		return nil, err
	}
	if header == nil {
		_, err = c.Recv()
		return nil, err
	}
	return c, nil
}

func typeBytes(data []byte) *machine.ConsoleRequest {
	return &machine.ConsoleRequest{Input: &machine.ConsoleRequest_Stdin{Stdin: data}}
}

func TestAlreadyRevokedConsoleCannotBlockLaterEpochs(t *testing.T) {
	h := newHost(t)
	first, second, third := poweredOn(), poweredOn(), poweredOn()
	second.Ref.Id, second.Ref.Epoch, second.Spec.Power = "two", 2, machine.Power_POWER_OFF
	third.Ref.Id, third.Ref.Epoch, third.Spec.Power = "three", 3, machine.Power_POWER_OFF
	for _, req := range []*machine.CreateMachineRequest{first, second} {
		if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
			t.Fatal(err)
		}
	}
	// The first grant lost its console as soon as the second arrived.
	// Unresponsiveness of the first QEMU is now irrelevant.
	h.signal(t, "STOP")
	defer h.signal(t, "CONT")
	if _, err := h.client().CreateMachine(t.Context(), third); err != nil {
		t.Fatal(err)
	}
}

func blockedConsole(t *testing.T) (*host, *machine.MachineRef, machine.MachineRuntime_ConsoleClient, func()) {
	t.Helper()
	h := newHost(t)
	req := poweredOn()
	v := bootDisk(t, "system")
	req.Spec.Volumes = []*machine.Volume{v}
	if _, err := h.client().CreateMachine(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(5 * time.Second)
	for !booted(t, v) {
		if time.Now().After(until) {
			t.Fatal("no boot marker")
		}
		time.Sleep(10 * time.Millisecond)
	}
	first, err := h.console(t, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Send(typeBytes([]byte("!"))); err != nil {
		t.Fatal(err)
	}
	if msg, err := first.Recv(); err != nil || !bytes.Contains(msg.GetStdout(), []byte("!")) {
		t.Fatalf("guest echo: %v, %v", msg, err)
	}
	h.signal(t, "STOP")
	resume := sync.OnceFunc(func() { h.signal(t, "CONT") })
	t.Cleanup(resume)
	if err := first.Send(typeBytes([]byte("old-input"))); err != nil {
		t.Fatal(err)
	}
	return h, req.Ref, first, resume
}

func TestBlockedConsoleCannotGrantPrematureTakeover(t *testing.T) {
	h, ref, first, resume := blockedConsole(t)
	for range 2 {
		if _, err := h.console(t, ref); status.Code(err) != codes.Unavailable {
			t.Fatalf("took over before the previous writer drained: %v", err)
		}
	}
	if _, err := first.Recv(); status.Code(err) != codes.Unavailable {
		t.Errorf("previous session reported takeover without a replacement: %v", err)
	}
	resume()
	if _, err := h.console(t, ref); err != nil {
		t.Fatalf("takeover after thaw: %v", err)
	}
}

func TestBlockedConsoleDoesNotReportAnUncommittedEpoch(t *testing.T) {
	h, ref, first, resume := blockedConsole(t)
	next := poweredOn()
	next.Ref.Id, next.Ref.Epoch, next.Spec.Power = "two", 2, machine.Power_POWER_OFF
	if _, err := h.client().CreateMachine(t.Context(), next); status.Code(err) != codes.Unavailable {
		t.Fatalf("new epoch with blocked input: %v", err)
	}
	if _, err := first.Recv(); status.Code(err) != codes.Unavailable {
		t.Errorf("previous session reported a change of epoch after refusal: %v", err)
	}
	resume()
	if _, err := h.console(t, ref); err != nil {
		t.Fatalf("original epoch should still be active: %v", err)
	}
}
