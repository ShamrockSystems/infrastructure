# The TL-SG1024DE rack edge switch: `just easysmart <recipe>`. VLANs and PVIDs
# generated from IPAM, converged over an ssh forward through greennet -- the
# only thing that can reach the switch's management. Prefix with
# EASYSMART_HOST=<ip> to reach it somewhere other than its IPAM address.

# Module recipes run from the module's own directory; flake refs need the root.
set working-directory := "../../.."

# Show what would change on the switch. Applies nothing.
diff:
    nix run .#easysmart-deploy -- diff

# Converge, then re-read and fail on anything that did not take.
# Pass --cut-uplink for the step that moves the uplink's native VLAN.
apply *args:
    nix run .#easysmart-deploy -- apply {{args}}
