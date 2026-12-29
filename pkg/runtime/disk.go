// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"slices"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase-provider-qemu/internal/blockio"
	"github.com/ectobase/ectobase/eri/eristatus"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
)

var blockQueues = blockio.New(os.DirFS("/sys"))

// A QEMU block node name has at most 31 bytes. It must identify the
// same disk even when the record of an in-progress plug is missing.
func diskNode(name string) string {
	digest := sha256.Sum256([]byte(name))
	return fmt.Sprintf("volume-%x", digest[:12])
}

type volumeDevice struct{ *machine.Volume }

func (d volumeDevice) key() string { return "disk-" + d.GetName() }

// A serial can be empty or shared. Tag the file node from the descriptor
// actually passed to QEMU. The raw node stays addressable by name alone
// so DetachVolume can still remove an otherwise unrecorded disk.
func (d volumeDevice) fileNode(info os.FileInfo) string {
	st := info.Sys().(*syscall.Stat_t)
	digest := sha256.Sum256(fmt.Appendf(nil, "%q %q %t %d:%d:%d", d.Name, d.AttachmentId, d.ReadOnly, st.Dev, st.Ino, st.Rdev))
	return fmt.Sprintf("staged-%x", digest[:12])
}

func (d volumeDevice) confirm(m *monitor) error {
	if err := m.checkProperty(d, "serial", d.Serial); err != nil {
		return err
	}
	info, err := os.Stat(d.Device.GetBlockPath())
	if err != nil {
		return status.Error(codes.Unavailable, "cannot verify the staged disk")
	}
	// query-blockstats ties each virtio frontend to its raw node and
	// that node's underlying file in a single monitor reply.
	var disks []struct {
		Qdev   string
		Node   string `json:"node-name"`
		Parent struct {
			Node string `json:"node-name"`
		}
	}
	if err := m.execute("query-blockstats", nil, &disks); err != nil {
		return status.Errorf(codes.Unavailable, "inspect disk backing: %v", err)
	}
	for _, disk := range disks {
		if disk.Qdev == "/machine/peripheral/"+d.key()+"/virtio-backend" &&
			disk.Node == diskNode(d.Name) && disk.Parent.Node == d.fileNode(info) {
			return nil
		}
	}
	return eristatus.Conflict("guest disk has a different backing")
}

func (d volumeDevice) addTo(spec *machine.MachineSpec) {
	spec.Volumes = append(slices.Clone(spec.Volumes), d.Volume)
}

func (d volumeDevice) removeFrom(spec *machine.MachineSpec) {
	spec.Volumes = slices.DeleteFunc(slices.Clone(spec.Volumes), func(v *machine.Volume) bool { return v.Name == d.Name })
}

// Pass only the opened descriptor. The VMM needs no write access to
// other paths or block devices, even to hot-plug a disk.
// An explicit raw layer prevents QEMU from probing a tenant's image.
func (d volumeDevice) plug(ctx context.Context, m *monitor, port int) error {
	v := d.Volume
	path := v.Device.GetBlockPath()
	info, err := os.Stat(path)
	if err != nil {
		return status.Error(codes.Unavailable, "staged disk is missing")
	}
	driver := "file"
	if info.Mode()&os.ModeDevice != 0 && info.Mode()&os.ModeCharDevice == 0 {
		driver = "host_device"
	} else if !info.Mode().IsRegular() {
		return status.Error(codes.InvalidArgument, "expected a block device or raw file")
	}
	flags := os.O_RDWR
	if v.ReadOnly {
		flags = os.O_RDONLY
	}
	f, err := os.OpenFile(path, flags|unix.O_DIRECT, 0)
	if err != nil {
		return status.Error(codes.Unavailable, "cannot open staged disk for direct I/O")
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return status.Error(codes.Unavailable, "staged disk changed")
	}
	// The lock follows the open file description through SCM_RIGHTS and
	// survives our restart. Shared readers cannot overlap a writer.
	lock := unix.LOCK_EX
	if v.ReadOnly {
		lock = unix.LOCK_SH
	}
	if err := unix.Flock(int(f.Fd()), lock|unix.LOCK_NB); err != nil {
		return status.Error(codes.Unavailable, "staged disk is still in use")
	}
	if driver == "host_device" {
		dev := opened.Sys().(*syscall.Stat_t).Rdev
		if err := blockQueues.Check(ctx, unix.Major(dev), unix.Minor(dev)); err != nil {
			return status.Error(codes.Unavailable, "cannot confirm that previous block requests have drained")
		}
	}
	set := map[string]any{"fdset-id": port}
	if err := m.sendFile("add-fd", set, f); err != nil {
		return status.Errorf(codes.Unavailable, "pass disk: %v", err)
	}
	node := diskNode(v.Name)
	err = m.execute("blockdev-add", map[string]any{
		"node-name": node, "driver": "raw", "read-only": v.ReadOnly,
		"file": map[string]any{"driver": driver, "node-name": d.fileNode(opened), "filename": "/dev/fdset/" + strconv.Itoa(port), "read-only": v.ReadOnly, "cache": map[string]any{"direct": true}},
	}, nil)
	releaseErr := m.execute("remove-fd", set, nil)
	if err != nil {
		return status.Errorf(codes.Unavailable, "open disk: %v", err)
	}
	if releaseErr != nil {
		return status.Errorf(codes.Unavailable, "release disk descriptor: %v", releaseErr)
	}
	dev := map[string]any{"driver": "virtio-blk-pci", "drive": node, "id": d.key(), "bus": "port" + strconv.Itoa(port)}
	if v.BootOrder == 1 {
		dev["bootindex"] = 1
	}
	if v.Serial != "" {
		dev["serial"] = v.Serial
	}
	if err := m.execute("device_add", dev, nil); err != nil {
		return status.Errorf(codes.Unavailable, "attach disk: %v", err)
	}
	return nil
}

// SeaBIOS may enumerate root ports in PCI order before seeing a bootindex
// assigned over QMP. Put the boot disk first on the bus as well.
func orderedVolumes(volumes []*machine.Volume) []*machine.Volume {
	ordered := slices.Clone(volumes)
	slices.SortStableFunc(ordered, func(a, b *machine.Volume) int {
		return cmp.Compare(b.BootOrder, a.BootOrder)
	})
	return ordered
}

// A restart can leave the block node or a passed descriptor behind even
// without a frontend. Remove both before reporting a release or retrying.
func (d volumeDevice) release(m *monitor, port int) error {
	var nodes []struct {
		Name string `json:"node-name"`
	}
	if err := m.execute("query-named-block-nodes", map[string]any{"flat": true}, &nodes); err != nil {
		return status.Errorf(codes.Unavailable, "inspect block nodes: %v", err)
	}
	for _, n := range nodes {
		if n.Name == diskNode(d.Name) {
			if err := m.execute("blockdev-del", map[string]any{"node-name": n.Name}, nil); err != nil {
				return status.Errorf(codes.Unavailable, "release block node: %v", err)
			}
		}
	}
	if port == 0 {
		return nil
	}
	var sets []struct {
		ID  int `json:"fdset-id"`
		Fds []struct{ Fd int }
	}
	if err := m.execute("query-fdsets", nil, &sets); err != nil {
		return status.Errorf(codes.Unavailable, "inspect disk descriptors: %v", err)
	}
	for _, s := range sets {
		if s.ID == port && len(s.Fds) > 0 {
			if err := m.execute("remove-fd", map[string]any{"fdset-id": port}, nil); err != nil {
				return status.Errorf(codes.Unavailable, "release disk descriptor: %v", err)
			}
		}
	}
	return nil
}
