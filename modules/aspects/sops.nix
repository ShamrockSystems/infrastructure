# Secret provisioning for the whole fleet.
#
# Secrets live encrypted in ../../secrets and are committed to git. Each host
# decrypts with an age identity derived from its own sshd host key -- the key
# sshd generated on first boot -- so no private key is ever distributed, and a
# host that has never seen a secret needs no bootstrap to receive one.
#
# Who can decrypt what is decided in /.sops.yaml, not here.
#
# To add a secret, encrypt it:
#
#   just secrets-edit hosts/greennet.yaml   # one host  (preferred)
#   just secrets-edit common.yaml           # every host
#
# then declare it, in whichever aspect owns the service that needs it:
#
#   sops.secrets."frr/bgp-password" = {
#     sopsFile = ../../secrets/hosts/greennet.yaml;   # omit for common.yaml
#     owner = "frr";
#     mode = "0400";
#     restartUnits = [ "frr.service" ];
#   };
#
# and hand the service the *path*, /run/secrets/frr/bgp-password. Never read the
# value into Nix: anything interpolated into a derivation is world-readable in
# the store. Services that only take a literal need sops.templates, which
# renders a config file at activation with the secret substituted in.
#
# Two things invalidate a host's access, both fixed by re-running
# `just secrets-host-keys` and `just secrets-rekey`:
#   - reinstalling it, which gives sshd a new host key
#   - deleting /etc/ssh/ssh_host_ed25519_key by hand
{ inputs, secrets, ... }:
{
  den.schema.host.includes = [
    {
      nixos = {
        imports = [ inputs.sops-nix.nixosModules.sops ];

        sops = {
          # Where a secret comes from when it does not name a sopsFile itself.
          defaultSopsFile = secrets + "/common.yaml";

          # The host's own sshd key, converted to an age identity at activation.
          # Named explicitly rather than inherited from services.openssh.hostKeys
          # so that changing sshd cannot quietly change what is able to decrypt.
          age.sshKeyPaths = [ "/etc/ssh/ssh_host_ed25519_key" ];

          # There is no GPG anywhere in this estate. Left at its default,
          # sops-nix would also offer the RSA host key through gnupg.
          gnupg.sshKeyPaths = [ ];

          # Proof the pipeline works end to end, and the reason common.yaml is
          # not an empty file -- sops has nothing to encrypt in one.
          #   ssh <host> sudo cat /run/secrets/placeholder
          # Delete this and its key in common.yaml once a real secret has taken
          # its place.
          secrets.placeholder = { };
        };
      };
    }
  ];
}
