# OpenTofu stacks: `just tofu <recipe> <stack>`. One stack per account, each
# declared under shamrock.tofu.stacks (see ./tofu.nix); today: cloudflare and
# openbao. Credentials come out of sops at run time and never reach the store
# (openbao's is the operator's own `bao login` token); state is local, under
# .tofu/<stack>/, and gitignored.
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
