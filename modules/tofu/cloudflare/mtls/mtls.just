# Client certificates (mTLS): `just mtls <recipe>`. Issuing a certificate for a
# device is three steps, because only the middle one belongs to Cloudflare:
#
#   just mtls key pixel-10 greencappuccino.net    key + CSR, on this machine
#   git add modules/tofu/cloudflare/mtls/csr/greencappuccino.net/pixel-10.csr
#   just tofu apply cloudflare                    Cloudflare signs the CSR
#   just mtls p12 pixel-10                        bundle for the device
#
# The zone is the one whose hostnames the certificate is for; Cloudflare's
# managed CA is per zone. An optional third argument sets the Common Name the
# dashboard and the device show:  just mtls key pixel-10 kerria.dev "Pixel 10"
#
# The private key never leaves this workstation and is never committed; it
# lives under ~/.shamrock/mtls (override with MTLS_DIR).

# Module recipes run from the module's own directory; flake refs need the root.
set working-directory := "../../../.."

# Generate a private key and CSR for a device, on a zone.
key device zone cn="":
    nix run .#mtls-client-cert -- key {{device}} {{zone}} {{quote(cn)}}

# Bundle the issued certificate with its key into a .p12 for import.
# Set MTLS_LEGACY=1 if an older device refuses the file.
p12 device:
    nix run .#mtls-client-cert -- p12 {{device}}

# What exists, and how far along each device is.
list:
    nix run .#mtls-client-cert -- list
