// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package blockio checks Linux block request accounting before reuse of a staged disk.
package blockio

import (
	"context"
	"fmt"
	"io/fs"
	"strings"
	"sync"
)

// Inspector reads the host's sysfs.
type Inspector struct {
	sys     fs.FS
	reading sync.Map
}

// New uses a filesystem rooted at /sys.
func New(sys fs.FS) *Inspector { return &Inspector{sys: sys} }

// Check requires positive evidence that no requests remain on the device.
func (i *Inspector) Check(ctx context.Context, major, minor uint32) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := fmt.Sprintf("dev/block/%d:%d", major, minor)
	// Reading queue settings can itself block on the failed backend.
	// Keep at most one such reader per device. A retry needs a fresh result.
	if _, busy := i.reading.LoadOrStore(dir, struct{}{}); busy {
		return fmt.Errorf("a previous check of %s is blocked", dir)
	}
	done := make(chan error, 1)
	go func() {
		err := i.idle(dir)
		i.reading.Delete(dir)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (i *Inspector) idle(dir string) error {
	if err := i.checkMapper(dir); err != nil {
		return err
	}
	setting, err := fs.ReadFile(i.sys, dir+"/queue/iostats")
	if err != nil || strings.TrimSpace(string(setting)) != "1" {
		return fmt.Errorf("unknown block accounting at %s", dir)
	}
	data, err := fs.ReadFile(i.sys, dir+"/stat")
	if err != nil {
		return err
	}
	// The ninth field in Linux block statistics counts in-flight requests.
	fields := strings.Fields(string(data))
	if len(fields) < 9 || fields[8] != "0" {
		return fmt.Errorf("cannot establish that %s is idle", dir)
	}
	// A mapped device can stop counting while a request on a backing
	// device is still outstanding. Require all layers to be idle.
	backing, err := fs.ReadDir(i.sys, dir+"/slaves")
	if err != nil {
		return err
	}
	for _, e := range backing {
		if err := i.idle("class/block/" + e.Name()); err != nil {
			return err
		}
	}
	return nil
}
