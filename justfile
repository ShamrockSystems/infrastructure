hosts := "helianthus-gcp-e2micro-000 helianthus-oci-e2-1micro-000 helianthus-oci-e2-1micro-001 helianthus-oci-a1flex4-24-000 greennet"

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
