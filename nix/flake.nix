# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
{
  description = "QEMU machine runtime development tools and test guest";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
  inputs.ectobase = {
    url = "github:ectobase/ectobase/5a3ed483d59f53855d3ff771a155c9094405f35f";
    flake = false;
  };
  # Exercise the same UEFI guest as the Cloud Hypervisor provider in go.mod.
  inputs.cloud-hypervisor = {
    url = "github:ectobase/ectobase-provider-cloud-hypervisor/1def39304362a7b93286c47ded457fd6c3b2b9fd";
    flake = false;
  };

  outputs = { nixpkgs, ectobase, cloud-hypervisor, ... }:
    let
      system = "x86_64-linux";
      pkgs = import nixpkgs { inherit system; };
      vmtest = import (ectobase + "/lib/vmtest.nix");
    in {
      packages.${system} = {
        test-guest = pkgs.callPackage (cloud-hypervisor + "/nix/test-guest.nix") { };
        simulator-tools = pkgs.runCommand "ectobase-simulator-tools" { } ''
          mkdir -p $out/bin
          ln -s ${ectobase} $out/core
          ln -s ${cloud-hypervisor} $out/provider
          ln -s ${pkgs.OVMF-cloud-hypervisor.firmware} $out/CLOUDHV.fd
          ln -s ${pkgs.etcd}/bin/etcd ${pkgs.kubernetes}/bin/kube-{apiserver,controller-manager} \
            ${pkgs.cloud-hypervisor}/bin/cloud-hypervisor $out/bin/
        '';
      };
      checks.${system}.vm-block = vmtest.mkTest {
        inherit pkgs;
        name = "qemu-block";
        needsVMs = "the test owns its kernel, device mapper and delayed I/O";
        machines.host = {
          virtualisation.memorySize = 1536;
          virtualisation.cores = 2;
          boot.kernelModules = [ "loop" "dm_mod" "dm_delay" ];
          environment.systemPackages = with pkgs; [ lvm2 util-linux qemu_full ];
        };
        testScript = builtins.readFile ./block.py;
      };
      devShells.${system}.default = pkgs.mkShell {
        packages = with pkgs; [
          go golangci-lint gnumake git binutils
          qemu_full dosfstools mtools iproute2 util-linux systemd
          (vmtest.program { inherit pkgs; })
        ];
        ECTOBASE_QEMU_FIRMWARE = "${pkgs.OVMF.fd}/FV/OVMF.fd";
      };
    };
}
