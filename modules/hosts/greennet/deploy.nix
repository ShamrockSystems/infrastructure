# greennet as a CI deploy target (../../aspects/deploy-target.nix), P5/P6 of
# the plan. Deployed on merge (and by "Run now") only once the operator
# approves it in grants (deploy-greennet in ../../ci/effects.nix,
# 2026-12-16; until then "Run now" alone): the deploy user accepts only the
# principal `greennet-approved`, which only the token an approval mints may
# get signed, not deploy-greennet's own effect names, which the jwt `deploy`
# role signs for any run of it. Then the safe switch:
#   `try` (profile and bootloader untouched, dead-man timer: rollback in
#   10 minutes unless confirmed), then `health` below twice in a row over
#   fresh ssh connections, which is itself the test that the path CI
#   arrives on (WAN, transit, wg-deploy, sshd) still works, then `confirm`.
#   Unhealthy: `rollback` at once. Unreachable: the timer rolls back.
#
# The deploy key is accepted only from nixbot's wg-deploy address
# (ipam.deployOverlay, ../../aspects/services/wg-deploy.nix). The Arista's
# deploy (deploy-arista) runs `health` here to see BGP from
# greennet's side: its deploy CA certificate may do that and nothing else
# (healthPrincipals), under both of the effect's names: `deploy-arista`
# from "Run now", `default.deploy-arista` from a push to main. Only the
# first was listed while the effect was manual-only, so the first push run
# (2026-12-16) was refused here and its commit reverted on its timer.
{ den, ipam, ... }:
let
  t = ipam.transit;
  ca = import ../../ci/_deploy-ca.nix;
in
{
  den.aspects.greennet-deploy = {
    includes = [ den.aspects.deploy-target ];
    nixos =
      { lib, pkgs, ... }:
      {
        shamrock.deployTarget = {
          from = [ ipam.deployOverlay.peers.nixbot.ipAddress ];
          principals = [ (ca.approvedPrincipal "greennet") ];
          healthPrincipals = ca.hostPrincipals "arista";

          healthInputs = with pkgs; [
            dnsutils
            frr
            gawk
            gnugrep
            iproute2
            iputils
            jq
            nftables
            systemd
            wireguard-tools
          ];
          # Each check prints ok or FAIL with why; any FAIL fails the lot.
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
            nonEmpty() { [ -n "$("$@")" ]; }
            # A WireGuard link's newest handshake is under 5 minutes old (a
            # live peer re-handshakes every 2, keepalives or not).
            handshake() {
              local newest
              newest="$(wg show "$1" latest-handshakes | awk '{ print $2 }' | sort -n | tail -1)"
              [ -n "$newest" ] && [ $(($(date +%s) - newest)) -lt 300 ]
            }
            # Every network the Arista routes is in greennet's BGP routes:
            # sessions up is not the same as routes received (what
            # `just arista apply` checks by hand, and CI's deploy-arista through
            # this).
            prefixes() {
              vtysh -c 'show ip route bgp json' | jq -e \
                '${lib.concatMapStringsSep " and " (n: "has(\"${n.ipv4}\")") ipam.routedNetworks}' >/dev/null
            }
            bgp() {
              vtysh -c 'show bgp neighbors json' | jq -e \
                '.["${t.arista}"].bgpState == "Established"
                 and .["${t.ulaArista}"].bgpState == "Established"' >/dev/null
            }

            check "units active" systemctl is-active greennet-firewall systemd-networkd \
              wan-backup-qos wan-failover sshd bind kea-dhcp4-server frr chronyd cloudflared-greennet
            check "nft ruleset" nft list table inet filter
            check "WAN default route" nonEmpty ip -4 route show default
            check "internet (1.1.1.1)" ping -c 1 -W 3 1.1.1.1
            check "DNS, own zone" nonEmpty dig +short +time=3 +tries=1 @127.0.0.1 greennet.lan.shamrock.systems A
            check "DNS, recursion" nonEmpty dig +short +time=3 +tries=1 @127.0.0.1 one.one.one.one A
            check "BGP v4 + v6 with the Arista" bgp
            check "shamrock prefixes learned from the Arista" prefixes
            check "wg-herdr handshake" handshake wg-herdr
            check "wg-deploy handshake" handshake wg-deploy
            exit "$failed"
          '';
        };
      };
  };
}
