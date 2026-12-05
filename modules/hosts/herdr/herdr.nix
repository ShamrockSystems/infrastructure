# herdr: the persistent coding-agent VM (herdr-core, claude, agy, pi,
# opencode), as a KubeVirt VM on the hellebore cluster. Its `kubevirt` attr
# (resources, the home data disk, the ssh load balancer, the network policy)
# is in ../../hosts.nix; what herdr *is* is ../../aspects/services/herdr/_guest.nix,
# shared with the MicroVM on dandelion0 that it replaces
# (../../aspects/services/herdr/herdr-vm.nix, retired once this is validated).
#
# This file is the KubeVirt platform's side of the guest's contract:
#
#   - Secrets: sops-nix from secrets/hosts/herdr.yaml, whose keys are named
#     as the guest expects them in /run/secrets (llm-api-key, ssh-agent-key,
#     github-app-key, wg-herdr-{private,preshared}-key, kubeconfig-<cluster>).
#     Declared only once the file exists, so the host builds before the
#     operator has made it.
#   - Home: the `home` data disk at /home/shamrock, so the root disk can be
#     re-imaged (vm-install) without losing agent state or checkouts.
#   - Network: the pod network behind the CiliumNetworkPolicy from hosts.nix.
#     DNS is the cluster's; NTP is the public pool.
#
# Its sshd host key is the MicroVM's, copied in at cutover (the runbook is in
# the PR that added this file, #6): clients' known_hosts, keys.hostKeys and
# the .sops.yaml recipient all stay valid, and because the VM's first boot
# makes a key of its own, nothing decrypts (and the WireGuard key is never
# live twice) until the MicroVM is stopped and the key is moved.
#
# Reached as herdr.lan.shamrock.systems (ipam ... loadBalancers.addresses.herdr),
# from home and over WARP; changed with `just k8s vm-switch herdr`, which
# doesn't restart it (a dandelion0 switch no longer touches herdr).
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
    ];
    nixos =
      { lib, ... }:
      {
        imports = [ guest ];

        shamrock.herdr = {
          llmBaseUrl = "http://${dandelion0.ipAddress}:8080/v1";
          whereAmI = "the `herdr` persistent coding-agent VM, a KubeVirt VM on the `hellebore` cluster (namespace `agents`; `${address.name}`, `${wg.peers.herdr.ipAddress}` on `${wg.interface}`)";
          isolation = "Direct traffic to private networks (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, ULA) from `herdr` is dropped by its CiliumNetworkPolicy (only the cluster's DNS, greennet's WireGuard port and dandelion0's LiteLLM are allowed), and `greennet` drops all L3 forwarding off `${wg.interface}`.";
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
            github-app-key = shamrock;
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
