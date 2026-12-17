# LiteLLM on dandelion0: the one front door to its inference servers. Clients
# see a single OpenAI-compatible API and pick a server by model name:
#
#   base URL   http://llm.lan.shamrock.systems:8080/v1
#   auth       Authorization: Bearer <key>
#
# The key is the same sops secret the servers themselves check,
# llama-server/api-key in secrets/hosts/dandelion0.yaml:
#
#   sops -d --extract '["llama-server"]["api-key"]' secrets/hosts/dandelion0.yaml
#
# LiteLLM checks it as its master key and presents it again to the servers.
# Rotating it takes a `just secrets-edit`, a deploy, and a restart of the
# servers (sops-nix restarts LiteLLM itself).
#
# Behind it, on localhost only:
#
#   port   unit                                    starts
#   8081   strata-flash-next (services/strata-     at boot
#          server.nix), or whichever manual
#          llama-* unit was started in its place
#   8082   llama-9b-p4000 (services/llama-         by hand (stops Qwen4,
#          server.nix)                             which has its card)
#   8083   llama-inkling-p40 (services/llama-      by hand (stops Strata,
#          server.nix)                             which has its card)
#   8084   llama-qwen4-35b-p4000 (services/        at boot (beside Strata)
#          llama-server.nix)
#
# Why a gateway: before it, every server sat on 8080 itself, so only one model
# could be up at a time even when they used different cards. Now the P4000's
# Qwen4 runs beside Strata on the three P40s, each on its own port, and clients
# reach both (and the by-hand units, when started) through one URL and one
# key.
#
# Each server file adds its own models to services.litellm.settings.model_list,
# so this file doesn't need to know them. /v1/models lists every model on the
# list, including the manual llama-* units that are not running: a request for
# one of those fails until someone starts it (which stops the default holding
# its port or cards).
#
# No database: LiteLLM runs with only its master key, without per-user keys,
# spend tracking or the admin UI's logins.
#
# Who reaches 8080 is greennet's decision (router/firewall.nix): the home
# network can reach the shamrock side, and Home Assistant has one rule for
# this port on dandelion0. The name is served by greennet, from
# llm-gateway-dns below.
{ ipam, ... }:
let
  port = 8080;
in
{
  den.aspects.llm-gateway = {
    nixos =
      { config, ... }:
      {
        services.litellm = {
          enable = true;
          # Every interface: the LAN reaches it, and the key is what gates it.
          host = "0.0.0.0";
          inherit port;
          environmentFile = config.sops.templates."litellm.env".path;

          settings = {
            general_settings.master_key = "os.environ/LITELLM_MASTER_KEY";
            # Its default request timeout (6000 s) already covers the slowest
            # case seen: a 75K-token prompt into the 9B, ~8 minutes before the
            # first token. Body keys it doesn't know, such as Strata's
            # experimental_speed_projection or llama.cpp's
            # chat_template_kwargs, are passed through unchanged (checked
            # against 1.86.0).
            # Prometheus metrics are open source since LiteLLM 1.80; the
            # callback mounts /metrics on the proxy port behind the master key
            # (monitoring-dandelion0.nix scrapes it).
            litellm_settings = {
              telemetry = false;
              callbacks = [ "prometheus" ];
            };
          };

          # The module's defaults, plus: use the cost map shipped in the
          # package rather than fetching it from GitHub at every start.
          environment = {
            SCARF_NO_ANALYTICS = "True";
            DO_NOT_TRACK = "True";
            ANONYMIZED_TELEMETRY = "False";
            LITELLM_LOCAL_MODEL_COST_MAP = "True";
          };
        };

        # LiteLLM reads its keys from the environment; the template keeps the
        # secret out of the store. Both are the one key: what clients present,
        # and what LiteLLM presents to the servers (BACKEND_API_KEY, named in
        # each server's model_list entries).
        sops.templates."litellm.env" = {
          content = ''
            LITELLM_MASTER_KEY=${config.sops.placeholder."llama-server/api-key"}
            BACKEND_API_KEY=${config.sops.placeholder."llama-server/api-key"}
          '';
          restartUnits = [ "litellm.service" ];
        };

        networking.firewall.allowedTCPPorts = [ port ];
      };
  };

  # A name for the API, served by greennet.
  den.aspects.llm-gateway-dns.dns.records."llm.lan.shamrock.systems".a = [
    (ipam.staticByName ipam.networks.shamrock-internet "dandelion0").ipAddress
  ];
}
