# Kubernetes, operator side: `just k8s <recipe>`. A cluster's CAs live in
# secrets/clusters/<cluster>.yaml and every node issues its own certificates
# from them (./node/pki.nix). These recipes are the parts that need a CA key
# off the cluster, so they run on the workstation, with the operator age key.
# See ./_pki-tool.nix.

# Module recipes run from the module's own directory; flake refs need the root.
set working-directory := "../.."

# Create a cluster's CAs and service-account key, once, into sops. Refuses to
# replace existing ones.
pki-init cluster="hellebore":
    nix develop -c nix run .#k8s-pki -- init {{cluster}}

# An admin kubeconfig for a person, to ~/.kube/<cluster>-<name>.yaml.
kubeconfig name cluster="hellebore":
    nix develop -c nix run .#k8s-pki -- kubeconfig {{cluster}} {{name}}

# Deliver it with `just k8s vm-switch herdr`.
# The coding agents' standing (read-only) kubeconfig, into secrets/hosts/herdr.yaml.
agent-kubeconfig cluster="hellebore":
    nix develop -c nix run .#k8s-pki -- agent-kubeconfig {{cluster}}

# A client certificate in group shamrock:agents-admin, written to herdr's
# ~/.kube/<cluster>-admin.yaml. herdr's KUBECONFIG lists that file, so agents
# use it as `kubectl --context shamrock-agents-admin@<cluster>`; their
# default context stays read-only (./apps/rbac.nix). Like the Tier 2 SSH
# grants (`just agent-grant`).
# Cluster-admin for the coding agents in herdr for a while (default 30m, at most 12h).
agent-grant ttl="30m" cluster="hellebore":
    #!/usr/bin/env bash
    set -euo pipefail
    herdr="${HERDR_SSH:-herdr-lan}"
    nix develop -c nix run .#k8s-pki -- agent-grant {{cluster}} {{ttl}} \
      | ssh "$herdr" 'umask 077; mkdir -p ~/.kube && cat > ~/.kube/{{cluster}}-admin.yaml.new && mv ~/.kube/{{cluster}}-admin.yaml.new ~/.kube/{{cluster}}-admin.yaml'
    echo "==> on $herdr: kubectl --context shamrock-agents-admin@{{cluster}}"

# The certificate stays valid until its TTL: Kubernetes can't revoke one. To
# cut every grant off at once, delete the clusterrolebinding
# shamrock-agents-admin (the nodes' bootstrap unit puts it back at its next
# run: boot, or a change to the set).
# Remove the agents' admin kubeconfig from herdr early.
agent-revoke cluster="hellebore":
    ssh "${HERDR_SSH:-herdr-lan}" 'rm -f ~/.kube/{{cluster}}-admin.yaml'
    @echo "==> removed ~/.kube/{{cluster}}-admin.yaml on ${HERDR_SSH:-herdr-lan}"

# Push a cluster's rendered day-2 environment (HEAD) to its attic cache
# (./apps/nix-cache.nix), as `render` does before committing. For after the
# cache was down, or before a render once the cache first exists.
cache-push cluster="hellebore":
    #!/usr/bin/env bash
    set -euo pipefail
    rev="$(git rev-parse HEAD)"
    env="$(nix build --no-link --print-out-paths \
      "git+file://$PWD?rev=$rev#nixidyEnvs.x86_64-linux.{{cluster}}.environmentPackage")"
    nix run "git+file://$PWD?rev=$rev#nix-cache-push" -- {{cluster}} "$env"

# Render a cluster's day-2 (`k8s`) environment into the `manifests` branch,
# where Argo CD syncs it from: one directory per cluster, replaced whole, one
# commit per render naming the main commit it came from. Fast-forward only.
#
# CI does this on every push to main (k8s-render-<cluster>, ../ci/effects.nix),
# so by hand it is for when CI is down, or for --dry-run.
#
# Renders what is committed, not the working tree, so the branch always names
# a revision someone can check out; commit (and push) first. Pass --dry-run
# to build and show the diff without committing or pushing. Pass --no-push
# to skip the cache push, only when the cache itself is what the render
# fixes; then run `just k8s cache-push` once Argo has synced.
render cluster="hellebore" *flags:
    #!/usr/bin/env bash
    set -euo pipefail
    dry=0; push=1
    for flag in {{flags}}; do
      case "$flag" in
        --dry-run) dry=1 ;;
        --no-push) push=0 ;;
        *) echo "error: unknown flag $flag" >&2; exit 2 ;;
      esac
    done
    rev="$(git rev-parse HEAD)"
    if [ -n "$(git status --porcelain)" ]; then
      echo "warning: the working tree is dirty; rendering HEAD ($rev), not it" >&2
    fi
    env="$(nix build --no-link --print-out-paths \
      "git+file://$PWD?rev=$rev#nixidyEnvs.x86_64-linux.{{cluster}}.environmentPackage")"

    # Every store path the manifests name (day-2 Nix images) goes to the
    # cluster's cache before Argo can see them: a pod whose image is not
    # there sits in ImagePullBackOff. Needs kubectl access to the cluster.
    if [ "$dry" = 0 ] && [ "$push" = 1 ]; then
      nix run "git+file://$PWD?rev=$rev#nix-cache-push" -- {{cluster}} "$env"
    fi

    # The git half (./manifests-commit.nix) is shared with CI's render effect
    # (../ci/effects.nix), which runs the same thing on every push to main.
    dryflag=()
    if [ "$dry" = 1 ]; then dryflag=(--dry-run); fi
    nix run "git+file://$PWD?rev=$rev#k8s-manifests-commit" -- \
      "${dryflag[@]}" {{cluster}} "$env" "$rev"

# --- NixOS VMs on KubeVirt (../aspects/kubevirt-guest.nix) -------------------
# A VM is a host in hosts.nix with a `kubevirt` attr; its VirtualMachine comes
# from `render` (./apps/kubevirt-vms.nix). Each recipe finds the VM's
# namespace on the cluster and reaches the VM through the API server, so they
# work from anywhere kubectl does (hawthorn, herdr).

# First install: build the VM's own disk image and upload it into its root
# DataVolume, which waits for it (UploadReady). Refuses a DataVolume that
# already holds a disk; to reinstall, delete the VM's DataVolume first (the VM
# makes a new, empty one).
vm-install vm:
    #!/usr/bin/env bash
    set -euo pipefail
    ns="$(kubectl get vm -A --field-selector metadata.name={{vm}} -o jsonpath='{.items[0].metadata.namespace}')"
    [ -n "$ns" ] || { echo "no VirtualMachine {{vm}} (render first?)" >&2; exit 1; }
    phase="$(kubectl -n "$ns" get dv {{vm}}-root -o jsonpath='{.status.phase}')"
    [ "$phase" = UploadReady ] || { echo "{{vm}}-root is $phase, not UploadReady: not overwriting" >&2; exit 1; }
    img="$(nix build --no-link --print-out-paths .#nixosConfigurations.{{vm}}.config.system.build.image)"
    qcow="$(find "$img" -name '*.qcow2' | head -1)"
    virtctl="$(nix build --no-link --print-out-paths .#virtctl)/bin/virtctl"
    # CDI's upload proxy is not exposed; reach it through the API server. Its
    # certificate names the Service, not localhost, hence --insecure: the hop
    # that matters is the port-forward, which is the API server's TLS.
    kubectl -n cdi port-forward svc/cdi-uploadproxy 18443:443 >/dev/null &
    pf=$!
    trap 'kill $pf' EXIT
    sleep 3
    "$virtctl" image-upload dv {{vm}}-root -n "$ns" --no-create \
      --image-path="$qcow" --uploadproxy-url=https://127.0.0.1:18443 --insecure --wait-secs=300
    echo "uploaded; {{vm}} boots once the DataVolume succeeds. Then: just k8s vm-host-key {{vm}}"

# nixos-rebuild against a VM, built on the VM like every host's switch, over
# ssh through `virtctl port-forward`. Logs in as shamrock with whatever key or
# certificate ssh would use; from herdr, with a Tier 2 grant for the VM:
#   VM_SSH_OPTS="-o CertificateFile=$HOME/.ssh/certs/<vm>-cert.pub -i /run/secrets/ssh-agent-key"
vm-switch vm action="switch":
    #!/usr/bin/env bash
    set -euo pipefail
    ns="$(kubectl get vm -A --field-selector metadata.name={{vm}} -o jsonpath='{.items[0].metadata.namespace}')"
    virtctl="$(nix build --no-link --print-out-paths .#virtctl)/bin/virtctl"
    export NIX_SSHOPTS="-o ProxyCommand=\"$virtctl port-forward -n $ns --stdio=true vmi/{{vm}} 22\" -o HostKeyAlias={{vm}} -o StrictHostKeyChecking=accept-new ${VM_SSH_OPTS:-}"
    nixos-rebuild {{action}} --flake .#{{vm}} \
      --target-host shamrock@{{vm}} --build-host shamrock@{{vm}} --sudo --no-reexec

# A VM's sshd host key as an age recipient, for .sops.yaml (then
# `just secrets-rekey`). Read from the ssh handshake through the
# port-forward, so it needs no login: the attempt fails, having recorded the
# key in a throwaway known_hosts.
vm-host-key vm:
    #!/usr/bin/env bash
    set -euo pipefail
    ns="$(kubectl get vm -A --field-selector metadata.name={{vm}} -o jsonpath='{.items[0].metadata.namespace}')"
    virtctl="$(nix build --no-link --print-out-paths .#virtctl)/bin/virtctl"
    kh="$(mktemp)"
    trap 'rm -f "$kh"' EXIT
    ssh -o ProxyCommand="$virtctl port-forward -n $ns --stdio=true vmi/{{vm}} 22" \
      -o HostKeyAlias={{vm}} -o HostKeyAlgorithms=ssh-ed25519 -o HashKnownHosts=no \
      -o UserKnownHostsFile="$kh" -o StrictHostKeyChecking=accept-new \
      -o BatchMode=yes -o PreferredAuthentications=none nobody@{{vm}} true 2>/dev/null || true
    pub="$(cut -d' ' -f2- "$kh")"
    [ -n "$pub" ] || { echo "no host key from {{vm}}" >&2; exit 1; }
    printf '  - &%s %s\n' {{vm}} "$(printf '%s' "$pub" | nix develop -c ssh-to-age)"
