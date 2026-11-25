# Applies the cluster's bootstrap Kustomizations (../../../kubernetes/
# bootstrap.nix): RBAC, Cilium, CoreDNS, then Cilium's BGP resources.
#
# Runs on every control-plane node, at boot and whenever the set changes, the
# way k3s applies its auto-deploy manifests. Server-side apply under one
# field manager is idempotent, so several nodes applying the same set is
# harmless. It uses super-admin.conf (system:masters) because it has to work
# before any RBAC binding exists, including the ones it creates.
#
# Until the API server answers, or while a later set's CRDs are not yet
# registered, a pass fails and the unit retries every 15 s, forever.
{
  den.aspects.kubernetes-bootstrap.nixos =
    {
      config,
      lib,
      pkgs,
      ...
    }:
    let
      cfg = config.shamrock.kubernetes;

      bootstrap = import ../../../kubernetes/bootstrap.nix {
        inherit pkgs lib;
        ipam = import ../../../ipam;
        cluster = cfg.cluster;
        kubernetesVersion = cfg.package.version;
        nix-snapshotter = cfg.nix-snapshotter;
      };

      apply = pkgs.writeShellApplication {
        name = "kubernetes-bootstrap";
        runtimeInputs = [ pkgs.kubectl ];
        text = ''
          export KUBECONFIG=${cfg.facts.kubeconfigs}/super-admin.conf
          kubectl get --raw /readyz >/dev/null
          ${lib.concatMapStringsSep "\n" (k: ''
            echo "applying ${k.name}"
            kubectl apply --server-side --force-conflicts \
              --field-manager=shamrock-bootstrap -k ${k.path}
          '') bootstrap.kustomizations}
        '';
      };
    in
    {
      systemd.services.kubernetes-bootstrap = {
        description = "Apply the Kubernetes bootstrap Kustomizations";
        wantedBy = [ "multi-user.target" ];
        after = [ "kube-apiserver.service" ];
        wants = [ "kube-apiserver.service" ];
        unitConfig.StartLimitIntervalSec = 0;
        serviceConfig = {
          Type = "oneshot";
          RemainAfterExit = true;
          ExecStart = lib.getExe apply;
          Restart = "on-failure";
          RestartSec = "15s";
        };
      };
    };
}
