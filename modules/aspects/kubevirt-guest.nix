# The KubeVirt guest platform: a NixOS host that is a VirtualMachine on a
# Kubernetes cluster (../kubernetes/apps/kubevirt.nix), declared in
# ../hosts.nix like any other host, with a `kubevirt` attr:
#
#   kubevirt = {
#     cluster = "hellebore";   # which cluster runs it
#     namespace = "vms";       # where its VirtualMachine lives
#     cores = 2;
#     memory = "2Gi";          # guest RAM, requested in full
#     disk = "20Gi";           # root disk, ceph-block (RBD Block RWX)
#     identity = true;         # Keycloak workload identity, optional
#     kubernetesApi = true;    # its ServiceAccount's API token at /run/kubernetes, optional
#     dataDisks.home = { size = "50Gi"; mountPoint = "/home/x"; };  # optional
#     services.ssh = { tcp = [ 22 ]; address = null; };            # optional
#     network = { internet = true; nixCache = true; monitoring = true; egress = [ ]; ingress.tcp = [ 22 ]; };
#   };
#
# dataDisks, services and network are described in
# ../kubernetes/apps/kubevirt-vms.nix. The guest's part is the data disks'
# mounts, below: each by its serial, formatted ext4 by systemd-makefs on
# first boot and grown to the volume (growfs) on later ones.
#
# The cluster's `kubevirt-vms` aspect (../kubernetes/apps/kubevirt-vms.nix)
# turns that into the VirtualMachine, its ServiceAccount and Keycloak client.
# This aspect is the guest side.
#
# Lifecycle, like a microvm.nix guest in that the flake is the whole
# definition, but run like an ordinary host:
#
#   just k8s vm-install <vm>   build this host's disk image
#                              (system.build.image) and upload it into the
#                              VM's root DataVolume, which waits for exactly
#                              that; the first boot is already this config.
#   just k8s vm-switch <vm>    nixos-rebuild over ssh, reached through the API
#                              server (virtctl port-forward), no addresses.
#
# The root disk is persistent: changes are switched in place, no reboot, and
# node maintenance live-migrates the VM. Not microvm.nix's shared read-only
# store: KubeVirt cannot share a node's /nix/store into a guest, and an
# image rebuilt per change would mean a restart per change (rejected
# 2026-12-04).
#
# The platform is nixpkgs' own virtualisation/kubevirt.nix (BIOS GRUB on
# /dev/vda, which KubeVirt boots by default; an ext4 root labelled `nixos`
# that grows to the disk; serial console; qemu-guest-agent, which KubeVirt
# reads the guest's state from), minus cloud-init: the hostname, users and
# keys all come from this flake, so there is nothing for it to do.
#
# Networking is KubeVirt's masquerade binding, both families NATed to the
# pod's addresses (Cilium dual-stack; ../kubernetes/apps/cilium.nix). IPv4
# comes by DHCP from virt-launcher (10.0.2.2/24). IPv6 is static: every
# masquerade guest is fd10:0:2::2 behind fd10:0:2::1 (KubeVirt's default
# fd10:0:2::/120, pkg/network/link/address.go in v1.10), and virt-launcher
# offers that address by DHCPv6 but sends no router advertisement, so a
# DHCPv6 client would get an address and no route. systemd-networkd, the
# fleet's usual, configures both.
#
# DNS is a pod's resolv.conf, written statically: the cluster's DNS on both
# families, the search list of the VM's namespace, ndots:5. Not
# systemd-resolved, which applies search domains to single-label names only,
# so `<svc>.<namespace>` names would stop resolving as they do in pods; and
# not DHCP's, which carries no IPv6 server and no ndots.
#
# Nix cache: with `network.nixCache` the guest substitutes from its
# cluster's attic cache, as the nodes do (the same settings,
# ../kubernetes/apps/_nix-cache-client.nix), and the network policy lets
# it reach the cache. Pull only: pushing takes a token, and what is in the
# cache is signed by the key every node trusts.
#
# Secrets: sops-nix as everywhere, keyed off the guest's own sshd host key,
# which the first boot generates. Until that key is in .sops.yaml (and
# rekeyed) activation logs a decrypt failure for common.yaml's placeholder
# and carries on; read the key with `just k8s vm-host-key <vm>`.
#
# Identity: with `identity = true` the VM's pod carries the Keycloak token,
# shared in by virtiofs (tag `keycloak-token`), mounted here at
# /run/keycloak; read `config.shamrock.kubevirt.keycloakTokenPath`. Not at
# the pods' /var/run/secrets/keycloak: sops-nix owns /run/secrets as a
# symlink it swaps on every activation, which would hide a mount beneath it.
# The file is root:107, mode 640 (QEMU's group, the virt-launcher pod's
# fsGroup, passed through by virtiofs), so services that read it join the
# `keycloak-token` group, which has that gid.
{ ipam, keys, ... }:
{
  den.aspects.kubevirt-guest.includes = [
    (
      { host, ... }:
      {
        nixos =
          {
            config,
            lib,
            modulesPath,
            pkgs,
            ...
          }:
          let
            identity = host.kubevirt.identity or false;
            kubernetesApi = host.kubevirt.kubernetesApi or false;
            kt = import ../kubernetes/apps/_kubernetes-token.nix;
            cluster = ipam.kubernetes.clusters.${host.kubevirt.cluster};
            nixCache = import ../kubernetes/apps/_nix-cache-client.nix { inherit keys; };
            inherit (cluster) domain;
          in
          {
            imports = [ (modulesPath + "/virtualisation/kubevirt.nix") ];

            options.shamrock.kubevirt.keycloakTokenPath = lib.mkOption {
              type = lib.types.nullOr lib.types.str;
              readOnly = true;
              default = if identity then "/run/keycloak/token" else null;
              description = "The guest's Keycloak workload-identity token, re-read on every use (it rotates).";
            };
            options.shamrock.kubevirt.kubernetesTokenDir = lib.mkOption {
              type = lib.types.nullOr lib.types.str;
              readOnly = true;
              default = if kubernetesApi then kt.guestDir else null;
              description = "Where the guest's Kubernetes API token (`token`, rotating) and the cluster CA (`ca.crt`) are.";
            };

            config = lib.mkMerge [
              {
                services.cloud-init.enable = lib.mkForce false;
                image.baseName = host.hostName;
                # nixpkgs' image, without the root channel it seeds
                # (make-disk-image's copyChannel): channels are off fleet-wide,
                # and the leftover made every switch warn about them.
                system.build.kubevirtImage = lib.mkForce (
                  import (modulesPath + "/../lib/make-disk-image.nix") {
                    inherit lib config pkgs;
                    inherit (config.image) baseName;
                    format = "qcow2";
                    copyChannel = false;
                  }
                );
                # No hardware to load firmware into. ../base.nix's
                # not-detected.nix turns it on for every host; here it was
                # 825 MiB of a 2.3 GiB closure, and the image would not build
                # in herdr's 5.9 GB build tmpfs (2026-12-04).
                hardware.enableRedistributableFirmware = false;
                # vm-switch copies unsigned derivations in as the deploying
                # user (shamrock, wheel) and builds on the guest, as every
                # host's switch does; as on the hellebores.
                nix.settings.trusted-users = [ "@wheel" ];

                # See the header: masquerade, both families.
                networking.useNetworkd = true;
                networking.useDHCP = false;
                systemd.network.networks."10-pod" = {
                  matchConfig.Type = "ether";
                  networkConfig = {
                    DHCP = "ipv4";
                    IPv6AcceptRA = false;
                  };
                  dhcpV4Config = {
                    UseDNS = false;
                    UseDomains = false;
                  };
                  address = [ "fd10:0:2::2/120" ];
                  routes = [ { Gateway = "fd10:0:2::1"; } ];
                };
                services.resolved.enable = false;
                networking.nameservers = [
                  cluster.services.dnsIpv4
                  cluster.services.dnsIpv6
                ];
                networking.search = [
                  "${host.kubevirt.namespace}.svc.${domain}"
                  "svc.${domain}"
                  domain
                ];
                networking.resolvconf.extraOptions = [ "ndots:5" ];
              }
              {
                fileSystems = lib.mapAttrs' (
                  disk: d:
                  lib.nameValuePair d.mountPoint {
                    device = "/dev/disk/by-id/virtio-${disk}";
                    fsType = "ext4";
                    autoFormat = true;
                    autoResize = true;
                  }
                ) (host.kubevirt.dataDisks or { });
              }
              (lib.mkIf (host.kubevirt.network.nixCache or false) {
                nix.settings = nixCache.settings cluster;
              })
              # The Kubernetes API token and CA (`kubernetesApi`), the same
              # way: virtiofs, root:107 mode 640. A guest with both tokens has
              # gid 107 named keycloak-token; services join either group.
              (lib.mkIf kubernetesApi {
                users.groups.${if identity then "keycloak-token" else "kubernetes-token"}.gid = 107;
                fileSystems.${kt.guestDir} = {
                  device = kt.tag;
                  fsType = "virtiofs";
                  options = [
                    "ro"
                    "nofail"
                  ];
                };
              })
              (lib.mkIf identity {
                users.groups.keycloak-token.gid = 107;
                fileSystems."/run/keycloak" = {
                  device = "keycloak-token";
                  fsType = "virtiofs";
                  options = [
                    "ro"
                    "nofail"
                  ];
                };
              })
            ];
          };
      }
    )
  ];
}
