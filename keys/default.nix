# Public keys used across the estate. Public material only -- nothing here is
# secret, so it is fine in the store and in git.
#
# Shared so that the NixOS hosts and the Arista config cannot drift apart on
# which key is authorised.
#
# Age recipients for sops are not here: they live in /.sops.yaml, which the
# sops CLI reads directly and which cannot read Nix.
{
  shamrock = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIC3lKHLCCuKIML3lMMY3tK+uUrc9XUViU3P8O8r0bFmZ";

  # Dedicated key for coding agents inside the herdr MicroVM. Grants only
  # read-only diagnostics (`agent-ro`) and allowlisted bastion forwarding
  # (`agent-jump`), never standing wheel/root privileges.
  herdrAgent = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAINFxGTELkq/dYseRupypdCmsNW8IKhmDN3lHCqNhCF0h herdr-agent@shamrock";

  # Operator SSH user CA public key for Tier 2 time-bounded elevation
  # (`just agent-grant <host> [ttl]`). The private CA key lives only on the
  # operator workstation (~/.shamrock/ssh-ca/agent-ca).
  agentCa = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEl3cD7GcG3cZcPT1aMeXYh3/uxtxUMZb/i5YJ3vkQ8Y shamrock-agent-ca";

  # Each cluster's attic cache signing key (modules/kubernetes/apps/nix-cache.nix).
  # attic generates it when the cache is created and keeps the private half
  # in its database; this is what `attic cache info` printed (2026-12-03).
  # Recreating the cache means a new key here and a node switch.
  nixCache.hellebore = "hellebore:uiLxtgeJ5w2oyNCxJ4A+nPhfeayntTNMSYgULXiBOqA=";
}
