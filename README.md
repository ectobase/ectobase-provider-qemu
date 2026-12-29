# ectobase QEMU machine runtime

Run an ectobase Machine on a Linux x86-64 host with QEMU. This prototype serves
[ERI Identity and MachineRuntime][eri] on a private Unix socket. It supports
creation, inventory, power, disk and network changes, the serial console and
deletion. **Use it on a dedicated test host with trusted guests.**

## Which runtime to use

Keep [Cloud Hypervisor][ch] for its existing guests and for vhost-user.
Its live migration support is [disabled by default][ch-flags]. Use QEMU to
test an image with q35, SeaBIOS or OVMF, or to compare the
[GPU workloads](docs/gpu-compatibility.md) on dedicated hardware.
Neither ectobase provider can allocate a GPU today. [Host device allocation][devices]
needs an inventory, an exclusive reservation, a runtime handoff and evidence
of safe reset before the next tenant can use the card.

The computelet chooses the runtime through its socket. Use one runtime per
host. Keep a guest on hosts with the same CPU features, machine type, firmware
and device models. A cell label alone cannot select a compatible host inside
that cell. Use separate test cells until placement checks all of these
requirements. A class should describe the features the guest needs. Core
does not yet make that choice in a cell with both kinds of host.

QEMU advertises `live-migration=false`. A migration target stays inert, even
after a restart. No transfer or promotion runs. Only consider an offline move
after the source stops, the plugins release its devices and the image passes
a cold boot on the destination. An offline move loses RAM. A request that
requires live migration cannot use this host.

## Run a development host

Use Linux x86-64 with systemd, a user manager and access to `/dev/kvm`.
The development shell pins Go, QEMU, OVMF, the FAT tools and the test tools.
Use the explicit Nix path so Nix does not need to open a SHA-256 Git repository.

```sh
nix develop path:./nix
export GOWORK=off
make binaries
bin/ectobase-qemu-machineruntime \
  --systemd-user \
  --endpoint="unix://$XDG_RUNTIME_DIR/ectobase-qemu/machine.sock" \
  --state-dir="$HOME/.local/state/ectobase-qemu" \
  --firmware="$ECTOBASE_QEMU_FIRMWARE"
```

Give the local computelet that same endpoint. The socket is mode 0600. The
user manager gives the VM the privileges of your account and may end at logout.
Keep the socket, state and their parent directories private. The runtime trusts
the caller to supply authorized staged disk paths and TAPs.

Without Nix, use Go as specified in [go.mod](go.mod), `qemu-system-x86_64`,
`mkfs.vfat`, `mmd` and `mcopy` on PATH. Use `--qemu` to select an executable.
Without `--systemd-user`, the provider uses the system manager, limits guest
device access and makes only the guest directory writable in the systemd
sandbox. Defaults are `unix:///run/ectobase/eri/machine.sock` and
`/var/lib/ectobase-qemu`. Keep the system manager's executable, state and
firmware outside home directories. This sandbox still needs isolation review
before running untrusted workloads.

## What the guest sees

| Component | Behaviour |
|---|---|
| CPU and memory | q35 and the host CPU under KVM. Round up to whole vCPUs and MiB. Apply a CPU quota and allow 256 MiB above guest RAM for the VMM. `--tcg` selects software emulation and QEMU's `max` CPU for testing. |
| Firmware | QEMU's default SeaBIOS, or `--firmware=/absolute/path/to/OVMF.fd` for a combined, immutable UEFI ROM. Use the removable media boot path. EFI variables do not persist across power cycles. Pin QEMU and firmware on each host. |
| Disks | Staged raw block devices on virtio-blk, with the supplied serial and read-only flag. Boot order 1 selects one disk. Use its serial instead of assuming a Linux device name. Regular files are for tests on a filesystem that supports direct I/O. |
| Network | virtio-net with the supplied MAC, MTU and queue count on an existing TAP. The plugin grants access to the runtime's user. QEMU receives open queues. |
| Expansion | 28 PCIe root ports shared between disks and NICs. A hot unplug can return `Unavailable` until the guest completes ejection. Keep the staging or attachment until the call succeeds. |
| First boot | Up to 1 MiB of nonempty user data on a read-only FAT disk. Ignition uses an OpenStack config drive. Other data uses NoCloud. Only the original bytes survive retries. |
| Console | One serial session on COM1. A new caller takes over after the old input drains. A slow reader can lose output. There is no console history. |

Native storage connections, encryption in QEMU, vhost-user, VFIO and vDPA
are unsupported. The runtime rejects them before saving a new Machine.

The runtime counts each execution's memory limit against host RAM, including
stopped guests and migration targets. Configure computelet capacity to leave
room for the OS, other processes and the per-guest overhead. This accounting
does not pin pages or guarantee available RAM when other workloads compete.

## Ownership and restart

The runtime controls QEMU directly over [QMP][qmp]. A separate systemd unit
owns each process. This keeps one durable record of the execution and avoids
a second domain database in libvirt. The runtime has to provide the firmware,
device setup and process isolation itself.

1. Persist the grant and the first specification in one atomic file per Machine.
   Launch QEMU paused. Give it only the staged descriptors it needs. Confirm
   the active grant before allowing guest code to run.
2. Restart the provider with the same durable state, manager, `--unit-prefix`,
   `--slice`, acceleration and firmware. It checks the unit stamps and inspects
   QEMU. Reading inventory never starts a guest. Retry the original request to
   finish a pending start. A lost running guest is terminal for that execution.
   Keep each staged disk and TAP in place until detach succeeds. On a plug
   retry, the runtime checks the backing file or network attachment in QEMU.
   A matching serial number or MAC alone cannot identify the device.
3. Power off or delete through ERI. Both stop the unit directly, without a
   graceful guest shutdown. Quiesce applications before a planned stop. The
   runtime checks that no VMM task remains. A timeout is inconclusive. The
   volume plugin still has to settle outstanding writes before releasing a
   disk. Before reuse, the runtime
   requires direct I/O, a cooperating file lock and, for block devices, enabled
   I/O accounting and zero in-flight requests through the block stack.
   For device-mapper, use a single active linear mapping and give the
   provider permission to query `/dev/mapper/control`. A target such as
   [dm-delay][delay] can hold a write while block statistics show zero.

The state includes secrets. Never log requests, copy guest directories between
hosts or edit snapshots. Deletion removes the guest files and retains the
retired ID. If a durable write has an uncertain outcome, the provider stops
reporting ready. Resolve the storage problem and restart with the original
state. Do not remove the state to make a host start.

## Verify

Run these commands in the development shell. Each executable test builds
its own provider and uses private state, sockets and units.

| Command | What it exercises |
|---|---|
| `make fmt lint test` | Formatting, vet, lint, Go race tests, Identity conformance and ERI calls over gRPC. |
| `make test-integration` | A real guest, KVM and TCG, serial I/O, retries, crashes, disk access, first boot and shutdown. Requires a systemd user bus. Use `make test-integration testargs=-run=TestTCGGuest` without KVM. |
| `make test-network` | The integration tests plus real TAP queues and a full state disk. Requires unprivileged user, mount and network namespaces and `/dev/net/tun`. |
| `make test-uefi` | Boot the Cloud Hypervisor provider's Linux guest under OVMF. Check the first-boot data digest, send traffic over a staged TAP and verify disk and NIC hotplug and eject inside Linux. Same prerequisites as the network tests, plus the Nix guest. |
| `make test-host` | A disposable NixOS host with system units, a mapped block device and delayed I/O. Requires KVM for the outer VM. |
| `make test-conformance` | The selected [shared ERI cases][suite] for this runtime on two provider instances. Same prerequisites as the network tests. |
| `make test-simulator` | One cell with a QEMU host and a Cloud Hypervisor host. Requires KVM, a systemd user bus and the Nix shell. |

`make test-conformance RUN=TestMachineRuntime` includes the upstream live
migration cases. Those require a transfer and do not pass here.

The [mixed-cell test](test/simulator/mixed_test.go) uses the pinned core
simulator. It replaces the two default computelets with computelets connected
to the real providers. On successful staging, a test adapter substitutes a
private Linux disk for each synthetic volume path. Central places two
Machines, one per host. Linux answers over both serial consoles. After one
Machine is deleted, draining each host in turn moves the other Machine to
Cloud Hypervisor and back to QEMU. The test checks that the source acknowledges
deletion before the destination receives its first create request, including
attempts that fail under an earlier execution ID. It also checks a higher
epoch, an empty source inventory and the original disk marker after each
cold boot.

Both hosts share one physical machine. On the disposable CI runner, the
user manager fails to drop capabilities for Cloud Hypervisor. Only that
test step sets `ECTOBASE_TEST_CH_NO_SANDBOX=1`. Both VMMs then run the
pinned guest with the runner account's privileges. Local runs keep Cloud
Hypervisor's unit sandbox by default.

The test covers offline moves of a compatible image. It leaves physical GPU
support, storage fencing across hosts and placement by guest requirements
unverified.

[eri]: https://ectobase.dev/reference/eri/machine-runtime/
[ch]: https://github.com/ectobase/ectobase-provider-cloud-hypervisor
[ch-flags]: https://github.com/ectobase/ectobase-provider-cloud-hypervisor/blob/1def39304362a7b93286c47ded457fd6c3b2b9fd/cmd/ectobase-ch-machineruntime/flags.go#L88
[devices]: https://github.com/ectobase/ectobase/issues/8
[delay]: https://docs.kernel.org/admin-guide/device-mapper/delay.html
[qmp]: https://www.qemu.org/docs/master/interop/qmp-spec.html
[suite]: https://github.com/ectobase/ectobase/tree/5a3ed483d59f53855d3ff771a155c9094405f35f/eri/conformance
