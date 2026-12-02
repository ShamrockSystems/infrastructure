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

# The coding agents' admin kubeconfig, into secrets/hosts/dandelion0.yaml for
# herdr. Deliver it with `just switch dandelion0`, which restarts herdr.
agent-kubeconfig cluster="hellebore":
    nix develop -c nix run .#k8s-pki -- agent-kubeconfig {{cluster}}
