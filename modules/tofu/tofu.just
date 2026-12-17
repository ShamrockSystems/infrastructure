# OpenTofu stacks: `just tofu <recipe> <stack>`. One stack per account, each
# declared under shamrock.tofu.stacks (see ./tofu.nix); today: cloudflare and
# openbao. Credentials come out of sops at run time and never reach the store
# (openbao's is the operator's own `bao login` token); state is in the
# cluster's object store, encrypted (s3://tofu-state/<stack>/, see ./tofu.nix),
# with plaintext backups after each apply under .tofu/<stack>/backups/.
#
# No destroy recipe on purpose -- for cloudflare it would delete every record
# in the account. If you genuinely mean it: nix run .#tofu-<stack>.destroy

# Module recipes run from the module's own directory; flake refs need the root.
set working-directory := "../.."

# What would change in the account. Applies nothing.
plan stack *args:
    nix run .#tofu-{{stack}}.plan -- {{args}}

apply stack *args:
    nix run .#tofu-{{stack}}.apply -- {{args}}

# Read the current state (e.g. `just tofu show cloudflare -json`).
show stack *args:
    nix run .#tofu-{{stack}}.show -- {{args}}

# Once, after the tofu-state bucket exists (Argo syncs it): its keys and a
# state passphrase into secrets/tofu.yaml, versioning on the bucket. Needs a
# cluster-admin kubeconfig. Commit secrets/tofu.yaml afterwards.
state-setup:
    nix run .#tofu-state-setup

# Once per stack: move .tofu/<stack>/terraform.tfstate into the bucket,
# encrypted, keep the local file in .tofu/<stack>/pre-s3/, and plan (which
# should say no changes).
migrate stack:
    nix run .#tofu-{{stack}}.migrate

# Copy the `tofu-state-ro`/`tofu-state-rw` S3 keys and the state passphrase
# into OpenBao kv for CI's PR plans and Cloudflare applies, and verify their
# access (the RGW bucket policy itself is on the ObjectBucketClaim in
# ../kubernetes/apps/tofu-state.nix). Needs a cluster-admin kubeconfig and
# `bao login -method=oidc`.
ci-setup:
    nix run .#tofu-ci-setup
