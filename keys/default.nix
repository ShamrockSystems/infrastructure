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

  # Dedicated key for coding agents inside the herdr VM. Grants only
  # read-only diagnostics (`agent-ro`) and allowlisted bastion forwarding
  # (`agent-jump`), never standing wheel/root privileges.
  herdrAgent = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAINFxGTELkq/dYseRupypdCmsNW8IKhmDN3lHCqNhCF0h herdr-agent@shamrock";

  # Operator SSH user CA public key for Tier 2 time-bounded elevation
  # (`just agent-grant <host> [ttl]`). The private CA key lives only on the
  # operator workstation (~/.shamrock/ssh-ca/agent-ca).
  agentCa = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEl3cD7GcG3cZcPT1aMeXYh3/uxtxUMZb/i5YJ3vkQ8Y shamrock-agent-ca";

  # nixbot's key for its remote builders (`nix-builder` on the hellebores,
  # modules/aspects/nix-builder.nix); the private half is `builder-ssh-key`
  # in secrets/hosts/nixbot.yaml. null until it exists: no builder user.
  nixbotBuilder = null;

  # Each cluster's attic cache signing key (modules/kubernetes/apps/nix-cache.nix).
  # attic generates it when the cache is created and keeps the private half
  # in its database; this is what `attic cache info` printed (2026-12-03).
  # Recreating the cache means a new key here and a node switch.
  nixCache.hellebore = "hellebore:uiLxtgeJ5w2oyNCxJ4A+nPhfeayntTNMSYgULXiBOqA=";

  # Hosts' sshd ed25519 keys, which SSH clients pin (herdr's known_hosts,
  # modules/aspects/services/herdr/_guest.nix). Each was checked on
  # 2026-12-05 against the host's age recipient in /.sops.yaml, which
  # sops-nix derives from the same key (`ssh-to-age`), so a key here is the
  # one the host decrypts its secrets with, not just what answered first. A
  # reinstalled host needs its new key here as well as in .sops.yaml.
  hostKeys = {
    greennet = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIE1rI0pDE0sbNKqoE+p2PtAcNYPKKlojSFFpi172ZVzG";
    dandelion0 = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIKtZ3KHBZVbJUA8lbIS+GoLRfvgjdu5B33PMX9zfGzNG";
    hellebore0 = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOlHydrLIzBmIz8XvASidPj8FbEdCPpSNf9DYzqVTNCS";
    hellebore1 = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPm1S7DafBmWjhJQxMxL7Xz1aJLvmW3ZsC6s+DFHuHXy";
    hellebore2 = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOsDaW9bGJ18cDapsRaorqQkw42diPnW703+M4FbHu/0";
    nut-office = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHKQWx9xDCeyYWrYITw9ztB1GNcS7PBQo+nI6LpgKoTu";
    nut-rack-2200 = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAICbzAEZqmzQh/g0U4VGazavpjp2Hvc3+23wfzQxuwknc";
    nut-rack-1500 = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAXnsIYXf9ibGkXi7ygwPSDPGWUQ8lpuHXMOsDP+g4Ur";
    vm-canary = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIIcOGG+gx+m0E8hK5LeFBswrv7zM2RyPi0T1/PRkd25j";
    # herdr's key since it was a MicroVM on dandelion0 (2026-11-20). Carried
    # over to the KubeVirt VM at cutover, so clients and sops see the same host.
    herdr = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAINAW/GTujFoot0oX3ILzSkT0vKgWJnfXB1u/YYodeUwY";
  };
}
