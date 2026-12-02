# Client certificates for mTLS in front of the Home Assistants.
#
# Two commands around one Cloudflare-side step:
#
#   just mtls key pixel-10 greencappuccino.net   private key + CSR, here
#   just tofu apply cloudflare   Cloudflare signs the CSR (../_terranix/mtls.nix)
#   just mtls p12 pixel-10       bundle the signed certificate with the key
#
# The zone matters because Cloudflare's managed CA is per zone: the CSR lands
# in ./csr/<zone>/ and is signed there, and the certificate is only good on
# that zone's hostnames. Device names stay unique across zones -- the keys sit
# side by side in one directory -- so after `key`, the device alone finds it.
#
# The upstream guide is written for macOS and moves the CSR and the certificate
# through the clipboard with pbcopy/pbpaste, because issuance happens by hand in
# the dashboard. Issuance is declarative here, so there is no clipboard step at
# all: the CSR is committed (it is a public request, not a secret), and the
# signed certificate comes back through OpenTofu state.
#
# The private key never leaves this machine and never enters the repository.
# Keys live under $MTLS_DIR -- outside the repo entirely, so no .gitignore rule
# stands between a private key and a commit.
{ pkgs }:
pkgs.writeShellApplication {
  name = "mtls-client-cert";
  runtimeInputs = with pkgs; [
    openssl
    jq
    coreutils
    git
  ];
  text = ''
    # Every file this writes is secret until proven otherwise.
    umask 077

    repo="$(git rev-parse --show-toplevel)"
    : "''${MTLS_DIR:=$HOME/.shamrock/mtls}"
    csrdir="$repo/modules/tofu/cloudflare/mtls/csr"
    state="$repo/.tofu/cloudflare/terraform.tfstate"

    # Matches the resource key convention in modules/tofu/cloudflare/_terranix/mtls.nix.
    key_of() { printf '%s' "$1" | tr -c 'a-zA-Z0-9' '_'; }

    usage() {
      cat >&2 <<'USAGE'
    usage: mtls-client-cert key  <device> <zone> [common name]
                                            generate a private key and CSR
           mtls-client-cert p12  <device>   bundle the issued certificate
           mtls-client-cert list            show what exists and its state

    The device name is a file name: keep it plain (pixel-10, hawthorn). The
    Common Name is what the Cloudflare dashboard and the device show, and
    defaults to the device name; give one when that should read differently.
    The zone must be one modules/tofu/cloudflare/_terranix/mtls.nix protects, by its CSR directory.

    env:
      MTLS_DIR      where private material lives (default ~/.shamrock/mtls)
      MTLS_LEGACY   set to 1 if a device refuses the .p12 -- see below
    USAGE
      exit 64
    }

    cmd="''${1:-}"; device="''${2:-}"
    [ -n "$cmd" ] || usage

    # The CSR for a device, whichever zone it is under. Empty if none.
    csr_of() {
      local c
      for c in "$csrdir"/*/"$1.csr"; do
        [ -e "$c" ] && { printf '%s' "$c"; return; }
      done
      return 0
    }

    case "$cmd" in
      key)
        zone="''${3:-}"
        [ -n "$device" ] && [ -n "$zone" ] || usage
        cn="''${4:-$device}"

        # The directories sit beside protectedHosts in mtls.nix, so a missing
        # one is a typo or a zone that is not protected yet.
        if [ ! -d "$csrdir/$zone" ]; then
          echo "no $csrdir/$zone -- is $zone in protectedHosts in modules/tofu/cloudflare/_terranix/mtls.nix?" >&2
          exit 1
        fi

        existing="$(csr_of "$device")"
        if [ -n "$existing" ]; then
          echo "refusing: $device already has a CSR at $existing" >&2
          exit 1
        fi

        mkdir -p "$MTLS_DIR"
        chmod 700 "$MTLS_DIR"

        keyfile="$MTLS_DIR/$device-key.pem"
        csrfile="$csrdir/$zone/$device.csr"

        if [ -e "$keyfile" ]; then
          echo "refusing to overwrite $keyfile" >&2
          echo "a new key would invalidate the certificate already issued for it." >&2
          exit 1
        fi

        # No -subj country/org: they are cosmetic for a client certificate and
        # the CN is what identifies the device in the dashboard.
        openssl req -new -newkey rsa:2048 -nodes \
          -keyout "$keyfile" \
          -out    "$csrfile" \
          -subj   "/CN=$cn" 2>/dev/null

        chmod 600 "$keyfile"
        chmod 644 "$csrfile"

        echo "key  $keyfile   (secret, never leaves this machine)"
        echo "csr  $csrfile   (public -- commit it)"
        echo
        echo "next: git add modules/tofu/cloudflare/mtls/csr/$zone/$device.csr && just tofu apply cloudflare"
        ;;

      p12)
        [ -n "$device" ] || usage
        keyfile="$MTLS_DIR/$device-key.pem"
        certfile="$MTLS_DIR/$device-cert.pem"
        p12file="$MTLS_DIR/$device.p12"
        rkey="client_cert_$(key_of "$device")"

        [ -f "$keyfile" ] || { echo "no private key at $keyfile -- run 'key' first" >&2; exit 1; }
        [ -f "$state" ] || { echo "no OpenTofu state at $state -- run 'just tofu apply cloudflare' first" >&2; exit 1; }

        # The issued certificate is public material, so reading it out of state
        # rather than the API keeps this offline and needs no token.
        jq -r --arg k "$rkey" '
          .resources[]
          | select(.type == "cloudflare_client_certificate" and .name == $k)
          | .instances[0].attributes.certificate // empty
        ' "$state" > "$certfile"

        if ! grep -q "BEGIN CERTIFICATE" "$certfile"; then
          rm -f "$certfile"
          echo "no issued certificate for '$device' in state." >&2
          echo "is its CSR under modules/tofu/cloudflare/mtls/csr/<zone>/ committed, and has 'just tofu apply cloudflare' run since?" >&2
          exit 1
        fi

        # Guard against pairing a certificate with the wrong key -- the failure
        # mode otherwise is a .p12 that imports fine and then fails the
        # handshake on the device, which is a miserable thing to debug.
        certmod="$(openssl x509 -in "$certfile" -noout -modulus | openssl sha256)"
        keymod="$(openssl rsa  -in "$keyfile"  -noout -modulus | openssl sha256)"
        if [ "$certmod" != "$keymod" ]; then
          echo "certificate in state does not match $keyfile" >&2
          exit 1
        fi

        # Read the password rather than taking it as an argument: an argument
        # ends up in shell history and in the process list.
        printf 'export password for %s.p12: ' "$device" >&2
        read -rs p12pass; echo >&2
        [ -n "$p12pass" ] || { echo "empty password refused" >&2; exit 1; }

        legacy=()
        if [ "''${MTLS_LEGACY:-0}" = "1" ]; then
          # OpenSSL 3 defaults to AES-256-CBC, which some older Android and iOS
          # keystores cannot read. -legacy writes the older RC2/3DES format.
          legacy=(-legacy)
        fi

        cn="$(openssl x509 -in "$certfile" -noout -subject -nameopt multiline \
              | sed -n 's/^ *commonName *= *//p')"

        openssl pkcs12 -export "''${legacy[@]}" \
          -out     "$p12file" \
          -in      "$certfile" \
          -inkey   "$keyfile" \
          -name    "HA $cn client certificate" \
          -passout "pass:$p12pass"

        chmod 600 "$p12file"
        unset p12pass

        echo "p12  $p12file"
        openssl x509 -in "$certfile" -noout -subject -dates | sed 's/^/     /'
        echo
        echo "transfer it to the device over something private, then delete the copy."
        echo "if the device refuses the import, retry with MTLS_LEGACY=1."
        ;;

      list)
        printf '%-24s %-20s %-8s %s\n' DEVICE ZONE ISSUED KEY
        for c in "$csrdir"/*/*.csr; do
          [ -e "$c" ] || continue
          d="$(basename "$c" .csr)"
          z="$(basename "$(dirname "$c")")"
          rkey="client_cert_$(key_of "$d")"
          issued=no
          if [ -f "$state" ] && jq -e --arg k "$rkey" '
                .resources[] | select(.type == "cloudflare_client_certificate" and .name == $k)
              ' "$state" >/dev/null 2>&1; then
            issued=yes
          fi
          haskey=no; [ -f "$MTLS_DIR/$d-key.pem" ] && haskey=yes
          printf '%-24s %-20s %-8s %s\n' "$d" "$z" "$issued" "$haskey"
        done
        ;;

      *) usage ;;
    esac
  '';
}
