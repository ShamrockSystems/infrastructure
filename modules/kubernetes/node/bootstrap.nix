# Applies the cluster's bootstrap environment: every application in
# flake.nixidyEnvs.<system>.<cluster>-bootstrap, the k8s-bootstrap class of
# the cluster's aspect (../clusters.nix). Today that is RBAC, Cilium, CoreDNS,
# then Cilium's BGP resources, in their `bootstrapWave` order.
#
# Runs on every control-plane node, at boot and whenever the set changes, the
# way k3s applies its auto-deploy manifests. Server-side apply under one
# field manager is idempotent, so several nodes applying the same set is
# harmless. It uses super-admin.conf (system:masters) because it has to work
# before any RBAC binding exists, including the ones it creates.
#
# Only the applications' own directories are applied, never nixidy's `apps/`
# (the Argo CD Application objects it generates for every environment): the
# bootstrap set is this unit's, and Argo does not manage it.
#
# Until the API server answers, or while a later app's CRDs are not yet
# registered, a pass fails and the unit retries every 15 s, forever.
{ config, ... }:
let
  nixidyEnvs = config.flake.nixidyEnvs.x86_64-linux;
in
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
      env = nixidyEnvs."${cfg.cluster.name}-bootstrap";

      apps =
        lib.sort
          (a: b: a.bootstrapWave < b.bootstrapWave || (a.bootstrapWave == b.bootstrapWave && a.name < b.name))
          (
            map (name: env.config.applications.${name}) (
              lib.filter (name: name != env.config.nixidy.appOfApps.name) env.config.nixidy.publicApps
            )
          );

      apply = pkgs.writeShellApplication {
        name = "kubernetes-bootstrap";
        runtimeInputs = [ pkgs.kubectl ];
        text = ''
          export KUBECONFIG=${cfg.facts.kubeconfigs}/super-admin.conf
          kubectl get --raw /readyz >/dev/null
          ${lib.concatMapStringsSep "\n" (app: ''
            echo "applying ${app.name}"
            kubectl apply --server-side --force-conflicts \
              --field-manager=shamrock-bootstrap -f ${env.environmentPackage}/${app.output.path}
          '') apps}
        '';
      };
    in
    {
      systemd.services.kubernetes-bootstrap = {
        description = "Apply the Kubernetes bootstrap manifests";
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
