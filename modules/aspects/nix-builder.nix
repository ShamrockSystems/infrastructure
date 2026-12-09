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
# aarch64 (the NUT Pis, the a1flex4) is built here too, under qemu-user
# through binfmt_misc. Slow (5-20x), but nearly all of those systems
# substitute from cache.nixos.org: what is left to build is configuration
# files, plus our own nushell (Rust) and sops-install-secrets (Go), checked
# with a dry run on 2026-12-09. Chosen over the a1flex4 as a builder (its
# trusted key would have been unpinned on the internet, and it is a free
# instance that can be taken back) and over cross builds (a different store
# path for everything, so nothing substitutes and CI's systems wouldn't be
# the ones `just pi-switch` builds).
#
# The daemon is capped so builds can't starve the node: the kubelet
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
        # Keep logind's user object alive across short-lived ssh-ng build
        # sessions: switch-to-configuration-ng queries ListUsers and fails
        # fatally (`Unknown object '/org/freedesktop/login1/user/_<uid>'`) if a
        # user manager finishes tearing down mid-switch, which rolled back
        # hellebore0 on 2026-12-08 right after nixbot built its closure there.
        linger = true;
        openssh.authorizedKeys.keys = [
          ''restrict,from="${from}",command="nix-daemon --stdio" ${keys.nixbotBuilder}''
        ];
      };
      users.groups.nix-builder = { };
      nix.settings.trusted-users = [ "nix-builder" ];

      nix.settings.cores = 12;
      systemd.services.nix-daemon.serviceConfig = {
        MemoryMax = "20G";
        CPUWeight = 20;
        IOWeight = 20;
      };
      nix.daemonCPUSchedPolicy = "batch";

      # Registers qemu-user with binfmt_misc and gives the daemon
      # extra-platforms and the interpreter in its sandbox paths.
      boot.binfmt.emulatedSystems = [ "aarch64-linux" ];
    };
}
