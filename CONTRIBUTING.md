# Contributing

Follow the [ectobase conventions](https://ectobase.dev/contribute/conventions/)
and the [ERI contract](https://ectobase.dev/reference/eri/machine-runtime/).
Use Go on Linux x86-64. Start each change with a failing test through ERI or
the executable. Change one behavior at a time. Exercise QEMU itself for claims
about the guest, process lifetime or device ownership.

Use `nix develop path:./nix` and set `GOWORK=off` to test the pinned ERI.
Run `make fmt tidy lint test`. Use `make test-network test-conformance` for
VM changes, `make test-uefi` for firmware or guest data, and `make test-host`
for block storage or system units. Use `make test-simulator` to check placement
and offline moves between runtimes. [The README](README.md) lists the tools
and host requirements.

Give Go files this header.

```go
// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0
```

Open a pull request with a Conventional Commit title. Sign commits with a
key GitHub can verify and use `git commit -s` for the
[Developer Certificate of Origin](https://developercertificate.org/).
The author's sign-off is the only trailer. Review any AI-assisted changes
before signing.
