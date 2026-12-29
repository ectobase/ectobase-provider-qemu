// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package stagedtap opens network plugin queues without creating links.
package stagedtap

import (
	"os"
	"runtime"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/tapdev"

	"golang.org/x/sys/unix"
)

// Open takes queues on an existing TAP, or fails if the plugin has removed it.
func Open(name string, queues int) ([]*os.File, error) {
	// TUNSETIFF can create a device if it vanishes before the ioctl.
	// Use a disposable OS thread with no capabilities. Exiting the
	// locked goroutine retires the thread rather than returning it to Go.
	var files []*os.File
	var err error
	done := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer close(done)
		header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
		var empty [2]unix.CapUserData
		err = unix.Capset(&header, &empty[0])
		if err == nil {
			files, err = tapdev.Open(name, queues)
		}
	}()
	<-done
	return files, err
}
