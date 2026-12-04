# containerd, with nix-snapshotter as the snapshotter for every image.
#
# nix-snapshotter (github:pdtpartners/nix-snapshotter) does two jobs:
#   - It is containerd's snapshotter (a proxy plugin on its socket). Ordinary
#     registry images unpack as overlayfs layers as usual; layers that are
#     Nix store paths are bind-mounted from /nix/store instead of copied.
#   - It is the kubelet's CRI image service, so a Pod can name an image as
#     `nix:0/nix/store/...-image.tar` and have it "pulled" from the local
#     store (or a substituter). Everything else it passes through to
#     containerd.
#
# So a bug in it stops every image pull, not only Nix ones. Its maintenance
# is thin (last commit 2026-02-24, v0.4.0, built against containerd 2.0.5's
# API while nixpkgs ships 2.3). CoreDNS runs from a Nix image
# (../apps/coredns.nix) so a regression shows up at once.
#
# Only the package is taken from the flake; its NixOS modules are not used.
# They write containerd config for runc with SystemdCgroup off and drag in
# its k3s integration, and the unit below is all that is needed.
#
# containerd's config stays in the version-2 layout because nixpkgs' module
# pins `version = 2`; containerd 2.x migrates it on load, and the module's
# build-time `containerd config dump` check rejects anything it cannot read.
{ inputs, ... }:
{
  den.aspects.kubernetes-containerd.nixos =
    {
      config,
      lib,
      pkgs,
      ...
    }:
    let
      nix-snapshotter = pkgs.callPackage "${inputs.nix-snapshotter}/package.nix" {
        inherit (inputs.nix-snapshotter.inputs) globset;
      };

      socket = "/run/nix-snapshotter/nix-snapshotter.sock";
      containerdSocket = "/run/containerd/containerd.sock";

      snapshotterConfig = (pkgs.formats.toml { }).generate "nix-snapshotter.toml" {
        address = socket;
        image_service = {
          enable = true;
          containerd_address = containerdSocket;
        };
      };
    in
    {
      options.shamrock.kubernetes.nix-snapshotter = lib.mkOption {
        type = lib.types.package;
        readOnly = true;
        description = "nix-snapshotter, whose passthru.buildImage builds `nix:0` images.";
      };

      config = {
        shamrock.kubernetes.nix-snapshotter = nix-snapshotter;

        virtualisation.containerd = {
          enable = true;
          settings = {
            plugins."io.containerd.grpc.v1.cri" = {
              containerd = {
                snapshotter = "nix";
                default_runtime_name = "runc";
                # The kubelet uses the systemd cgroup driver; both must agree.
                runtimes.runc = {
                  runtime_type = "io.containerd.runc.v2";
                  options.SystemdCgroup = true;
                };
              };
              # Raw block volumes (volumeMode: Block) are handed to the
              # container owned by its runAsUser/runAsGroup rather than
              # root. KubeVirt (QEMU as uid 107) and CDI's importer run as
              # non-root and open their disks' block devices directly; without
              # this every import into ceph-block failed with "blockdev:
              # cannot open /dev/cdi-block-volume: Permission denied"
              # (2026-12-04). Kubernetes' own recommendation for runtimes
              # where block devices are used by non-root containers.
              device_ownership_from_security_context = true;
              # Cilium's agent installs its CNI binary and config into these
              # on start. loopback is the one plugin containerd itself needs.
              cni = {
                bin_dir = "/opt/cni/bin";
                conf_dir = "/etc/cni/net.d";
              };
            };
            plugins."io.containerd.transfer.v1.local".unpack_config = [
              {
                platform = "linux/amd64";
                snapshotter = "nix";
              }
            ];
            proxy_plugins.nix = {
              type = "snapshot";
              address = socket;
            };
          };
        };

        systemd.tmpfiles.rules = [
          "d /opt/cni/bin 0755 root root -"
          "L+ /opt/cni/bin/loopback - - - - ${pkgs.cni-plugins}/bin/loopback"
          "d /etc/cni/net.d 0755 root root -"
        ];

        systemd.services.containerd = {
          wants = [ "nix-snapshotter.service" ];
          after = [ "nix-snapshotter.service" ];
        };

        # The unit nix-snapshotter's own module would write, minus rootless
        # and k3s. It realises store paths through the host's Nix daemon.
        systemd.services.nix-snapshotter = {
          description = "nix-snapshotter, containerd snapshotter and CRI image service for Nix store paths";
          wantedBy = [ "multi-user.target" ];
          after = [ "network.target" ];
          partOf = [ "containerd.service" ];
          path = [ config.nix.package ];
          serviceConfig = {
            Type = "notify";
            Delegate = "yes";
            KillMode = "mixed";
            Restart = "always";
            RestartSec = "2";
            StateDirectory = "nix-snapshotter";
            RuntimeDirectory = "nix-snapshotter";
            RuntimeDirectoryPreserve = "yes";
            ExecStart = "${nix-snapshotter}/bin/nix-snapshotter --config ${snapshotterConfig}";
          };
        };
      };
    };
}
