// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package blockio_test

import (
	"context"
	"io/fs"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ectobase/ectobase-provider-qemu/internal/blockio"
)

func TestDeviceMustBeIdle(t *testing.T) {
	sys := fstest.MapFS{
		"dev/block/8:0/queue/iostats": {Data: []byte("1\n")},
		"dev/block/8:0/slaves":        {Mode: fs.ModeDir},
	}
	for name, stat := range map[string]string{
		"busy":       "1 2 3 4 5 6 7 8 1 10 11",
		"incomplete": "1 2 3",
		"unknown":    "1 2 3 4 5 6 7 8 ? 10 11",
		"idle":       "1 2 3 4 5 6 7 8 0 10 11",
	} {
		sys["dev/block/8:0/stat"] = &fstest.MapFile{Data: []byte(stat)}
		if err := blockio.New(sys).Check(t.Context(), 8, 0); (err == nil) != (name == "idle") {
			t.Errorf("%s = %v", name, err)
		}
	}
	sys["dev/block/8:0/stat"] = &fstest.MapFile{Data: []byte("1 2 3 4 5 6 7 8 0 10 11")}
	sys["dev/block/8:0/queue/iostats"].Data = []byte("0\n")
	if err := blockio.New(sys).Check(t.Context(), 8, 0); err == nil {
		t.Fatal("zero requests counted with accounting off admitted a disk")
	}
}

func TestMappedDeviceWaitsForItsBackingDevice(t *testing.T) {
	sys := fstest.MapFS{
		"dev/block/253:0/queue/iostats":  {Data: []byte("1")},
		"dev/block/253:0/stat":           {Data: []byte("1 2 3 4 5 6 7 8 0 10 11")},
		"dev/block/253:0/slaves/rbd0":    {Mode: fs.ModeDir},
		"class/block/rbd0/queue/iostats": {Data: []byte("1")},
		"class/block/rbd0/stat":          {Data: []byte("1 2 3 4 5 6 7 8 1 10 11")},
		"class/block/rbd0/slaves":        {Mode: fs.ModeDir},
	}
	inspector := blockio.New(sys)
	if err := inspector.Check(t.Context(), 253, 0); err == nil {
		t.Fatal("mapped disk has an unanswered request underneath")
	}
	sys["class/block/rbd0/stat"].Data = []byte("1 2 3 4 5 6 7 8 0 10 11")
	if err := inspector.Check(t.Context(), 253, 0); err != nil {
		t.Fatal(err)
	}
}

type stalledSysfs struct {
	fs.FS
	wait    chan struct{}
	entered chan struct{}
}

func (s stalledSysfs) ReadFile(string) ([]byte, error) {
	s.entered <- struct{}{}
	<-s.wait
	return nil, fs.ErrInvalid
}

func TestBlockedAccountingCannotConsumeAnotherWorker(t *testing.T) {
	sys := stalledSysfs{FS: fstest.MapFS{}, wait: make(chan struct{}), entered: make(chan struct{}, 2)}
	defer close(sys.wait)
	inspector := blockio.New(sys)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 2)
	go func() { done <- inspector.Check(ctx, 8, 1) }()
	<-sys.entered
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled check succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("a blocked sysfs read outlived cancellation of the RPC")
	}
	go func() { done <- inspector.Check(t.Context(), 8, 1) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("blocked check treated as success")
		}
	case <-sys.entered:
		t.Fatal("a second worker got stuck on this device")
	case <-time.After(time.Second):
		t.Fatal("retry blocked on a stale read")
	}
}
