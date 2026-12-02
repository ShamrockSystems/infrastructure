# The Arista 7050TX: `just arista <recipe>`. The generated config
# (./_startup-config.nix) is the source of truth; these converge the switch to
# it. ZTP only ever runs once, so this is how day-2 changes land.

# Module recipes run from the module's own directory; flake refs need the root.
set working-directory := "../../.."

# Show what would change on the switch. Applies nothing.
diff:
    nix run .#arista-deploy -- diff

# Apply with an auto-revert timer, verify, then confirm only if checks pass.
apply:
    nix run .#arista-deploy -- apply

# Confirm a pending timed commit by hand (apply does this automatically).
confirm:
    nix run .#arista-deploy -- confirm

# Discard a pending session / revert a timed commit immediately.
abort:
    nix run .#arista-deploy -- abort
