# Applies the cluster's bootstrap environment: every application in
# flake.nixidyEnvs.<system>.<cluster>-bootstrap, the k8s-bootstrap class of
# the cluster's aspect (../clusters.nix). Today that is RBAC, the Gateway API
# CRDs, Cilium, CoreDNS, Istio, Cilium's BGP resources, then Argo CD, in
# their `bootstrapWave` order.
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
# Nothing is pruned: an object dropped from the set stays in the cluster.
# Ones that must go are listed in `retired` below and deleted before each
# apply (kubectl delete --ignore-not-found, so a no-op once gone). An
# object whose immutable fields change (a ClusterRoleBinding's roleRef)
# is renamed and its old name retired, or the apply would fail forever.
#
# Then it writes the cluster's sops-backed Secrets
# (shamrock.kubernetes.bootstrapSecrets): Kubernetes Secrets built on the
# node straight from /run/secrets files, so a credential never enters the
# store, the rendered manifests, or the `manifests` branch. Each entry
# creates its namespace first if nothing else has, so a day-2 app's Secret
# can exist before Argo syncs the app. Today there are these:
#
#   argocd/repo-infrastructure       Argo CD's credential for this repository:
#                                    a read-only GitHub deploy key, kept
#                                    although the repository is public
#                                    (`argocd/repo-key` in the cluster's
#                                    secrets file)
#   argocd/argocd-secret             merges only: Argo CD's GitHub webhook
#                                    secret, into the `webhook.github.secret`
#                                    key the server reads
#                                    (`argocd/webhook-secret`; ../apps/argocd.nix).
#                                    argocd-server keeps its own signing key in
#                                    the same Secret, so this one must not own
#                                    `data`.
#   cert-manager/cloudflare-dns-token  cert-manager's DNS-01 token, the same
#                                    one the API certificate uses
#                                    (../apps/cert-manager.nix)
#   cloudflared/tunnel-token         the cluster's public-ingress tunnel token
#                                    (../apps/cloudflared.nix), off until it
#                                    is in sops, like Argo's key
#   nix-cache/attic-token-key        the key attic signs its tokens with
#                                    (../apps/nix-cache.nix)
#   keycloak/keycloak-edp-admin      Keycloak's bootstrap service-account
#                                    client, which edp-keycloak-operator
#                                    authenticates as
#   keycloak/keycloak-cloudflare-access  the Access OIDC client's secret
#                                    (both ../apps/keycloak.nix, off until
#                                    they are in sops)
#   grants/grants-discord            the grants service's Discord webhook
#                                    URL (../apps/grants.nix), off until it
#                                    is in sops
#   monitoring/alertmanager-discord  Alertmanager's Discord webhook URL
#                                    (../apps/alerting.nix), off until it is
#                                    in sops
#   monitoring/alertmanager-heartbeat  Alertmanager's dead-man's switch URL
#                                    (../apps/alerting.nix), off until it is
#                                    in sops and the heartbeat host is live
#
# Argo's key is off until it exists: turning it on before would fail every
# build's sops validation. To enable, as the operator:
#   ssh-keygen -t ed25519 -N "" -C argocd-<cluster> -f /tmp/argocd-<cluster>
#   add the .pub as a read-only deploy key on the GitHub repository (kept
#   although the repository is public; Argo targets git@github.com:...)
#   just secrets-edit clusters/<cluster>.yaml   (argocd: repo-key: |, the private key)
#   shred the files, and set shamrock.kubernetes.argocd.repoKey = true
#   (modules/aspects/hellebore-node.nix)
#
# Last, it annotates its own Node object (shamrock.kubernetes.nodeAnnotations):
# facts about the node that something in the cluster reads off it, such as
# Rook's network.rook.io/mon-ip (../apps/rook-ceph.nix). The kubelet
# registers the Node, so on a first boot this step can fail until it has;
# the retry covers that.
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

      # One sops-backed Secret: its namespace if missing, then the Secret,
      # server-side under the bootstrap field manager like everything else.
      # `create --dry-run` only renders the object; reading the files is
      # kubectl's job at run time, so the values stay out of the store. The
      # namespace is create-if-missing, not applied: an apply under this
      # unit's field manager would strip whatever else that manager set on a
      # Namespace a bootstrap app already declares (argocd).
      applySecret =
        key: secret:
        let
          inherit (secret) namespace name;
          args = lib.escapeShellArgs (
            lib.mapAttrsToList (k: v: "--from-literal=${k}=${v}") secret.literals
            ++ lib.mapAttrsToList (k: v: "--from-file=${k}=${v}") secret.files
          );
          # `kubectl label` refuses to run with no labels, so the stage is
          # left out entirely when there are none.
          labelStage =
            lib.optionalString (secret.labels != { })
              "| kubectl label --local -f - ${
                lib.escapeShellArgs (lib.mapAttrsToList (k: v: "${k}=${v}") secret.labels)
              } -o yaml";
        in
        ''
          echo "applying secret ${key}"
          kubectl get namespace ${namespace} >/dev/null 2>&1 \
            || kubectl create namespace ${namespace}
          kubectl -n ${namespace} create secret generic ${name} ${args} \
            --dry-run=client -o yaml ${labelStage} \
            | kubectl apply --server-side --force-conflicts \
                --field-manager=shamrock-bootstrap -f -
        '';

      # One key merged into a Secret something else writes as well. A JSON
      # merge patch merges object keys, so it adds its own and leaves the rest
      # of `data` alone; the apply above owns the whole `data` map (server-side
      # apply treats it as one atomic field), so using it here would delete the
      # other writer's keys. The patch goes in on stdin: a value in an argv is
      # readable by every user on the node through /proc.
      mergeSecret =
        secret:
        let
          inherit (secret) namespace name;
          # The key comes from this repo and the value is base64 (no quoting
          # characters), so the patch needs no escaping beyond the shell's.
          patch = k: encode: ''
            echo "merging ${k} into secret ${namespace}/${name}"
            printf '{"data":{"${k}":"%s"}}' "$(${encode})" \
              | kubectl -n ${namespace} patch secret ${name} --type=merge \
                  --patch-file=/dev/stdin
          '';
        in
        lib.concatStringsSep "\n" (
          (lib.mapAttrsToList (k: path: patch k "base64 -w0 < ${lib.escapeShellArg path}") secret.files)
          ++ (lib.mapAttrsToList (
            k: v: patch k "printf '%s' ${lib.escapeShellArg v} | base64 -w0"
          ) secret.literals)
        );

      # An entry either applies its own Secret or merges single keys into one
      # that is already there, per `merge`.
      secretStage = key: secret: if secret.merge then mergeSecret secret else applySecret key secret;

      # Objects the bootstrap set no longer has, as kind/name (cluster-scoped)
      # or namespace:kind/name. Kept until every cluster has had them deleted.
      retired = [
        # cluster-admin for the agents' standing kubeconfig, replaced by
        # shamrock-agents-read and time-bounded grants (../apps/rbac.nix),
        # 2026-12-16.
        "clusterrolebinding/shamrock-agents"
      ];
      deleteRetired = lib.concatMapStringsSep "
" (
        r:
        let
          ns = lib.splitString ":" r;
          namespaced = builtins.length ns == 2;
        in
        "kubectl delete --ignore-not-found ${lib.optionalString namespaced "-n ${lib.escapeShellArg (builtins.head ns)} "}${lib.escapeShellArg (lib.last ns)}"
      ) retired;

      annotations = lib.escapeShellArgs (lib.mapAttrsToList (k: v: "${k}=${v}") cfg.nodeAnnotations);

      apply = pkgs.writeShellApplication {
        name = "kubernetes-bootstrap";
        # coreutils for the merge patch's base64: the script must not depend on
        # the unit's ambient PATH to read a secret.
        runtimeInputs = [
          pkgs.coreutils
          pkgs.kubectl
        ];
        text = ''
          export KUBECONFIG=${cfg.facts.kubeconfigs}/super-admin.conf
          kubectl get --raw /readyz >/dev/null
          ${deleteRetired}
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
          ${lib.concatStringsSep "\n" (lib.mapAttrsToList secretStage cfg.bootstrapSecrets)}
          ${lib.optionalString (cfg.nodeAnnotations != { }) ''
            echo "annotating node ${config.networking.hostName}"
            kubectl annotate node ${config.networking.hostName} --overwrite ${annotations}
          ''}
        '';
      };
    in
    {
      options.shamrock.kubernetes.argocd.repoKey = lib.mkOption {
        type = lib.types.bool;
        default = false;
        description = "Give Argo CD the repository's read-only deploy key from sops (`argocd/repo-key` in the cluster's secrets file), kept although the repository is public (Argo targets `git@github.com:...`). Turn on once the key is there.";
      };

      options.shamrock.kubernetes.bootstrapSecrets = lib.mkOption {
        type = lib.types.attrsOf (
          lib.types.submodule (
            { name, ... }:
            let
              parts = lib.splitString "/" name;
            in
            {
              options = {
                namespace = lib.mkOption {
                  type = lib.types.str;
                  default = builtins.elemAt parts 0;
                  description = "The Secret's namespace; by default the part of the attribute name before the slash.";
                };
                name = lib.mkOption {
                  type = lib.types.str;
                  default = builtins.elemAt parts 1;
                  description = "The Secret's name; by default the part of the attribute name after the slash.";
                };
                files = lib.mkOption {
                  type = lib.types.attrsOf lib.types.str;
                  default = { };
                  description = "Data keys and the runtime file (a /run/secrets path, never a store path) each is read from.";
                };
                literals = lib.mkOption {
                  type = lib.types.attrsOf lib.types.str;
                  default = { };
                  description = "Data keys with values that are not secret, written as given.";
                };
                labels = lib.mkOption {
                  type = lib.types.attrsOf lib.types.str;
                  default = { };
                  description = "Labels on the Secret.";
                };
                merge = lib.mkOption {
                  type = lib.types.bool;
                  default = false;
                  description = ''
                    Merge `files` and `literals` into the Secret that is already
                    there, one key at a time with a JSON merge patch, instead of
                    applying the whole object. For a Secret something in the
                    cluster writes too: the apply owns the whole `data` map (a
                    server-side apply keeps it as one atomic field), so it would
                    delete whatever the other writer put in it. Requires the
                    Secret to exist, which it does once the app that declares it
                    has been applied (every application runs before any secret).
                  '';
                };
              };
            }
          )
        );
        default = { };
        description = ''
          Kubernetes Secrets the bootstrap unit builds from sops secrets on
          the node, keyed "<namespace>/<name>". Applied after the bootstrap
          applications, creating the namespace if it is missing.
        '';
      };

      options.shamrock.kubernetes.nodeAnnotations = lib.mkOption {
        type = lib.types.attrsOf lib.types.str;
        default = { };
        description = "Annotations the bootstrap unit keeps on this node's Node object.";
      };

      config.sops.secrets."argocd/repo-key" = lib.mkIf cfg.argocd.repoKey {
        sopsFile = secrets + "/clusters/${cfg.cluster.name}.yaml";
      };

      # The repository Secret Argo CD looks for (label secret-type=repository),
      # with the URL every generated Application names.
      config.shamrock.kubernetes.bootstrapSecrets."argocd/repo-infrastructure" =
        lib.mkIf cfg.argocd.repoKey
          {
            literals = {
              type = "git";
              url = env.config.nixidy.target.repository;
            };
            files.sshPrivateKey = config.sops.secrets."argocd/repo-key".path;
            labels."argocd.argoproj.io/secret-type" = "repository";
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
