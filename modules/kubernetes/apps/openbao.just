# OpenBao, operator side: `just bao <recipe>` (./openbao.nix). Run these on
# the workstation, never in herdr: they handle unseal shares and the root
# token, in memory only. They need the operator's kubeconfig, ssh with sudo
# to the cluster's nodes (OPENBAO_SSH_SUFFIX if your aliases differ), and for
# share 5 the YubiKey with age-plugin-yubikey.

# Module recipes run from the module's own directory; flake refs need the root.
set working-directory := "../../.."

# Initialise a new, empty OpenBao: 5 shares, threshold 2. Shares 1-3 are
# sealed to the nodes' TPMs, share 4 is shown once for the password vault,
# share 5 is encrypted to keys.openbaoShareRecipients and checked with the
# YubiKey. Then the nodes unseal it, the root token sets up the admin policy
# and your Keycloak login, and is revoked.
init cluster="hellebore":
    nix run .#openbao-ceremony -- init {{cluster}}

# Replace all five shares, from shares 4 and 5 (after a node lost its TPM
# share, or the YubiKey). Writes the next generation to the nodes; then bump
# unsealGeneration in modules/kubernetes/apps/openbao.nix with a PR.
rekey cluster="hellebore":
    nix run .#openbao-ceremony -- rekey {{cluster}}

# Unseal every sealed server with shares 4 and 5: when the nodes can't (two
# or more TPM shares lost).
unseal cluster="hellebore":
    nix run .#openbao-ceremony -- unseal {{cluster}}

# Break-glass: a root token from shares 4 and 5, in a subshell only (never
# printed), revoked when the subshell exits. For when your OIDC login can't
# work (Keycloak down) or isn't enough.
root cluster="hellebore":
    nix run .#openbao-ceremony -- root {{cluster}}

# Re-apply the admin policy and the operator's OIDC login, as yourself
# (`bao login -method=oidc` first).
bootstrap cluster="hellebore":
    nix run .#openbao-ceremony -- bootstrap {{cluster}}
