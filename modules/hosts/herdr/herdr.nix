# herdr: the persistent coding-agent VM (herdr-core, claude, agy, pi,
# opencode), as a KubeVirt VM on the hellebore cluster. Its `kubevirt` attr
# (resources, the home data disk, the ssh load balancer, the network policy)
# is in ../../hosts.nix; what herdr *is* is ../../aspects/services/herdr/_guest.nix.
# It replaced a MicroVM on dandelion0 (cut over and retired 2026-12; the
# runbook is in PR #6).
#
# This file is the KubeVirt platform's side of the guest's contract:
#
#   - Secrets: sops-nix from secrets/hosts/herdr.yaml, whose keys are named
#     as the guest expects them in /run/secrets (llm-api-key, ssh-agent-key,
#     wg-herdr-{private,preshared}-key, kubeconfig-<cluster>). GitHub tokens
#     come from OpenBao instead (the app key left herdr.yaml on 2026-12-15).
#     Declared only once the file exists, so the host builds before the
#     operator has made it.
#   - Home: the `home` data disk at /home/shamrock, so the root disk can be
#     re-imaged (vm-install) without losing agent state or checkouts.
#   - Network: the pod network behind the CiliumNetworkPolicy from hosts.nix.
#     DNS is the cluster's; NTP is the public pool. Nix substitutes from the
#     cluster's attic cache (pull only).
#
# Its sshd host key is the MicroVM's, copied in at cutover: clients'
# known_hosts, keys.hostKeys and the .sops.yaml recipient stayed valid. A
# reinstall (vm-install) makes a new key, so copy /etc/ssh's ed25519 key
# back from a backup or re-key herdr.yaml for the new one.
#
# Reached as herdr.lan.shamrock.systems (ipam ... loadBalancers.addresses.herdr),
# from home and over WARP. Deployed by CI on every push to main that changes
# it (deploy-herdr, ../../ci/effects.nix, since 2026-12-15), with the safe
# switch: `try`, the health checks below twice in a row, `confirm`, or a
# rollback (by CI, or the host's 10-minute timer). No restart either way:
# the agents' herdr-core and terminals live under user@1000.service, which
# a switch never restarts. CI comes in as `deploy` over the ssh Service
# from nixbot's pod. `just k8s vm-switch herdr` still works by hand.
#
# The health checks are what a bad switch here would break: sshd and the
# network (what the operator and herdr-core come in on), wg-herdr (all
# fleet access), the cluster's DNS, the Nix cache. Not the LLM gateway or
# GitHub: their outages say nothing about this system.
{
  den,
  inputs,
  ipam,
  keys,
  secrets,
  config,
  lib,
  ...
}:
let
  cluster = ipam.kubernetes.clusters.hellebore;
  address = cluster.loadBalancers.addresses.herdr;
  dandelion0 = ipam.staticByName ipam.networks.shamrock-internet "dandelion0";
  wg = ipam.agentOverlay;
  herdrSecrets = secrets + "/hosts/herdr.yaml";
  workloadIdentity = import ../../kubernetes/apps/_workload-identity.nix;
  nixCache = import ../../kubernetes/apps/_nix-cache-client.nix { inherit keys; };
  k8sClusters = builtins.attrValues ipam.kubernetes.clusters;
  guest = import ../../aspects/services/herdr/_guest.nix {
    inherit inputs ipam keys;
    kubevirtHosts = builtins.attrNames (
      lib.filterAttrs (n: h: h ? kubevirt && keys.hostKeys ? ${n}) config.den.hosts.x86_64-linux
    );
  };
in
{
  den.aspects.herdr = {
    includes = [
      den.aspects.kubevirt-guest
      den.aspects.agent-ro
      den.aspects.deploy-target
      # Host metrics only: the journal may contain prompt text (INFRA-15).
      den.aspects.monitoring-agent
    ];
    nixos =
      {
        config,
        lib,
        pkgs,
        ...
      }:
      {
        imports = [ guest ];

        # Metrics only: agent sessions may log prompt text (INFRA-15).
        shamrock.monitoring.agent.journal = false;

        # CI's safe switch (see the header). Each check prints ok or FAIL
        # with why; any FAIL fails the lot.
        shamrock.deployTarget = {
          healthInputs = with pkgs; [
            curl
            gawk
            getent
            systemd
            wireguard-tools
          ];
          healthCheck = ''
            failed=0
            check() {
              local name="$1" out
              shift
              if out="$("$@" 2>&1)"; then
                echo "ok    $name"
              else
                echo "FAIL  $name: $(head -c 300 <<<"$out" | tr '\n' ' ')"
                failed=1
              fi
            }
            # Newest handshake under 5 minutes old (keepalive is 25 s).
            handshake() {
              local newest
              newest="$(wg show "$1" latest-handshakes | awk '{ print $2 }' | sort -n | tail -1)"
              [ -n "$newest" ] && [ $(($(date +%s) - newest)) -lt 300 ]
            }

            check "units active" systemctl is-active sshd systemd-networkd nix-daemon user@1000.service
            check "${wg.interface} handshake" handshake ${wg.interface}
            check "cluster DNS" getent hosts kubernetes.default.svc.${cluster.domain}
            check "Nix cache" curl -fsS --max-time 10 -o /dev/null ${nixCache.substituter cluster}/nix-cache-info
            exit "$failed"
          '';
        };

        # GitHub tokens from OpenBao (modules/kubernetes/apps/openbao-github.nix),
        # logging in with this VM's Keycloak workload identity: the token
        # virtiofs shares in (kubevirt-guest), readable by its group, which
        # the agent user joins.
        shamrock.herdr.githubTokens = {
          openbaoUrl = "https://${cluster.loadBalancers.addresses.openbao.name}";
          keycloakTokenUrl = workloadIdentity.tokenUrl;
          keycloakTokenPath = config.shamrock.kubevirt.keycloakTokenPath;
        };
        users.users.shamrock.extraGroups = [ "keycloak-token" ];
        # Grants the operator approves (modules/kubernetes/apps/grants.nix):
        # its agent API, in-cluster only.
        shamrock.herdr.grantsUrl = "http://grants.grants.svc.cluster.local:8081";
        # Projects control plane (modules/kubernetes/apps/projects.nix):
        # in-cluster API, MCP, STS assume-role, and herdr-runner queue.
        shamrock.herdr.projectsUrl = "http://projects.projects.svc.cluster.local:8081";
        # Read-only metrics and logs VMAuth for the agents, Keycloak JWT
        # (modules/kubernetes/apps/victoria-metrics.nix, INFRA-17).
        shamrock.herdr.monitoringQueryUrl = "http://vmauth-query.monitoring.svc.cluster.local:9427";

        shamrock.herdr = {
          llmBaseUrl = "http://${dandelion0.ipAddress}:8080/v1";
          whereAmI = "the `herdr` persistent coding-agent VM, a KubeVirt VM on the `hellebore` cluster (namespace `agents`; `${address.name}`, `${wg.peers.herdr.ipAddress}` on `${wg.interface}`)";
          isolation = "Direct traffic to private networks (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, ULA) from `herdr` is dropped by its CiliumNetworkPolicy (only the cluster's DNS and Nix cache (`http://${cluster.loadBalancers.addresses.cache.ipv4}/${cluster.name}`, pull only), greennet's WireGuard port and dandelion0's LiteLLM are allowed), and `greennet` drops all L3 forwarding off `${wg.interface}`.";
        };

        sops.secrets = lib.mkIf (builtins.pathExists herdrSecrets) (
          let
            s = attrs: { sopsFile = herdrSecrets; } // attrs;
            shamrock = s {
              owner = "shamrock";
              mode = "0400";
            };
            network = s {
              owner = "systemd-network";
              mode = "0400";
              restartUnits = [ "systemd-networkd.service" ];
            };
          in
          {
            llm-api-key = s {
              group = "users";
              mode = "0440";
            };
            ssh-agent-key = shamrock;
            wg-herdr-private-key = network;
            wg-herdr-preshared-key = network;
          }
          // lib.listToAttrs (map (c: lib.nameValuePair "kubeconfig-${c.name}" shamrock) k8sClusters)
        );
      };
  };

  # Its name, served by greennet (included there).
  den.aspects.herdr-dns.dns.records.${address.name} = {
    a = [ address.ipv4 ];
    aaaa = [ address.ipv6 ];
  };
}
