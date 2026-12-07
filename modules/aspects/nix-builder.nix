# nix-builder: a host that nixbot (../hosts/nixbot/) offloads builds to, as
# a Nix remote builder over ssh-ng. Included by the hellebores
# (./hellebore-node.nix).
#
# The user `nix-builder` takes only nixbot's key (keys.nixbotBuilder), only
# from the cluster's pod and node networks (nixbot's VM is a pod; whether
# Cilium keeps the pod address or masquerades it to the node's on the way
# to a node address, both are covered), and only to run the Nix daemon
# protocol: every ssh option is off (`restrict`) and the command is forced.
#
# It is a trusted Nix user: ssh-ng needs that to build input-addressed
# derivations sent from another store, and to import nixbot's unsigned
# build inputs. Trusted is root-equivalent on this host (a trusted client
# can set daemon options that run programs), so nixbot's VM is as trusted
# as a node; it gets deploy rights in P5 anyway. The alternative, an
# untrusted user and a signing key on nixbot that builders trust, is a
# follow-up if CI is ever meant to be less trusted than the nodes.
#
# The daemon is capped so builds can't starve the node: the kubelet
# reserves only 4 GiB and 2 CPUs for everything outside pods
# (systemReserved, ../kubernetes/node/kubelet.nix), and OSDs and VMs live
# here too. MemoryHigh throttles and reclaims first; MemoryMax is the
# hard stop, killing a build rather than letting the kernel pick an OSD.
# Low CPU and IO weight let pods win under contention while builds still
# use idle cores. The cap applies to
# every build on the node, including an operator's `just switch` built
# there.
#
# Sized from nixbot's first build (2026-12-07): at 10G high / 12G max, a
# CUDA build for dandelion0 (ninja -j32, ~185 nvcc processes) sat at 10.7G
# and was stalled on reclaim 13% of the time (memory.pressure `full`),
# while the node had 21G available. 16G / 20G leaves the node well over
# half its 62G for pods, OSDs and VMs (they used 17-49% then).
{ ipam, keys, ... }:
{
  den.aspects.nix-builder.nixos =
    { lib, ... }:
    let
      cluster = ipam.kubernetes.clusters.hellebore;
      nodeNet = ipam.networks.${cluster.networks.node};
      from = lib.concatStringsSep "," [
        cluster.pods.ipv4
        cluster.pods.ipv6
        nodeNet.ipv4
        nodeNet.ula
      ];
    in
    lib.mkIf (keys.nixbotBuilder != null) {
      users.users.nix-builder = {
        isSystemUser = true;
        group = "nix-builder";
        # sshd runs the forced command through the login shell.
        useDefaultShell = true;
        openssh.authorizedKeys.keys = [
          ''restrict,from="${from}",command="nix-daemon --stdio" ${keys.nixbotBuilder}''
        ];
      };
      users.groups.nix-builder = { };
      nix.settings.trusted-users = [ "nix-builder" ];

      systemd.services.nix-daemon.serviceConfig = {
        MemoryHigh = "16G";
        MemoryMax = "20G";
        CPUWeight = 20;
        IOWeight = 20;
      };
      nix.daemonCPUSchedPolicy = "batch";
    };
}
