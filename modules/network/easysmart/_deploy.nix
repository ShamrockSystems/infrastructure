# Declarative VLAN config for the rack's TL-SG1024DE.
#
# Same contract as ../arista/_deploy.nix: the state generated from IPAM
# (./_config.nix) IS the config, and the switch is converged to it -- here the
# 802.1Q table and PVIDs, which is everything that decides what talks to what.
# The engine is ./easysmart.mjs; this wraps it with the two things it must not
# do for itself:
#
#   The path. The switch's management is reachable from greennet and nothing
#   else (shamrock-swmgmt, ipam/default.nix), so the deploy rides an ssh local
#   forward through greennet. The switch sees greennet as its only client.
#
#   The password. Decrypted from secrets/easysmart.yaml on this workstation
#   just before the run, operator key only, never into the store.
#
# EASYSMART_HOST overrides the switch address -- the bootstrap runs against
# its old mgmt lease, before it has moved to shamrock-swmgmt.
#
# CI does the same through its own path and password (deploy-easysmart in
# ../../ci/effects.nix: deploy-jump, and the password from OpenBao once the
# operator approves), running the engine as easysmart-engine (./easysmart.nix).
{
  pkgs,
  ipam,
  expected,
}:

let
  sw = ipam.switches.easysmart;
in
pkgs.writeShellApplication {
  name = "easysmart-deploy";
  runtimeInputs = with pkgs; [
    openssh
    nodejs
    sops
    git
    coreutils
  ];
  text = ''
    HOST="''${EASYSMART_HOST:-${sw.mgmtIpv4}}"
    JUMP="''${EASYSMART_JUMP:-greennet}"

    # Anchor to the repo, not $PWD: this runs from `nix run`/`just`.
    repo="$(git rev-parse --show-toplevel)"
    EASYSMART_PASSWORD="$(sops decrypt --extract '["easysmart"]["admin-password"]' "$repo/secrets/easysmart.yaml")"
    export EASYSMART_PASSWORD

    # A control socket so the forward can be torn down exactly, whatever the
    # engine does. The port is picked at random; ExitOnForwardFailure turns a
    # clash into an error rather than a silent forward to nothing.
    sock="$(mktemp -u -t easysmart-ssh.XXXXXX)"
    port="$(shuf -i 20000-60000 -n 1)"
    ssh -f -N -M -S "$sock" \
        -o BatchMode=yes -o ConnectTimeout=15 -o ExitOnForwardFailure=yes \
        -L "127.0.0.1:$port:$HOST:80" "$JUMP"
    trap 'ssh -S "$sock" -O exit "$JUMP" 2>/dev/null || true' EXIT

    echo "==> ${sw.hostname} at $HOST, via $JUMP"
    EASYSMART_URL="http://127.0.0.1:$port" \
    EASYSMART_EXPECTED="${expected}" \
      node ${./easysmart.mjs} "$@"
  '';
}
