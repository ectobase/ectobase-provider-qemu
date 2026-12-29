// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Command ectobase-qemu-machineruntime serves ERI at a host-local socket.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/launcher"
	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/vmstate"
	"github.com/ectobase/ectobase-provider-qemu/pkg/runtime"
)

func main() {
	syscall.Umask(0077)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	var units launcher.SystemdOptions
	endpoint := flag.String("endpoint", "unix:///run/ectobase/eri/machine.sock", "Host-local ERI Unix socket")
	dir := flag.String("state-dir", "/var/lib/ectobase-qemu", "Private state directory")
	flag.BoolVar(&units.User, "systemd-user", false, "Use the user systemd manager for development")
	flag.StringVar(&units.Prefix, "unit-prefix", "ectobase-qemu-", "Prefix of this runtime's systemd units")
	flag.StringVar(&units.Slice, "slice", "ectobase-qemu.slice", "Dedicated systemd slice")
	qemu := flag.String("qemu", "qemu-system-x86_64", "QEMU executable")
	firmware := flag.String("firmware", "", "Absolute path to a stateless firmware ROM, such as OVMF.fd (default QEMU BIOS)")
	tcg := flag.Bool("tcg", false, "Use software emulation for development instead of KVM")
	flag.Parse()
	bin, err := exec.LookPath(*qemu)
	if err != nil {
		return err
	}
	if flag.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments")
	}
	if !*tcg {
		f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("KVM unavailable: %w", err)
		}
		_ = f.Close()
	}
	if !vmstate.ValidID(units.Prefix) || !strings.HasSuffix(units.Slice, ".slice") || !vmstate.ValidID(units.Slice) {
		return fmt.Errorf("invalid unit prefix or slice")
	}
	l, err := listen(*endpoint)
	if err != nil {
		return err
	}
	defer func() { _ = l.Close() }()
	manager, err := launcher.NewSystemd(ctx, units)
	if err != nil {
		return err
	}
	defer manager.Close()
	// Keep a stalled UART from accumulating minutes of console input.
	g := grpc.NewServer(grpc.WaitForHandlers(true), grpc.StaticStreamWindowSize(64<<10), grpc.StaticConnWindowSize(4<<20))
	closeDir, err := runtime.Register(g, runtime.Config{
		StateDir: *dir, Manager: manager, QEMU: bin, Units: units, Firmware: *firmware, TCG: *tcg,
	})
	if err != nil {
		return err
	}
	defer closeDir()
	done := make(chan error, 1)
	go func() { done <- g.Serve(l) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		g.Stop()
		return nil
	}
}

// Remove only a stale socket. A timeout does not prove the owner is gone.
func listen(endpoint string) (net.Listener, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "unix" || u.Host != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || !filepath.IsAbs(u.Path) {
		return nil, fmt.Errorf("endpoint must be unix:///absolute/path")
	}
	if err := os.MkdirAll(filepath.Dir(u.Path), 0755); err != nil {
		return nil, err
	}
	// A second starter must not remove a socket bound by the first
	// between its stale check and unlink.
	lock, err := os.OpenFile(u.Path+".lock", os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, fmt.Errorf("endpoint locked: %w", err)
	}
	if fi, err := os.Lstat(u.Path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("endpoint exists and is not a socket")
		}
		c, err := net.DialTimeout("unix", u.Path, time.Second)
		if err == nil {
			_ = c.Close()
			return nil, fmt.Errorf("endpoint in use")
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, err
		}
		if err := os.Remove(u.Path); err != nil {
			return nil, err
		}
	}
	l, err := net.Listen("unix", u.Path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(u.Path, 0600); err != nil {
		_ = l.Close()
		return nil, err
	}
	return l, nil
}
