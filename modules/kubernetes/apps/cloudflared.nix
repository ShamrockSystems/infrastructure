# Public ingress for a cluster: a Cloudflare tunnel of its own, its
# connectors running as pods, handing every request to the Istio ingress
# Gateway (./istio.nix), which routes by hostname.
#
#   client -> Cloudflare edge (TLS, Access, WAF) -> tunnel <cluster>
#          -> cloudflared pod -> ingress-istio.istio-ingress.svc :80
#          -> HTTPRoute -> app
#
# Why connectors in the cluster and not greennet's (decided 2026-12-03):
# greennet's tunnel (../../aspects/services/greennet-tunnel.nix) is the way
# back in when everything else is down: it carried Pocket ID, then the IdP
# behind every Access login, and carries the WARP routes deploys go over from
# away. App
# traffic, and whatever abuse a public name attracts, would share that one
# process on one host, so a busy or attacked app could take the operator's
# own access with it. Pointing greennet's connector at the Gateway's
# load-balancer address would also have worked (its tunnel_out chain already
# allows the LB range, for WARP) and needed nothing new; the coupling is what
# ruled it out. Pods also give one connector per node, so public apps stay up
# through the one-node-at-a-time reboots Ceph asks for, and the path stays
# inside the cluster instead of going greennet -> Arista -> BGP -> node.
#
# Also rejected: a WAN port forward (the LB range is private and VLAN 30 has
# no GUA, and every public thing here is a tunnel); a controller that creates
# tunnels and DNS from Kubernetes objects (a Cloudflare token with edit
# rights inside the cluster, and Cloudflare state outside OpenTofu).
#
# Three parts:
#
#   cloudflared         (k8s, Argo CD) the namespace and a Deployment, one
#                       replica per node, spread across them, with a PDB.
#                       Image built from pkgs.cloudflared (nix-snapshotter),
#                       so it is the same version as greennet's connector.
#   cloudflared-node    (nixos, every node) the tunnel token, from sops into
#                       the Secret the pods read, through bootstrapSecrets
#                       (../node/bootstrap.nix). Off until the token exists:
#                       shamrock.kubernetes.cloudflared.tunnelToken.
#   cloudflared-tunnel  (cloudflare, included by greennet, as rook-ceph-dns
#                       is) the tunnel and its ingress rules, for every
#                       cluster.
#
# The tunnel's ingress is one catch-all rule to the Gateway: routing by host
# is the Gateway's job, so a name with no HTTPRoute gets its 404, and
# publishing an app takes no tunnel change. An app publishes a name with an
# HTTPRoute on the Gateway plus a proxied CNAME to the tunnel, carried on an
# extra aspect greennet includes (canary.nix: canary-public); add an Access
# application with the `operator` policy for anything private. Names are one
# label under the zone (<app>.shamrock.systems): Universal SSL covers
# *.shamrock.systems but not *.<x>.shamrock.systems. One CNAME per app, never
# a wildcard, so a mistyped name does not resolve.
#
# Cloudflare terminates TLS. The hop from cloudflared to the Gateway is plain
# HTTP inside the cluster; the namespace is in the ambient mesh, so ztunnel
# carries it over HBONE where both ends are meshed. The client's address is
# in CF-Connecting-IP.
#
# The tunnel token is created out of band, like every tunnel's (dashboard,
# after `just tofu apply cloudflare` creates the tunnel): reading it through
# the provider would write it into OpenTofu state. To enable, as the operator:
#   just tofu apply cloudflare
#   copy the `<cluster>` tunnel's token from the dashboard into
#   just secrets-edit clusters/<cluster>.yaml   (cloudflared: tunnel-token: ...)
#   set shamrock.kubernetes.cloudflared.tunnelToken = true
#   (../../aspects/hellebore-node.nix), switch the nodes, `just k8s render`.
{
  ipam,
  secrets,
  cloudflare,
  ...
}:
let
  namespace = "cloudflared";

  # The Service istiod makes for the Gateway `ingress` of class `istio`
  # (<gateway>-<class>, ./istio.nix).
  gatewayServiceOf = c: "ingress-istio.istio-ingress.svc.${c.domain}";
in
{
  # ── The cluster (day-2, Argo CD).
  den.aspects.cloudflared.k8s =
    {
      cluster,
      pkgs,
      nix-snapshotter,
      ...
    }:
    let
      inherit (import ./_nix-image.nix { inherit pkgs nix-snapshotter; }) buildNixImage;

      image = buildNixImage {
        name = "cloudflared";
        config = {
          entrypoint = [ "${pkgs.cloudflared}/bin/cloudflared" ];
          # The edge's own certificates are built in; this is for the HTTPS
          # calls cloudflared makes besides.
          env = [ "SSL_CERT_FILE=${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt" ];
        };
      };

      labels.app = "cloudflared";
      metricsPort = 2000;
      replicas = builtins.length cluster.nodes;
    in
    {
      applications.cloudflared = {
        inherit namespace;
        createNamespace = true;
        resources.namespaces.${namespace}.metadata.labels."istio.io/dataplane-mode" = "ambient";

        resources.deployments.cloudflared.spec = {
          inherit replicas;
          selector.matchLabels = labels;
          strategy = {
            type = "RollingUpdate";
            rollingUpdate.maxUnavailable = 1;
          };
          template = {
            metadata.labels = labels;
            spec = {
              # One per node where possible, but all of them running even
              # with a node down.
              topologySpreadConstraints = [
                {
                  maxSkew = 1;
                  topologyKey = "kubernetes.io/hostname";
                  whenUnsatisfiable = "ScheduleAnyway";
                  labelSelector.matchLabels = labels;
                }
              ];
              automountServiceAccountToken = false;
              securityContext = {
                runAsNonRoot = true;
                runAsUser = 65532;
                runAsGroup = 65532;
                seccompProfile.type = "RuntimeDefault";
              };
              containers = [
                {
                  name = "cloudflared";
                  image = "nix:0${image}";
                  imagePullPolicy = "IfNotPresent";
                  args = [
                    "tunnel"
                    "--no-autoupdate"
                    "--metrics"
                    "0.0.0.0:${toString metricsPort}"
                    "run"
                  ];
                  env = [
                    {
                      name = "TUNNEL_TOKEN";
                      valueFrom.secretKeyRef = {
                        name = "tunnel-token";
                        key = "token";
                      };
                    }
                  ];
                  ports = [
                    {
                      name = "metrics";
                      containerPort = metricsPort;
                      protocol = "TCP";
                    }
                  ];
                  # /ready answers 200 once the connector holds at least one
                  # connection to the edge; restart one that has lost them all.
                  livenessProbe = {
                    httpGet = {
                      path = "/ready";
                      port = metricsPort;
                    };
                    initialDelaySeconds = 10;
                    periodSeconds = 10;
                    failureThreshold = 3;
                  };
                  readinessProbe.httpGet = {
                    path = "/ready";
                    port = metricsPort;
                  };
                  resources = {
                    requests = {
                      cpu = "10m";
                      memory = "32Mi";
                    };
                    limits.memory = "256Mi";
                  };
                  securityContext = {
                    allowPrivilegeEscalation = false;
                    capabilities.drop = [ "ALL" ];
                    readOnlyRootFilesystem = true;
                  };
                }
              ];
            };
          };
        };

        # Rolling node reboots take one connector at a time.
        resources.podDisruptionBudgets.cloudflared.spec = {
          minAvailable = if replicas > 1 then replicas - 1 else 1;
          selector.matchLabels = labels;
        };
      };
    };

  # ── Hosts: every node (included by ../../aspects/hellebore-node.nix).
  den.aspects.cloudflared-node.nixos =
    { config, lib, ... }:
    let
      cfg = config.shamrock.kubernetes;
    in
    {
      options.shamrock.kubernetes.cloudflared.tunnelToken = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Give the cluster's cloudflared pods their tunnel token from sops (`cloudflared/tunnel-token` in the cluster's secrets file). Turn on once the token is there.";
      };

      config = lib.mkIf cfg.cloudflared.tunnelToken {
        sops.secrets."cloudflared/tunnel-token" = {
          sopsFile = secrets + "/clusters/${cfg.cluster.name}.yaml";
        };
        shamrock.kubernetes.bootstrapSecrets."${namespace}/tunnel-token".files.token =
          config.sops.secrets."cloudflared/tunnel-token".path;
      };
    };

  # ── Cloudflare: each cluster's tunnel (included by greennet).
  den.aspects.cloudflared-tunnel.cloudflare = {
    resource.cloudflare_zero_trust_tunnel_cloudflared = builtins.mapAttrs (name: _: {
      account_id = cloudflare.account;
      inherit name;
      config_src = "cloudflare";
      # No tunnel_secret: the connectors authenticate with the token.
    }) ipam.kubernetes.clusters;

    resource.cloudflare_zero_trust_tunnel_cloudflared_config = builtins.mapAttrs (name: c: {
      account_id = cloudflare.account;
      tunnel_id = "\${cloudflare_zero_trust_tunnel_cloudflared.${name}.id}";
      # One catch-all: the Gateway routes by host (see the header).
      config.ingress = [ { service = "http://${gatewayServiceOf c}:80"; } ];
    }) ipam.kubernetes.clusters;
  };
}
