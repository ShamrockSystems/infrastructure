# nix-builder: a host that nixbot (../hosts/nixbot/) offloads builds to, as
# a Nix remote builder over ssh-ng. Included by the hellebores
# (./hellebore-node.nix), x86_64, and by helianthus-oci-a1flex4-24-000, the
# aarch64 builder (the NUT Pis and the a1flex4 itself).
#
# The user `nix-builder` takes only nixbot's key (keys.nixbotBuilder), only
# from the cluster's pod and node networks (nixbot's VM is a pod; whether
# Cilium keeps the pod address or masquerades it to the node's on the way
# to a node address, both are covered), and only to run the Nix daemon
# protocol: every ssh option is off (`restrict`) and the command is forced.
# Except on the a1flex4 (`shamrock.nixBuilder.restrictFrom = false`): it is
# a cloud VM and sees nixbot as the home's dynamic public address after
# greennet's NAT, so there the key alone decides, as with its deploy key
# (./deploy-target.nix). Unlike the deploy key this one is trusted (below),
# so a leaked key is root on the a1flex4; it already is on the hellebores,
# where only the source pin narrows it.
#
# It is a trusted Nix user: ssh-ng needs that to build input-addressed
# derivations sent from another store, and to import nixbot's unsigned
# build inputs. Trusted is root-equivalent on this host (a trusted client
# can set daemon options that run programs), so nixbot's VM is as trusted
# as a node; it gets deploy rights in P5 anyway. The alternative, an
# untrusted user and a signing key on nixbot that builders trust, is a
# follow-up if CI is ever meant to be less trusted than the nodes.
#
# The daemon is capped so builds can't starve the node (the numbers below
# are the hellebores'; `shamrock.nixBuilder` sets them per host): the kubelet
# reserves only 4 GiB and 2 CPUs for everything outside pods
# (systemReserved, ../kubernetes/node/kubelet.nix), and OSDs and VMs live
# here too. The cap applies to every build on the node, including an
# operator's `just switch` built there.
#
#   MemoryMax 20G   the hard stop: past it the kernel OOM-kills a build in
#                   this cgroup, not an OSD or a pod. nixbot then reports
#                   the check red, which says what to fix.
#   no MemoryHigh   it was 10G, then 16G (2026-12-07), and both were a
#                   trap: with no swap the kernel cannot reclaim a build's
#                   anonymous memory, so MemoryHigh parks the cgroup in
#                   reclaim for as long as it is over, instead of failing.
#                   A CUDA build for dandelion0 crawled for over an hour at
#                   10.7G of 10G (memory.pressure `full` 13-16%), and an
#                   operator's switch, whose gcc landed in the same cgroup,
#                   sat in D state for 30 minutes until the limit was
#                   lifted at runtime.
#   cores 12        each build's parallelism (NIX_BUILD_CORES, which make
#                   and ninja follow). nvcc at -j32 is ~185 processes and
#                   over 10G per CUDA build; two such builds at once
#                   (nixbot sends up to 2 per builder) at 12 jobs each
#                   fit under MemoryMax and leave cores for pods.
#   CPU, IO weight  low, so pods win under contention while builds still
#                   use idle cores.
{ ipam, keys, ... }:
{
  den.aspects.nix-builder.nixos =
    { config, lib, ... }:
    let
      cluster = ipam.kubernetes.clusters.hellebore;
      nodeNet = ipam.networks.${cluster.networks.node};
      cfg = config.shamrock.nixBuilder;
      keyOptions =
        "restrict"
        + lib.optionalString cfg.restrictFrom '',from="${lib.concatStringsSep "," cfg.from}"''
        + '',command="nix-daemon --stdio"'';
    in
    {
      options.shamrock.nixBuilder = {
        restrictFrom = lib.mkOption {
          type = lib.types.bool;
          default = true;
          description = "Accept nixbot's builder key only from the addresses in `from`.";
        };
        from = lib.mkOption {
          type = lib.types.listOf lib.types.str;
          default = [
            cluster.pods.ipv4
            cluster.pods.ipv6
            nodeNet.ipv4
            nodeNet.ula
          ];
          description = "Where the builder key is accepted from (sshd `from=`): by default the cluster's pod and node networks.";
        };
        cores = lib.mkOption {
          type = lib.types.ints.unsigned;
          default = 12;
          description = "Each build's parallelism (nix.settings.cores).";
        };
        memoryMax = lib.mkOption {
          type = lib.types.str;
          default = "20G";
          description = "nix-daemon's cgroup memory limit: past it the kernel OOM-kills a build, not the host's own services.";
        };
      };

      config = lib.mkIf (keys.nixbotBuilder != null) {
        users.users.nix-builder = {
          isSystemUser = true;
          group = "nix-builder";
          # sshd runs the forced command through the login shell.
          useDefaultShell = true;
          # Keep logind's user object alive across short-lived ssh-ng build
          # sessions: switch-to-configuration-ng queries ListUsers and fails
          # fatally (`Unknown object '/org/freedesktop/login1/user/_<uid>'`) if a
          # user manager finishes tearing down mid-switch, which rolled back
          # hellebore0 on 2026-12-08 right after nixbot built its closure there.
          linger = true;
          openssh.authorizedKeys.keys = [ "${keyOptions} ${keys.nixbotBuilder}" ];
        };
        users.groups.nix-builder = { };
        nix.settings.trusted-users = [ "nix-builder" ];

        nix.settings.cores = cfg.cores;
        systemd.services.nix-daemon.serviceConfig = {
          MemoryMax = cfg.memoryMax;
          CPUWeight = 20;
          IOWeight = 20;
        };
        nix.daemonCPUSchedPolicy = "batch";
      };
    };
}
