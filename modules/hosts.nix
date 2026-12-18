# The fleet roster. Everything these hosts have in common lives in ./aspects,
# and each host's own aspect in ./hosts/<hostname>/; the facts here are the
# system, the stateVersion, and freeform attrs aspects read off `host`.
#
# `swapSizeGB` and `stateVersion` are freeform host attributes -- aspects read
# them back off `host`. stateVersion is pinned to the release each machine was
# first installed from and must never be bumped.
{ den, ipam, ... }:
{
  den.hosts.x86_64-linux = {
    helianthus-gcp-e2micro-000 = {
      stateVersion = "25.05";
      swapSizeGB = 6;
      users.shamrock = { };
    };
    helianthus-oci-e2-1micro-000 = {
      stateVersion = "25.05";
      swapSizeGB = 8;
      users.shamrock = { };
    };
    helianthus-oci-e2-1micro-001 = {
      stateVersion = "25.05";
      swapSizeGB = 8;
      users.shamrock = { };
    };

    # Bare-metal home network appliance. No swapSizeGB: it swaps to a partition
    # declared by its own hardware-configuration.nix, not to a file.
    greennet = {
      stateVersion = "26.05";
      users.shamrock = { };
    };

    # The rack's GPU node, captured from a manual 25.11 install. No
    # swapSizeGB: it swaps to a partition in its hardware-configuration.nix.
    # Its aspect is ./hosts/dandelion0/dandelion0.nix.
    dandelion0 = {
      stateVersion = "25.11";
      users.shamrock = { };
    };

    # Rack compute node 0, installed fresh from the 26.05 minimal ISO over an
    # old Talos install. No swap at all (Kubernetes): it is the first node of
    # the hellebore cluster (ipam.kubernetes.clusters.hellebore). Its aspect
    # is ./hosts/hellebore0/hellebore0.nix; `hellebore` is read by
    # ./aspects/hellebore-node.nix.
    hellebore0 = {
      stateVersion = "26.05";
      users.shamrock = { };
      hellebore = {
        trunkMac = "1a:4b:24:aa:f6:ae";
        storageMac = "1a:4b:24:aa:f6:ad";
        nvme = "nvme-CT500P310SSD8_25184FE99A10";
        osdDisks = [
          "wwn-0x5000cca01bc75ac4"
          "wwn-0x5000cca01bcb9ed8"
          "wwn-0x5000cca01bcda460"
          "wwn-0x5000cca01cdcb08c"
          "wwn-0x5000cca01cdcf644"
          "wwn-0x5000cca047005db0"
        ];
      };
    };

    # Rack compute node 1, installed from the 26.05 minimal ISO over an old
    # install, like hellebore0, and joined to the hellebore cluster. Its
    # aspect is ./hosts/hellebore1/hellebore1.nix. MACs confirmed by LLDP from the live ISO.
    hellebore1 = {
      stateVersion = "26.05";
      users.shamrock = { };
      hellebore = {
        trunkMac = "1a:4b:24:aa:a8:a7";
        storageMac = "1a:4b:24:aa:a8:a6";
        nvme = "nvme-CT500P310SSD8_25184FE9A0B9";
        osdDisks = [
          "wwn-0x5000cca01bd9d3c4"
          "wwn-0x5000cca01bdf42a0"
          "wwn-0x5000cca01cdc3500"
          "wwn-0x5000cca01cdca514"
          "wwn-0x5000cca01cdca824"
          "wwn-0x5000cca0480015a8"
        ];
      };
    };

    # Rack compute node 2, installed from the 26.05 minimal ISO like the other
    # two, and joined to the hellebore cluster. Its aspect is
    # ./hosts/hellebore2/hellebore2.nix. MACs confirmed by LLDP from the live ISO.
    hellebore2 = {
      stateVersion = "26.05";
      users.shamrock = { };
      hellebore = {
        trunkMac = "1a:4b:24:aa:f6:bc";
        storageMac = "1a:4b:24:aa:f6:bb";
        nvme = "nvme-CT500P310SSD8_25184FE99930";
        osdDisks = [
          "wwn-0x5000cca01bc9c270"
          "wwn-0x5000cca01bcb66e8"
          "wwn-0x5000cca047004fc4"
          "wwn-0x5000cca047005514"
          "wwn-0x5000cca0470056d0"
          "wwn-0x5000cca04702e9f8"
        ];
      };
    };
  };

  den.hosts.aarch64-linux.helianthus-oci-a1flex4-24-000 = {
    stateVersion = "25.05";
    swapSizeGB = 8;
    users.shamrock = { };
  };

  # KubeVirt VMs (./aspects/kubevirt-guest.nix): NixOS hosts that run as
  # VirtualMachines on a cluster, described by their `kubevirt` attr, which
  # the cluster's kubevirt-vms aspect turns into the VM. No swapSizeGB and no
  # hardware scan: the platform carries the disk layout.
  #
  # vm-canary: the first, and the standing check that the pattern works
  # (install, switch, live migration, Keycloak identity in the guest), and
  # that every optional part does: a data disk, a load-balancer Service
  # (ssh, at whatever address is free), and a network policy (internet,
  # the cluster's Nix cache by namespace, the telemetry ingest VMAuth, and
  # inbound ssh only).
  den.hosts.x86_64-linux.vm-canary = {
    stateVersion = "26.05";
    users.shamrock = { };
    kubevirt = {
      cluster = "hellebore";
      namespace = "vms";
      cores = 1;
      memory = "1Gi";
      disk = "10Gi";
      identity = true;
      dataDisks.scratch = {
        size = "1Gi";
        mountPoint = "/var/lib/scratch";
      };
      services.ssh.tcp = [ 22 ];
      network = {
        internet = true;
        nixCache = true;
        monitoring = true;
        ingress.tcp = [ 22 ];
      };
    };
  };

  # herdr: the persistent coding-agent VM (modules/hosts/herdr/), moved off
  # dandelion0's MicroVM (2026-12). No `users.shamrock`: den's user has a
  # nushell login shell, and herdr-core's ssh transport needs POSIX sh; the
  # guest (services/herdr/_guest.nix) defines the user itself.
  #
  # Its network policy is what the MicroVM's firewall on dandelion0 was: the
  # internet, the wg-herdr overlay to greennet (which carries all fleet
  # access: agent-ro, Tier 2, the NanoKVM proxy, the Kubernetes API
  # forward), and the LLM gateway; inbound ssh only. DNS is the cluster's.
  # Since 2026-12-06 also the cluster's Nix cache, to substitute from;
  # since INFRA-15 the telemetry ingest VMAuth, for host metrics only (its
  # journal is not shipped: agent sessions may log prompt text).
  den.hosts.x86_64-linux.herdr =
    let
      dandelion0 = ipam.staticByName ipam.networks.shamrock-internet "dandelion0";
    in
    {
      stateVersion = "26.05";
      kubevirt = {
        cluster = "hellebore";
        namespace = "agents";
        cores = 8;
        # 24Gi since 2026-12-09: at 16Gi without swap, concurrent agent
        # workloads and Nix evaluations (nix-eval-jobs OOM) drove the guest into
        # page-cache thrashing where sshd and qemu-guest-agent stopped
        # answering (see modules/aspects/services/herdr/_guest.nix).
        memory = "24Gi";
        # The root disk holds the Nix store and builds.
        disk = "200Gi";
        identity = true;
        dataDisks.home = {
          size = "100Gi";
          mountPoint = "/home/shamrock";
        };
        services.ssh = {
          tcp = [ 22 ];
          address = "herdr";
        };
        network = {
          internet = true;
          # Pull only: herdr never gets a push token (../aspects/kubevirt-guest.nix).
          nixCache = true;
          # Host metrics only: herdr's journal may contain prompt text.
          monitoring = true;
          egress = [
            {
              cidr = "${ipam.transit.greennet}/32";
              udp = [ ipam.agentOverlay.listenPort ];
            }
            {
              cidr = "${dandelion0.ipAddress}/32";
              tcp = [ 8080 ];
            }
            # GitHub tokens (modules/kubernetes/apps/openbao-github.nix):
            # Keycloak's token endpoint, in-cluster, and OpenBao, whose load
            # balancer address turns into a server pod's on 8200 before
            # policy.
            {
              namespace = "keycloak";
              tcp = [ 8080 ];
            }
            {
              namespace = "openbao";
              tcp = [ 8200 ];
            }
            # The grants service's agent API (modules/kubernetes/apps/grants.nix).
            {
              namespace = "grants";
              tcp = [ 8081 ];
            }
            # The projects control plane API, MCP, and runner stream (modules/kubernetes/apps/projects.nix).
            {
              namespace = "projects";
              tcp = [ 8081 ];
            }
            # The read-only metrics and logs VMAuth `query`, authenticated
            # with herdr's Keycloak workload token (modules/kubernetes/apps/
            # victoria-metrics.nix, INFRA-17). Its own port 9427, not 8427,
            # so this namespace-scoped rule cannot reach the write-only ingest
            # VMAuth or vmalert on 8427.
            {
              namespace = "monitoring";
              tcp = [ 9427 ];
            }
          ];
          ingress.tcp = [ 22 ];
        };
      };
    };

  # nixbot: the CI service (modules/hosts/nixbot/). Root disk for its Nix
  # store and Postgres (RBD, not CephFS: see its header). Published only
  # through the ingress Gateway (a ClusterIP Service; the HTTPRoute is
  # modules/kubernetes/apps/nixbot.nix). Egress: the internet (GitHub,
  # Keycloak's public name, cache.nixos.org, the cloud VMs it deploys), the
  # cluster's Nix cache, which it pushes to, the telemetry ingest VMAuth,
  # ssh to the nodes, its remote builders, and ssh to the VMs it deploys
  # (vm-canary in `vms`, herdr in `agents`).
  den.hosts.x86_64-linux.nixbot =
    let
      dandelion0 = ipam.staticByName ipam.networks.shamrock-internet "dandelion0";
    in
    {
      stateVersion = "26.05";
      users.shamrock = { };
      kubevirt = {
        cluster = "hellebore";
        namespace = "ci";
        cores = 8;
        # 24Gi since 2026-12-07: at 16Gi the guest ran out (no swap) and
        # thrashed for good, sshd included (see modules/hosts/nixbot/).
        memory = "24Gi";
        disk = "300Gi";
        # A rotating API token for ServiceAccount ci/nixbot, for the hellebore
        # deploys (cordon, migrate nixbot off, health); its RBAC is in
        # modules/kubernetes/apps/nixbot.nix.
        kubernetesApi = true;
        services.http = {
          tcp = [ 80 ];
          type = "ClusterIP";
        };
        network = {
          internet = true;
          nixCache = true;
          # Metrics and journal to the monitoring stack.
          monitoring = true;
          egress = [
            {
              nodes = true;
              tcp = [ 22 ];
            }
            # Deploys (modules/ci/effects.nix): ssh to the VMs CI deploys,
            # vm-canary in `vms` and herdr in `agents` (its own deploy,
            # nixbot's, is over its loopback).
            {
              namespace = "vms";
              tcp = [ 22 ];
            }
            {
              namespace = "agents";
              tcp = [ 22 ];
            }
            # The API server, for the hellebore deploys: its ClusterIP turns
            # into a node's address on 6443 (Cilium translates before policy).
            {
              nodes = true;
              tcp = [ 6443 ];
            }
            # ... and to dandelion0, on the service network.
            {
              cidr = "${dandelion0.ipAddress}/32";
              tcp = [ 22 ];
            }
            # CI's WireGuard overlay to greennet (wg-deploy), for greennet's
            # and the NUT Pis' deploys: handshakes to greennet's transit address.
            {
              cidr = "${ipam.transit.greennet}/32";
              udp = [ ipam.deployOverlay.listenPort ];
            }
            # OpenBao, for the deploys' SSH certificates
            # (modules/ci/deploy-ca.nix): its load balancer address turns
            # into a server pod's on 8200 before policy.
            {
              namespace = "openbao";
              tcp = [ 8200 ];
            }
            # Grants / approvals API (modules/kubernetes/apps/grants.nix).
            {
              namespace = "grants";
              tcp = [ 8081 ];
            }
          ];
          ingress.tcp = [ 80 ];
        };
      };
    };

  # NUT nodes: Pi Zero 2 Ws beside the UPSes (see ./aspects/nut-node.nix).
  # `ups` is freeform, like swapSizeGB: the name upsd serves it under, which
  # is also what Home Assistant shows. Each also needs a `members` or `peers`
  # entry in ipam.networks.shamrock-power, an SD image in ./aspects/nut-node.nix,
  # and a `pis` entry in the justfile.
  den.hosts.aarch64-linux.nut-office = {
    stateVersion = "26.05";
    users.shamrock = { };
    ups = {
      name = "office-shelf";
      description = "CyberPower SL750U, office network shelf";
    };
  };

  # The rack's two, cabled to the Arista on VLAN 62. `secondaries` adds the
  # NUT user that upsmon on the servers each UPS feeds logs in as.
  den.hosts.aarch64-linux.nut-rack-2200 = {
    stateVersion = "26.05";
    users.shamrock = { };
    ups = {
      name = "rack-2200";
      description = "Tripp Lite SMART2200RM2U, server rack";
      secondaries = true;
    };
  };
  den.hosts.aarch64-linux.nut-rack-1500 = {
    stateVersion = "26.05";
    users.shamrock = { };
    ups = {
      name = "rack-1500";
      description = "Tripp Lite SMART1500RM2U, server rack";
      secondaries = true;
    };
  };

  # Den creates den.aspects.<hostname> from each declaration above. A host's
  # own aspect -- its platform, role, services and hardware scan -- lives in
  # ./hosts/<hostname>/<hostname>.nix, beside its
  # _hardware-configuration.nix. The platform aspect is selected per host
  # rather than applied fleet-wide, so greennet never sees the cloud images'
  # GRUB/qemu-guest/swapfile settings.
  #
  # The NUT nodes have no hardware scan (nut-node.nix carries the Pi's), so
  # their whole aspect is the role, here.
  den.aspects.nut-office.includes = [ den.aspects.nut-node ];
  den.aspects.nut-rack-2200.includes = [ den.aspects.nut-node ];
  den.aspects.nut-rack-1500.includes = [ den.aspects.nut-node ];
}
