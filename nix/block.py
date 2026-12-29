# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
import os
from datetime import timedelta

bindir = os.environ["ECTOBASE_VMTEST_BIN"]
host.start()
host.wait_for_unit("multi-user.target")
for name in ["provider", "client.test", "boot.raw"]:
    host.copy_from_host(f"{bindir}/{name}", "/" + name)

# Only the disposable host sees a loop device or a device-mapper table.
# Delay writes but allow immediate reads, including those by udev.
host.succeed("chmod +x /provider /client.test && truncate -s 8M /boot.raw")
host.succeed("truncate -s 64M /pool.raw && mkfs.ext4 -q /pool.raw")
host.succeed("mkdir /pool && mount -o loop /pool.raw /pool && cp /boot.raw /pool/os")
loop = host.succeed("losetup --find --show /pool/os").strip()
host.succeed(f"dmsetup create staged --table '0 16384 delay {loop} 0 0 {loop} 0 12000'")
host.wait_until_succeeds("test -b /dev/mapper/staged")
host.succeed(
    "systemd-run --unit=provider /provider --tcg --qemu=$(command -v qemu-system-x86_64)"
)
host.wait_until_succeeds("test -S /run/ectobase/eri/machine.sock")

with subtest("An outstanding write prevents guest execution"):
    host.succeed(
        "systemd-run --unit=writer --setenv=PATH=/run/current-system/sw/bin "
        "sh -ec 'dd if=/dev/zero of=/dev/mapper/staged "
        "oflag=direct bs=4096 seek=1 count=1 && touch /written'"
    )
    # dm-delay can hold a write before it reaches any block stat counter.
    host.wait_until_succeeds(
        "dmsetup status staged | grep -q ' delay 0 1 0$'",
        timeout=timedelta(seconds=5),
    )
    host.succeed("/client.test -test.v -test.run TestBusy")
    host.fail("test -e /written")
    host.wait_until_succeeds("test -e /written", timeout=timedelta(seconds=30))

with subtest("A linear mapping waits for its backing queue too"):
    host.succeed(f"dmsetup reload staged --table '0 16384 linear {loop} 0' && dmsetup resume staged")
    host.succeed("mountpoint -q /pool && fsfreeze -f /pool")
    try:
        host.succeed(
            f"systemd-run --unit=second-writer dd if=/dev/zero of={loop} "
            "oflag=direct bs=4096 seek=2 count=1"
        )
        host.wait_until_succeeds(
            "awk '$9 > 0 { ok=1 } END { exit !ok }' /sys/class/block/" + loop.split("/")[-1] + "/stat",
            timeout=timedelta(seconds=5),
        )
        host.succeed("/client.test -test.v -test.run TestBusy")
    finally:
        host.succeed("fsfreeze -u /pool")

with subtest("The same execution boots after the write drains"):
    host.succeed("/client.test -test.v -test.run TestReady")
    host.wait_until_succeeds(
        "dd if=/dev/mapper/staged bs=4096 count=1 iflag=direct | "
        "dd bs=512 skip=1 count=1 | grep -aq '^QEMU booted'",
        timeout=timedelta(seconds=15),
    )
    host.succeed("/client.test -test.v -test.run TestDelete")
    host.succeed("dmsetup remove --retry staged")
    host.succeed(f"losetup -d {loop}")
    host.succeed("umount /pool")
