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
# Each app directory in nixidy's environment is a symlink to the app's own
# store path, and kubectl reads a symlink given as `-f <dir>` as a file ("is
# a directory"), so the paths end in `/`, which resolves the link
# (2026-12-02, the first switch after the move to nixidy).
#
# Only the applications' own directories are applied, never nixidy's `apps/`
# (the Argo CD Application objects it generates for every environment): the
# bootstrap set is this unit's, and Argo does not manage it.
#
# kubectl applies a directory's files in name order, not dependency order, so
# an app's Namespace goes in an earlier wave than the app, and the unit waits
# for any CRDs an app ships to be Established before the next app. CRDs that
# appear later (Cilium's, registered by its agent) are covered by the retry:
# until the API server answers, or while a later app's kinds are not yet
# registered, a pass fails and the unit retries every 15 s, forever.
#
# Last, it gives Argo CD its credential for this (private) repository: a
# read-only GitHub deploy key, kept in secrets/clusters/<cluster>.yaml as
# `argocd/repo-key`, written into Argo's repository Secret straight from
# /run/secrets so it never enters the store. Off until the key exists:
# turning it on before would fail every build's sops validation. To enable,
# as the operator:
#   ssh-keygen -t ed25519 -N "" -C argocd-<cluster> -f /tmp/argocd-<cluster>
#   add the .pub as a read-only deploy key on the GitHub repository
#   just secrets-edit clusters/<cluster>.yaml   (argocd: repo-key: |, the private key)
#   shred the files, and set shamrock.kubernetes.argocd.repoKey = true
#   (modules/aspects/hellebore-node.nix)
{ config, secrets, ... }:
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

      repoKey = config.sops.secrets."argocd/repo-key".path;

      # The repository Secret Argo CD looks for (label secret-type=repository),
      # with the URL every generated Application names.
      repoSecret = ''
        echo "applying the Argo CD repository credential"
        kubectl -n argocd create secret generic repo-infrastructure \
          --from-literal=type=git \
          --from-literal=url=${env.config.nixidy.target.repository} \
          --from-file=sshPrivateKey=${repoKey} \
          --dry-run=client -o yaml \
          | kubectl label --local -f - argocd.argoproj.io/secret-type=repository -o yaml \
          | kubectl apply --server-side --force-conflicts \
              --field-manager=shamrock-bootstrap -f -
      '';

      apply = pkgs.writeShellApplication {
        name = "kubernetes-bootstrap";
        runtimeInputs = [ pkgs.kubectl ];
        text = ''
          export KUBECONFIG=${cfg.facts.kubeconfigs}/super-admin.conf
          kubectl get --raw /readyz >/dev/null
          ${lib.concatMapStringsSep "\n" (app: ''
            echo "applying ${app.name}"
            dir=${env.environmentPackage}/${app.output.path}/
            kubectl apply --server-side --force-conflicts \
              --field-manager=shamrock-bootstrap -f "$dir"
            # CRDs this app brings must be served before a later app uses them.
            for crd in "$dir"CustomResourceDefinition-*.yaml; do
              if [ -e "$crd" ]; then
                kubectl wait --for=condition=Established --timeout=60s -f "$crd"
              fi
            done
          '') apps}
          ${lib.optionalString cfg.argocd.repoKey repoSecret}
        '';
      };
    in
    {
      options.shamrock.kubernetes.argocd.repoKey = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Give Argo CD the repository deploy key from sops (`argocd/repo-key` in the cluster's secrets file). Turn on once the key is there.";
      };

      config.sops.secrets."argocd/repo-key" = lib.mkIf cfg.argocd.repoKey {
        sopsFile = secrets + "/clusters/${cfg.cluster.name}.yaml";
      };

      config.systemd.services.kubernetes-bootstrap = {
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
