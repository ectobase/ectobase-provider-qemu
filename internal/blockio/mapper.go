// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package blockio

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// A target such as dm-delay can queue a write while both block stat
// counters are zero. Accept only the single, active linear mapping used
// for staged volumes. Query its status without flushing or changing it.
func (i *Inspector) checkMapper(dir string) error {
	if _, err := fs.Stat(i.sys, dir+"/dm"); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	dev, err := fs.ReadFile(i.sys, dir+"/dev")
	if err != nil {
		return err
	}
	var major, minor uint32
	if _, err := fmt.Sscanf(string(dev), "%d:%d", &major, &minor); err != nil {
		return err
	}
	control, err := os.Open("/dev/mapper/control")
	if err != nil {
		return err
	}
	defer func() { _ = control.Close() }()
	var reply struct {
		unix.DmIoctl
		target unix.DmTargetSpec
		data   [256]byte
	}
	reply.Version[0] = unix.DM_VERSION_MAJOR
	reply.Data_start = unix.SizeofDmIoctl
	reply.Data_size = uint32(unsafe.Sizeof(reply))
	reply.Dev = unix.Mkdev(major, minor)
	reply.Flags = unix.DM_NOFLUSH_FLAG
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, control.Fd(), unix.DM_TABLE_STATUS, uintptr(unsafe.Pointer(&reply))); errno != 0 {
		return errno
	}
	const uncertain = unix.DM_BUFFER_FULL_FLAG | unix.DM_SUSPEND_FLAG | unix.DM_INTERNAL_SUSPEND_FLAG | unix.DM_INACTIVE_PRESENT_FLAG
	if reply.Flags&uncertain != 0 || reply.Flags&unix.DM_ACTIVE_PRESENT_FLAG == 0 ||
		reply.Target_count != 1 || reply.Data_start != unix.SizeofDmIoctl || unix.ByteSliceToString(reply.target.Target_type[:]) != "linear" {
		return fmt.Errorf("cannot verify queues of mapping %s", dir)
	}
	return nil
}
