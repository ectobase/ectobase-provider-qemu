# Which GPU workloads could benefit from QEMU?

**CUDA on an RTX 4090** has the clearest
comparison on the same hardware and guest image. The NVIDIA reports cover older
Cloud Hypervisor versions and omit the QEMU version. The source and command-line comparisons use
[ectobase's Cloud Hypervisor v55.0.0][pinned] and QEMU 11.1.2. There are no
hardware results here for that pair.

## What upstream reports show

| Setup | Cloud Hypervisor | QEMU |
|---|---|---|
| [AMD EPYC, whole RTX 4090][hmm], Ubuntu 24.04 guest, Linux 6.8.0-147, NVIDIA open driver 580.178.04 | On v51.1 and v54.0, the report shows a working `nvidia-smi` and a CUDA initialization failure with heterogeneous memory management (HMM) enabled. Reserving 64 GiB of address space for memory hotplug lets CUDA start. | With q35 and HMM enabled, CUDA starts in all 11 trials. |
| NVIDIA L40S-1Q vGPU, Ubuntu 22.04 host, SR-IOV with a mediated device (`mdev`) | The guest driver [fails to load on a modified v50.0][mdev-ch]. | [Guest `nvidia-smi` shows the profile][mdev-qemu] with driver 580.105.08. No workload result. |
| [NVIDIA L40S-1Q vGPU][vf], Ubuntu 24.04 host, Linux 6.8.0-90, NVIDIA's VFIO driver for an SR-IOV virtual function | On v49.0 the guest driver 580.105.08 fails to load. | The driver installs and the host shows an assignment. The guest sees no device. Usability remains unknown. |
| Intel Gen 6–9 integrated GPU as the primary VGA display with a legacy option ROM | [Upstream declines the required LPC bridge and VGA support][igd-ch]. The [v55 device options][device] lack this mode. | [QEMU documents legacy support][igd-qemu] with i440fx, compatible firmware, a ROM and guest address `00:02.0`. This does not apply to q35. |

The RTX report traces the failure to insufficient free guest physical address space
for HMM. Cloud Hypervisor v55 [divides the full 64-bit device window among PCI
segments][window]. QEMU's [q35 window][q35] depends on firmware placement and a
configurable minimum. Retest before attributing a failure to the hypervisor.

For the L40S, [NVIDIA lists both Ubuntu hosts][matrix] and [documents distinct QEMU
device paths][nvidia] for the two VFIO interfaces. Both use [QEMU's `vfio-pci`][vfio].
Test each separately.

Whole GPUs and peer-to-peer DMA alone are weak reasons to switch. Cloud Hypervisor
already [documents both][passthrough].

## What to verify before offering GPUs

1. Compare both versions on the same host and guest image. Record firmware, kernels,
   drivers and guest `/proc/iomem`. Keep HMM enabled, run `cuInit` and verify a CUDA
   computation. Repeat with the Cloud Hypervisor hotplug reservation. For vGPUs,
   confirm the licensed profile and run an accelerated graphics workload.
2. Check [host device allocation][devices]. [ERI's MachineSpec][spec]
   has no GPU field and the [Cloud Hypervisor provider][provider] excludes host
   devices. Verify reservation, reset and reassignment through ectobase, including
   quarantine after a failed reset. A standalone QEMU test cannot show that.

[pinned]: https://github.com/ectobase/ectobase-provider-cloud-hypervisor/blob/1def39304362a7b93286c47ded457fd6c3b2b9fd/docs/operate/live-migration.md#L53
[hmm]: https://github.com/cloud-hypervisor/cloud-hypervisor/issues/9269
[mdev-ch]: https://github.com/cloud-hypervisor/cloud-hypervisor/issues/7572#issuecomment-3676166940
[mdev-qemu]: https://github.com/cloud-hypervisor/cloud-hypervisor/issues/7572#issuecomment-3676310646
[vf]: https://github.com/cloud-hypervisor/cloud-hypervisor/issues/7572
[igd-ch]: https://github.com/cloud-hypervisor/cloud-hypervisor/issues/3211#issuecomment-936404657
[device]: https://github.com/cloud-hypervisor/cloud-hypervisor/blob/v55.0/vmm/src/config.rs#L2724-L2745
[igd-qemu]: https://github.com/qemu/qemu/blob/v11.1.2/docs/igd-assign.txt#L31-L71
[window]: https://github.com/cloud-hypervisor/cloud-hypervisor/blob/v55.0/vmm/src/device_manager.rs#L1274-L1293
[q35]: https://github.com/qemu/qemu/blob/v11.1.2/hw/pci-host/q35.c#L146-L174
[matrix]: https://docs.nvidia.com/vgpu/19.0/product-support-matrix/ubuntu.html
[nvidia]: https://docs.nvidia.com/vgpu/19.0/pdf/grid-vgpu-user-guide.pdf#page=84
[vfio]: https://github.com/qemu/qemu/blob/v11.1.2/hw/vfio/pci.c#L3582-L3609
[passthrough]: https://github.com/cloud-hypervisor/cloud-hypervisor/blob/v55.0/docs/vfio.md#L119-L142
[devices]: https://github.com/ectobase/ectobase/issues/8
[spec]: https://github.com/ectobase/ectobase/blob/23c6f8c4089866650853c20cf6ead8e249fb05c7/eri/proto/ectobase/eri/machine/v1alpha1/machine.proto#L306-L326
[provider]: https://github.com/ectobase/ectobase-provider-cloud-hypervisor/blob/1def39304362a7b93286c47ded457fd6c3b2b9fd/docs/index.md#L43-L52
