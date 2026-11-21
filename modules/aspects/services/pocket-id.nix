# Pocket ID: the estate's identity provider, on greennet.
#
# A passkey-only OIDC provider. Cloudflare Access trusts it (tf/cloudflare/
# idps.nix), and through Access it gates every operator-only app and WARP
# device enrollment. It replaces Entra and GitHub, which had stopped working,
# and the email one-time PIN. Until the Cloudflare OIDC client exists (it is
# created in Pocket ID's admin UI after first deploy), idps.nix still lists the
# old providers.
#
# Why greennet: it is the one host whose failure takes everything at home down
# regardless, so an IdP here adds no new way to be locked out of a working
# estate. dandelion0 would have tied logins to the GPU box's uptime.
#
# Reached only through greennet's Cloudflare tunnel (services/greennet-
# tunnel.nix) as https://id.shamrock.systems. It listens on 127.0.0.1, so not
# even br-home -- which greennet's input chain trusts wholesale -- can reach it
# directly. Cloudflare terminates TLS; TRUST_PROXY lets Pocket ID take the
# client address and scheme from the tunnel's forwarded headers.
#
# Deliberately NOT behind Access: it is the thing Access asks. Its own admin UI
# is protected by the admin's passkey.
#
# Accepted risk (operator's call, 2026-11-21): Pocket ID becomes the only
# Access IdP, with no one-time-PIN fallback. If it is down or the passkeys are
# lost, no new Access session can be made anywhere -- ha.kerria.dev included.
# Keep at least two passkeys registered (workstation and phone).
#
# State is SQLite under /var/lib/pocket-id and is NOT backed up. Losing it
# means re-creating the admin, re-registering passkeys and re-issuing the
# Cloudflare OIDC client (new client id + secret into cloudflare.yaml).
# ENCRYPTION_KEY encrypts the signing keys inside that database; it lives in
# sops so a restored database stays readable.
{ ... }:
let
  ipam = import ../../../ipam;
  port = ipam.greennetLoopback.pocketId.port;
in
{
  den.aspects.pocket-id = {
    nixos =
      { config, ... }:
      {
        sops.secrets."pocket-id/encryption-key" = {
          sopsFile = ../../../secrets/hosts/greennet.yaml;
          restartUnits = [ "pocket-id.service" ];
        };

        services.pocket-id = {
          enable = true;
          settings = {
            APP_URL = "https://id.shamrock.systems";
            TRUST_PROXY = true;
            ANALYTICS_DISABLED = true;
            HOST = "127.0.0.1";
            PORT = port;
          };
          # Read by systemd LoadCredential, so the sops file can stay root-only.
          credentials.ENCRYPTION_KEY = config.sops.secrets."pocket-id/encryption-key".path;
        };
      };
  };
}
