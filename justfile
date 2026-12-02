hosts := "helianthus-gcp-e2micro-000 helianthus-oci-e2-1micro-000 helianthus-oci-e2-1micro-001 helianthus-oci-a1flex4-24-000 greennet dandelion0 hellebore0 hellebore1 hellebore2"

# NUT nodes. Kept out of `hosts`: those build on themselves, and a 512 MB Pi
# cannot. These build on the fleet's aarch64 machine instead.
pis := "nut-office nut-rack-2200 nut-rack-1500"
aarch64-builder := "helianthus-oci-a1flex4-24-000"

default:
    @just --list

check:
    nix flake check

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

# --- Arista 7050TX -----------------------------------------------------------
# The generated config is the source of truth; these converge the switch to it.
# ZTP only ever runs once, so this is how day-2 changes land.

# Show what would change on the switch. Applies nothing.
arista-diff:
    nix run .#arista-deploy -- diff

# Apply with an auto-revert timer, verify, then confirm only if checks pass.
arista-apply:
    nix run .#arista-deploy -- apply

# Confirm a pending timed commit by hand (apply does this automatically).
arista-confirm:
    nix run .#arista-deploy -- confirm

# Discard a pending session / revert a timed commit immediately.
arista-abort:
    nix run .#arista-deploy -- abort

# --- TL-SG1024DE (rack edge switch) -------------------------------------------
# VLANs and PVIDs generated from IPAM, converged over an ssh forward through
# greennet -- the only thing that can reach the switch's management. Prefix
# with EASYSMART_HOST=<ip> to reach it somewhere other than its IPAM address.

# Show what would change on the switch. Applies nothing.
easysmart-diff:
    nix run .#easysmart-deploy -- diff

# Converge, then re-read and fail on anything that did not take.
# Pass --cut-uplink for the step that moves the uplink's native VLAN.
easysmart-apply *args:
    nix run .#easysmart-deploy -- apply {{args}}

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

# --- Kubernetes ----------------------------------------------------------------
# A cluster's CAs live in secrets/clusters/<cluster>.yaml and every node issues
# its own certificates from them (modules/aspects/kubernetes/pki.nix). These
# recipes are the parts that need a CA key off the cluster, so they run here,
# with the operator age key. See kubernetes/pki-tool.nix.

# Create a cluster's CAs and service-account key, once, into sops. Refuses to
# replace existing ones.
k8s-pki-init cluster="hellebore":
    nix develop -c nix run .#k8s-pki -- init {{cluster}}

# An admin kubeconfig for a person, to ~/.kube/<cluster>-<name>.yaml.
k8s-kubeconfig name cluster="hellebore":
    nix develop -c nix run .#k8s-pki -- kubeconfig {{cluster}} {{name}}

# The coding agents' admin kubeconfig, into secrets/hosts/dandelion0.yaml for
# herdr. Deliver it with `just switch dandelion0`, which restarts herdr.
k8s-agent-kubeconfig cluster="hellebore":
    nix develop -c nix run .#k8s-pki -- agent-kubeconfig {{cluster}}

# --- Cloudflare / OpenTofu ---------------------------------------------------
# DNS as Nix, under tf/cloudflare. The token comes out of sops at run
# time and never reaches the store; state is local and gitignored.
#
# No destroy recipe on purpose -- it would delete every record in the account.
# If you genuinely mean it: nix run .#cloudflare.destroy

# What would change at Cloudflare. Applies nothing.
cf-plan:
    nix run .#cloudflare.plan

cf-apply:
    nix run .#cloudflare.apply

# --- Client certificates (mTLS) ----------------------------------------------
# Issuing a certificate for a device is three steps, because only the middle
# one belongs to Cloudflare:
#
#   just mtls-key pixel-10 greencappuccino.net     key + CSR, on this machine
#   git add mtls/csr/greencappuccino.net/pixel-10.csr && just cf-apply
#   just mtls-p12 pixel-10                         bundle for the device
#
# The zone is the one whose hostnames the certificate is for; Cloudflare's
# managed CA is per zone. An optional third argument sets the Common Name the
# dashboard and the device show:  just mtls-key pixel-10 kerria.dev "Pixel 10"
#
# The private key never leaves this workstation and is never committed; it
# lives under ~/.shamrock/mtls (override with MTLS_DIR).

# Generate a private key and CSR for a device, on a zone.
mtls-key device zone cn="":
    nix run .#mtls-client-cert -- key {{device}} {{zone}} {{quote(cn)}}

# Bundle the issued certificate with its key into a .p12 for import.
# Set MTLS_LEGACY=1 if an older device refuses the file.
mtls-p12 device:
    nix run .#mtls-client-cert -- p12 {{device}}

# What exists, and how far along each device is.
mtls-list:
    nix run .#mtls-client-cert -- list

# --- Coding-agent Tier 2 SSH grants ------------------------------------------
# Mints a short-lived, single-host SSH certificate for `keys.herdrAgent` using
# the operator CA key kept on this workstation (~/.shamrock/ssh-ca/agent-ca)
# and pushes it to `herdr` at ~/.ssh/certs/<host>-cert.pub. Target hosts only
# accept principal `agent-ops-<host>` under `Match User shamrock`, so a grant
# cannot cross hosts or authenticate as root / agent-ro / agent-jump.
#
# Override HERDR_SSH=herdr.shamrock.systems when granting away from home.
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
