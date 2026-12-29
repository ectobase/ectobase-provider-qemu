// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase/eri/eristatus"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/configdisk"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
	core "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	machine "github.com/ectobase/ectobase/eri/gen/ectobase/eri/machine/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"
)

type record struct {
	session *session
	*machine.CreateMachineRequest
	progress
}

type progress struct {
	NumberedPower        machine.Power
	PendingAdds          map[string]bool
	DetachedInterfaceIDs map[string]bool
	Starting             bool
	PendingEjects        map[string]bool
	Ports                map[string]int
	VolumeOrder          uint64
	Generation           int64
	Stopping             bool
}

type saved struct {
	Spec json.RawMessage
	progress
}

// A Machine and all its executions share one atomic write. The epoch and
// the spec it admits must survive a crash together.
type snapshot struct {
	Version int
	Epochs  subject.SubjectState
	Specs   map[string]saved
}

// Keep file operations on the locked directory even if the mount goes
// away between the identity check and the write. The seed formatter is
// a child process, so the path must refer to this process's descriptor.
func (s *server) root() string { return fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), s.dir.Fd()) }

func (s *server) checkRoot() error {
	locked, err := s.dir.Stat()
	current, statErr := os.Stat(s.dir.Name())
	if err != nil || statErr != nil || !os.SameFile(locked, current) {
		return s.fail(status.Error(codes.Unavailable, "lost the original state directory"))
	}
	return nil
}

func (s *server) encode(owner string) ([]byte, error) {
	epochs, _ := s.tracker.Snapshot(owner)
	snap := snapshot{Version: 1, Epochs: epochs, Specs: make(map[string]saved)}
	for id := range epochs.Holders {
		r := s.lookup(id)
		raw, err := protojson.Marshal(r.Spec)
		if err != nil {
			return nil, s.fail(status.Error(codes.Internal, "cannot encode machine"))
		}
		snap.Specs[id] = saved{Spec: raw, progress: r.progress}
	}
	return json.Marshal(snap)
}

func (s *server) save(owner string) error {
	data, err := s.encode(owner)
	if err != nil {
		return err
	}
	return s.writeSnapshot(owner, data, false)
}

func (s *server) writeSnapshot(owner string, data []byte, canRefuse bool) error {
	if err := s.checkRoot(); err != nil {
		return err
	}
	err := vmstate.WriteFileAtomic(filepath.Join(s.root(), owner+".json"), data)
	// A full disk before the rename is a definite refusal. Once the file
	// was renamed a directory sync error has an uncertain outcome.
	if canRefuse && (errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT)) {
		var pathErr *os.PathError
		var linkErr *os.LinkError
		if errors.As(err, &pathErr) && pathErr.Path != s.root() || errors.As(err, &linkErr) && linkErr.Op == "rename" {
			return eristatus.InsufficientCapacity("cannot reserve machine state")
		}
	}
	if err != nil {
		// Even a failed directory sync can follow a successful rename.
		// Stop serving the in-memory copy until a restart reads the disk.
		return s.fail(status.Error(codes.Unavailable, "cannot save machine state"))
	}
	return nil
}

// WriteFileAtomic normally removes these after a failed write. A crash
// before rename can leave a complete copy of the user's first-boot data.
var interruptedSnapshot = regexp.MustCompile(`^\.tmp-[a-zA-Z0-9][a-zA-Z0-9_.-]*\.json-[0-9]+$`)

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func (s *server) removeGuest(id string) error {
	path := s.vmDir(id)
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	if err := syncDirectory(filepath.Dir(path)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// A snapshot can be syntactically valid yet describe an impossible
// transition or two devices that would reuse the same descriptor set.
func (r *record) validSnapshot() bool {
	if validateResourcesAndPower(r.Spec) != nil || len(r.Spec.UserData) > configdisk.MaxUserData || validateDevices(r.Spec) != nil {
		return false
	}
	if r.Starting && r.Spec.Power != machine.Power_POWER_ON || r.Stopping && r.Spec.Power != machine.Power_POWER_OFF {
		return false
	}
	if r.Mode == core.GrantMode_GRANT_MODE_MIGRATION_TARGET && (r.Starting || r.Stopping) {
		return false
	}
	if r.Generation < 0 || r.Generation > 0 && r.NumberedPower != machine.Power_POWER_ON && r.NumberedPower != machine.Power_POWER_OFF {
		return false
	}
	keys := make(map[string]bool)
	for _, d := range r.devices() {
		keys[d.key()] = true
	}
	var used [ports + 1]bool
	for key, port := range r.Ports {
		if !keys[key] || port < 1 || port > ports || used[port] {
			return false
		}
		used[port] = true
	}
	for _, pending := range []map[string]bool{r.PendingAdds, r.PendingEjects} {
		for key, present := range pending {
			if !keys[key] || !present {
				return false
			}
		}
	}
	return true
}

func (s *server) restore() error {
	entries, err := os.ReadDir(s.root())
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() && interruptedSnapshot.MatchString(entry.Name()) {
			if err := os.Remove(filepath.Join(s.root(), entry.Name())); err != nil {
				return err
			}
			continue
		}
		owner, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("expected a regular snapshot for %s", owner)
		}
		data, err := os.ReadFile(filepath.Join(s.root(), entry.Name()))
		if err != nil {
			return err
		}
		var snap snapshot
		if !vmstate.ValidID(owner) || json.Unmarshal(data, &snap) != nil || snap.Version != 1 || len(snap.Specs) != len(snap.Epochs.Holders) {
			return fmt.Errorf("invalid state for %s", owner)
		}
		if err := s.tracker.Restore(owner, snap.Epochs); err != nil {
			return err
		}
		for id, h := range snap.Epochs.Holders {
			spec := &machine.MachineSpec{}
			if !vmstate.ValidID(id) || s.machines[id] != nil || s.released[id] != "" || protojson.Unmarshal(snap.Specs[id].Spec, spec) != nil {
				return fmt.Errorf("invalid execution of %s", owner)
			}
			r := &record{progress: snap.Specs[id].progress, CreateMachineRequest: &machine.CreateMachineRequest{
				Ref:  &machine.MachineRef{Id: id, MachineId: owner, Epoch: h.Epoch},
				Mode: core.GrantMode(h.Mode), Spec: spec,
			}}
			if !r.validSnapshot() {
				return fmt.Errorf("invalid stored machine %s", id)
			}
			s.machines[id] = r
		}
		for _, id := range snap.Epochs.ReleasedIDs {
			if !vmstate.ValidID(id) || s.machines[id] != nil || s.released[id] != "" {
				return fmt.Errorf("invalid deleted execution of %s", owner)
			}
			s.released[id] = owner
		}
	}
	return s.dir.Sync()
}

// The operator supplies an immutable ROM. Bind the state directory to
// its contents so moving it is safe and swapping it on restart fails.
func firmwareID(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	info, err := os.Stat(path)
	if !filepath.IsAbs(path) || err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", fmt.Errorf("firmware must be an absolute path to a nonempty ROM file")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sum.Sum(nil)), nil
}

// A changed unit namespace can turn a running guest into an apparent
// loss. Refuse to serve or stop anything if ownership is uncertain.
func (s *server) checkUnits() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	units, err := s.cfg.Manager.List(ctx)
	if err != nil {
		return fmt.Errorf("list guest units: %w", err)
	}
	for _, unit := range units {
		r := s.machines[unit.ID]
		if unit.Stamp != s.dir.Name() || r == nil || r.Mode != core.GrantMode_GRANT_MODE_ACTIVE || r.Spec.Power == machine.Power_POWER_OFF && !r.Stopping {
			return fmt.Errorf("unit %s has no matching execution in this state directory", unit.ID)
		}
	}
	type owner struct {
		StateDir, Prefix, Slice string
		User                    bool
		Firmware                string
		TCG                     bool
	}
	opts := s.cfg.Units
	rom, err := firmwareID(s.cfg.Firmware)
	if err != nil {
		return err
	}
	want := owner{s.dir.Name(), opts.Prefix, opts.Slice, opts.User, rom, s.cfg.TCG}
	path := filepath.Join(s.root(), "supervisor")
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) && len(s.machines) == 0 && len(s.released) == 0 {
		b, err = json.Marshal(want)
		if err != nil {
			return err
		}
		return vmstate.WriteFileAtomic(path, b)
	}
	if err != nil {
		return err
	}
	var got owner
	if json.Unmarshal(b, &got) != nil || got != want {
		return fmt.Errorf("state directory belongs to another systemd or guest configuration")
	}
	for id, r := range s.machines {
		if !r.Stopping {
			continue
		}
		st, err := s.unit(ctx, id)
		if err != nil {
			return err
		}
		if err := s.finishStop(ctx, r, st); err != nil {
			return err
		}
	}
	return nil
}

// Reserve temporary space through the end of the first launch. Two
// concurrent creates must not both budget the same free space. A short
// overestimate until the formatter returns is safe to retry.
type diskBudget struct {
	mu            sync.Mutex
	bytes, inodes uint64
}

func (s *server) reserveSpace(r *record, bytes int) (func(), error) {
	b := &s.space
	b.mu.Lock()
	defer b.mu.Unlock()
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(s.dir.Fd()), &st); err != nil {
		return nil, s.fail(status.Error(codes.Unavailable, "cannot check state directory"))
	}
	// Each atomic write needs a fresh inode. A first boot also needs
	// the VM directories, both sockets and another snapshot.
	inodes := uint64(1)
	if r.Starting {
		inodes += 5
		bytes *= 2
		if len(r.Spec.UserData) > 0 {
			inodes += 4
			bytes += (2 << 20) + len(r.Spec.UserData)
		}
	}
	need := uint64(bytes) + (inodes-1)*uint64(st.Bsize)
	if st.Files != 0 && st.Ffree < b.inodes+inodes || need+b.bytes > st.Bavail*uint64(st.Bsize) {
		return nil, eristatus.InsufficientCapacity("insufficient space for guest state")
	}
	b.bytes += need
	b.inodes += inodes
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.bytes -= need
		b.inodes -= inodes
	}, nil
}
