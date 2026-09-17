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
}
