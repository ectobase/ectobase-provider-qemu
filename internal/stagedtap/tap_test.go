// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build network

package stagedtap_test

import (
	"os"
	"os/exec"
	"testing"

	"github.com/ectobase/ectobase-provider-cloud-hypervisor/pkg/tapdev"
	"github.com/ectobase/ectobase-provider-qemu/internal/stagedtap"
)

func TestOnlyExistingTap(t *testing.T) {
	if os.Getenv("QEMU_TEST_TAP_NAMESPACE") != "1" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "unshare", "--user", "--map-root-user", "--net", "--", "sh", "-ec", `
			ip tuntap add dev existing mode tap vnet_hdr user 0
			ip tuntap add dev multi mode tap vnet_hdr multi_queue user 0
			exec "$@"
		`, "test", exe, "-test.run=^TestOnlyExistingTap$")
		cmd.Env = append(os.Environ(), "QEMU_TEST_TAP_NAMESPACE=1")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("isolated TAP: %v: %s", err, b)
		}
		return
	}
	// The caller can create a TAP here. Opening a queue must still fail
	// if the device has disappeared since the runtime last saw the link.
	if files, err := stagedtap.Open("gone", 1); err == nil {
		tapdev.Close(files)
		t.Fatal("opening queues created the missing device")
	}
	files, err := stagedtap.Open("existing", 1)
	if err != nil {
		t.Fatal(err)
	}
	tapdev.Close(files)
	files, err = stagedtap.Open("multi", 2)
	if err != nil {
		t.Fatal(err)
	}
	tapdev.Close(files)
}
