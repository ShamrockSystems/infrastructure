hosts := "helianthus-gcp-e2micro-000 helianthus-oci-e2-1micro-000 helianthus-oci-e2-1micro-001 helianthus-oci-a1flex4-24-000 greennet dandelion0 hellebore0 hellebore1 hellebore2"

# NUT nodes. Kept out of `hosts`: those build on themselves, and a 512 MB Pi
# cannot. These build on the fleet's aarch64 machine instead.
pis := "nut-office nut-rack-2200 nut-rack-1500"
aarch64-builder := "helianthus-oci-a1flex4-24-000"

# Areas with their own recipes, each kept beside the code it drives:
#   just arista <diff|apply|confirm|abort>      the Arista 7050TX
#   just easysmart <diff|apply>                 the TL-SG1024DE
#   just k8s <pki-init|kubeconfig|...>          Kubernetes PKI and kubeconfigs
#   just tofu <plan|apply|show> <stack>         OpenTofu stacks (cloudflare)
#   just mtls <key|p12|list>                    Home Assistant client certs
#   just bao <init|rekey|unseal|root|bootstrap> OpenBao's unseal shares and login
#   just projects <test|web-check>             Shamrock Projects (Go, web UI)
# `just --list <module>` lists one; `just --list --list-submodules` all.
mod arista "modules/network/arista/arista.just"
mod easysmart "modules/network/easysmart/easysmart.just"
mod k8s "modules/kubernetes/k8s.just"
mod tofu "modules/tofu/tofu.just"
mod mtls "modules/tofu/cloudflare/mtls/mtls.just"
mod bao "modules/kubernetes/apps/openbao.just"
mod projects "modules/kubernetes/apps/_projects/projects.just"

default:
    @just --list --list-submodules

check:
    nix flake check

# `check` where there is no aarch64 builder (herdr): evaluate everything,
# then build every x86_64 check except the deploy effects of aarch64 hosts,
# whose closures hold aarch64 builds; nixbot builds those. Name checks to
# build only them: `just check-agent nixfmt host-greennet`.
check-agent *checks:
    #!/usr/bin/env bash
    set -euo pipefail
    nix flake check --no-build
    if [ -z "{{checks}}" ]; then
      mapfile -t names < <(nix eval --impure --raw --expr '
        let
          f = builtins.getFlake "git+file://'"$PWD"'";
          lib = f.inputs.nixpkgs.lib;
          arm = lib.filterAttrs (_: c: c.pkgs.stdenv.hostPlatform.isAarch64) f.nixosConfigurations;
          skip = map (h: "effect-deploy-${h}") (lib.attrNames arm);
        in
        lib.concatStringsSep "\n" (lib.subtractLists skip (lib.attrNames f.checks.x86_64-linux))')
    else
      names=({{checks}})
    fi
    nix build --no-link --keep-going "${names[@]/#/.#checks.x86_64-linux.}"

# Build on the target without activating anything.
build host:
    nixos-rebuild build \
      --flake .#{{host}} \
      --build-host {{host}} \
      --no-reexec

# Activate without touching the bootloader -- a reboot reverts.
test host:
    nixos-rebuild test \
      --flake .#{{host}} \
      --target-host {{host}} \
      --build-host {{host}} \
      --sudo \
      --no-reexec

switch host:
    nixos-rebuild switch \
      --flake .#{{host}} \
      --target-host {{host}} \
      --build-host {{host}} \
      --sudo \
      --no-reexec

switch-all:
    for h in {{hosts}}; do just switch "$h"; done

# --- Home Assistant ----------------------------------------------------------
# The VM lives on greennet's incus. Its shape is declarative (the
# `home-assistant` incus profile, in modules/aspects/incus.nix); creating an
# instance from that profile is not, so it happens here.

# One-time: import the official HAOS image and create the VM. Idempotent, but
# not an upgrade path -- HAOS updates itself over the air once it is running.
#
# Built on greennet rather than copied to it, for the same reason nixos-rebuild
# uses --build-host: a non-root user cannot push unsigned build outputs into
# another machine's store, but it can push a derivation and ask for it to be
# realised there.
ha-provision:
    #!/usr/bin/env bash
    set -euo pipefail
    drv="$(nix eval --raw .#packages.x86_64-linux.home-assistant-vm.drvPath)"
    nix copy --derivation --to ssh://greennet "$drv"
    out="$(ssh greennet "nix-store --realise $drv" | tail -n 1)"
    ssh greennet sudo "$out/bin/home-assistant-vm"

# The HAOS command line (`ha` CLI, `login` for a root shell). HAOS ships the
# incus agent, so this works without going through the serial console.
ha-shell:
    ssh -t greennet sudo incus exec home-assistant -- /bin/bash

# The serial console, for when the agent or the network is the thing that is
# broken. Detach with ctrl-a q.
ha-console:
    ssh -t greennet sudo incus console home-assistant

ha-status:
    ssh greennet sudo incus list home-assistant

# --- Offline deploys ---------------------------------------------------------
# Built here, pushed unsigned, activated there -- for a host that cannot build
# on itself because it has no internet: dandelion0 while it was on
# shamrock-mgmt, or any host whose own egress is the thing that is broken.
# The target must trust @wheel to import the closure.

# Activate without touching the bootloader -- a reboot reverts.
offline-test host:
    nixos-rebuild test \
      --flake .#{{host}} \
      --target-host {{host}} \
      --sudo \
      --no-reexec

offline-switch host:
    nixos-rebuild switch \
      --flake .#{{host}} \
      --target-host {{host}} \
      --sudo \
      --no-reexec

# --- NUT nodes (Pi Zero 2 W) -------------------------------------------------
# Built on the aarch64 machine, never on the Pi. See modules/aspects/nut-node.nix.

# Build a node's first-flash SD image and fetch it to ./<host>.img.zst.
# Same derivation-copy dance as ha-provision, then plain scp for the image
# itself: it is a file to flash, not something this store needs to hold.
#
# The file name comes from the config rather than from listing the output on
# the builder: the remote login shell is nushell, whose `ls` prints a table,
# not a path. Keep remote commands to things that print one plain line.
pi-image host:
    #!/usr/bin/env bash
    set -euo pipefail
    drv="$(nix eval --raw .#packages.aarch64-linux.{{host}}-sd-image.drvPath)"
    name="$(nix eval --raw .#nixosConfigurations.{{host}}.config.image.fileName)"
    nix copy --derivation --to ssh://{{aarch64-builder}} "$drv"
    out="$(ssh {{aarch64-builder}} "nix-store --realise $drv" | tail -n 1)"
    scp "{{aarch64-builder}}:$out/sd-image/$name" "./{{host}}.img.zst"
    echo "flash with: zstdcat {{host}}.img.zst | dd of=/dev/sdX bs=4M conv=fsync status=progress"

# Build on the aarch64 machine, activate on the node. Reached by name through
# the home domain-search, over the tunnel once it is up.
pi-switch host:
    nixos-rebuild switch \
      --flake .#{{host}} \
      --build-host {{aarch64-builder}} \
      --target-host {{host}} \
      --sudo \
      --no-reexec

# --- Secrets -----------------------------------------------------------------
# Encrypted at rest in ./secrets and committed; decrypted on the host at
# activation with an age identity derived from its sshd host key. Editing needs
# the operator age key in ~/.config/sops/age/keys.txt. Who can read what is
# decided in .sops.yaml; how it reaches a host is in modules/aspects/sops.nix.

# Edit, or create, an encrypted file. .sops.yaml decides the recipients from the
# path, so `just secrets-edit hosts/greennet.yaml` scopes to that host alone.
secrets-edit file:
    nix develop -c sops secrets/{{file}}

# What a host will actually receive. Prints plaintext -- mind the scrollback.
secrets-show file:
    nix develop -c sops decrypt secrets/{{file}}

# The .sops.yaml `keys:` block, read off the live machines. Run this after
# adding a host, or after reinstalling one: a rebuilt host has a new sshd key
# and cannot decrypt anything until this and secrets-rekey have been run.
secrets-host-keys:
    #!/usr/bin/env bash
    set -euo pipefail
    nix develop -c bash -c '
      for h in {{hosts}} {{pis}}; do
        pub="$(ssh -o BatchMode=yes -o ConnectTimeout=15 "$h" \
               cat /etc/ssh/ssh_host_ed25519_key.pub)" || {
          printf "  # %s UNREACHABLE\n" "$h" >&2; continue; }
        printf "  - &%s %s\n" "$h" "$(printf "%s" "$pub" | ssh-to-age)"
      done'

# Re-encrypt every secret to the recipients currently in .sops.yaml. Required
# after adding or removing a host, or rotating the operator key.
secrets-rekey:
    #!/usr/bin/env bash
    set -euo pipefail
    nix develop -c bash -c '
      shopt -s nullglob
      for f in secrets/*.yaml secrets/hosts/*.yaml secrets/clusters/*.yaml; do
        echo "rekey $f"
        sops updatekeys --yes "$f"
      done'

# --- Coding-agent Tier 2 SSH grants ------------------------------------------
# Mints a short-lived, single-host SSH certificate for `keys.herdrAgent` using
# the operator CA key kept on this workstation (~/.shamrock/ssh-ca/agent-ca)
# and pushes it to `herdr` at ~/.ssh/certs/<host>-cert.pub. Target hosts only
# accept principal `agent-ops-<host>` under `Match User shamrock`, so a grant
# cannot cross hosts or authenticate as root / agent-ro / agent-jump.
#
# `herdr-lan` is the operator's ssh alias for herdr.lan.shamrock.systems, which
# works away from home over WARP (the cluster's load balancers are a WARP target).
agent-grant host ttl="30m":
    #!/usr/bin/env bash
    set -euo pipefail
    ca_key="${AGENT_CA_KEY:-$HOME/.shamrock/ssh-ca/agent-ca}"
    herdr="${HERDR_SSH:-herdr-lan}"
    host="{{host}}"
    ttl="{{ttl}}"

    if [ ! -f "$ca_key" ]; then
      echo "error: CA private key not found at $ca_key (override with AGENT_CA_KEY)" >&2
      exit 1
    fi

    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' EXIT

    nix eval --raw --file keys/default.nix herdrAgent > "$tmp/herdr.pub"
    printf '\n' >> "$tmp/herdr.pub"

    ssh-keygen -q -s "$ca_key" \
      -I "agent-grant:${host}:$(date -u +%Y%m%dT%H%M%SZ)" \
      -n "agent-ops-${host}" \
      -V "+${ttl}" \
      "$tmp/herdr.pub"

    ssh "$herdr" "mkdir -p ~/.ssh/certs && chmod 700 ~/.ssh/certs && cat > ~/.ssh/certs/${host}-cert.pub && chmod 644 ~/.ssh/certs/${host}-cert.pub" \
      < "$tmp/herdr-cert.pub"

    echo "==> Granted Tier 2 SSH cert for '${host}-ops' on ${herdr} (TTL ${ttl}):"
    ssh-keygen -L -f "$tmp/herdr-cert.pub" | grep -E 'Key ID:|Valid:|agent-ops-'

# Remove a pushed Tier 2 cert from `herdr` early (cryptographic expiry is still the TTL).
agent-revoke host:
    #!/usr/bin/env bash
    set -euo pipefail
    herdr="${HERDR_SSH:-herdr-lan}"
    ssh "$herdr" "rm -f ~/.ssh/certs/{{host}}-cert.pub"
    echo "==> Removed ~/.ssh/certs/{{host}}-cert.pub on ${herdr}"
