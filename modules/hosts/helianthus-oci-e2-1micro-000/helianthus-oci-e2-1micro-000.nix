# helianthus-oci-e2-1micro-000: a cloud VM (see modules/hosts.nix for which cloud and shape).
# It hosts the estate's dead-man's switch for cluster alerting
# (../../aspects/services/heartbeat/heartbeat.nix).
{ den, ... }:
{
  den.aspects.helianthus-oci-e2-1micro-000 = {
    includes = [
      den.aspects.cloud-vm
      den.aspects.heartbeat
    ];
    nixos = {
      imports = [ ./_hardware-configuration.nix ];
      # Off until secrets/hosts/helianthus-oci-e2-1micro-000.yaml holds
      # heartbeat/token, heartbeat/discord-webhook and cloudflared/token
      # (the steps are in heartbeat.nix's header).
      shamrock.heartbeat.enable = false;
    };
  };
}
