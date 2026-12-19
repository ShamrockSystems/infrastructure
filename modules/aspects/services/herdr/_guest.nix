# The herdr coding-agent VM's own configuration, whatever runs it: the
# agent user and its lingering herdr-core, the toolchain and coding agents,
# git and gh as the Shamrock Agents GitHub App, the wg-herdr overlay to
# greennet, fleet SSH aliases with pinned host keys, the Kubernetes API
# forward, and the home directory (./_home.nix, ./_agents.nix).
#
# The platform is someone else's job: ../../../hosts/herdr/herdr.nix runs it
# as a KubeVirt VM on hellebore (secrets, home disk, network policy) and
# sets the options below. Until 2026-12 a MicroVM on dandelion0 ran it
# instead; keeping this part platform-free made that move a platform swap.
#
# Contract with the platform:
#   - secrets are files directly in /run/secrets: llm-api-key,
#     ssh-agent-key (0400 shamrock),
#     wg-herdr-private-key and wg-herdr-preshared-key (readable by
#     systemd-network), kubeconfig-<cluster> (shamrock);
#   - /home/shamrock is persistent, and ~/work holds the checkouts;
#   - networking reaches the internet, greennet's transit address (DNS,
#     NTP, wg-herdr) and the LLM gateway, and nothing else private.
{
  inputs,
  ipam,
  keys,
  # KubeVirt VMs (den hosts with a `kubevirt` attr), reached by name
  # through `virtctl port-forward` with HostKeyAlias=<name>.
  kubevirtHosts ? [ ],
}:
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.shamrock.herdr;
  wg = ipam.agentOverlay;
  wgPeer = wg.peers.herdr;
  internetHosts = ipam.networks.shamrock-internet.statics;
  nutNodes = ipam.networks.shamrock-power.peers ++ ipam.networks.shamrock-power.members;
  # Kubernetes clusters the agents get an admin kubeconfig for, created on
  # hawthorn with `just k8s agent-kubeconfig <cluster>`. Reached through an
  # ssh forward via greennet's agent-jump (agent-access.nix allows exactly
  # these targets).
  k8sClusters = builtins.attrValues ipam.kubernetes.clusters;
  # Every forward binds the same 127.0.0.1:6443 (the kubeconfigs are minted
  # with that server), so only one cluster can be kubectl's default: the
  # first by name, held open by the `k8s-api-forward` user unit.
  k8sDefaultCluster = builtins.head k8sClusters;
  # Current herdr-core and coding agents (OSC 7501 for herdr's status
  # sidebar) come from nixpkgs-unstable, whatever pkgs the platform passes.
  unstable = import inputs.nixpkgs-unstable {
    inherit (pkgs.stdenv.hostPlatform) system;
    config.allowUnfree = true;
  };
  home = "/home/${cfg.home.user}";

  # Managed SSH client aliases for the fleet, included from ~/.ssh/config.
  # Plain hostnames (`greennet`, `dandelion0`, `hellebore*`, `nut-*`) use
  # Tier 0 read-only `agent-ro`; `<host>-ops` aliases use Tier 2
  # short-lived SSH CA certificates: `herdr-grant ssh <host>` (approved by
  # the operator), or pushed by `just agent-grant <host> [ttl]`.
  jumpTargets = internetHosts ++ nutNodes;

  # The cloud VMs (ipam.cloud: name -> public address), reached directly
  # over the internet rather than through greennet.
  cloudHosts = lib.mapAttrsToList (hostname: ipAddress: { inherit hostname ipAddress; }) ipam.cloud;
  mkDirectConf = t: ''
    Host ${t.hostname}
      HostName ${t.ipAddress}
      User agent-ro
      IdentityFile /run/secrets/ssh-agent-key
      IdentitiesOnly yes
      StrictHostKeyChecking yes

    Host ${t.hostname}-ops
      HostName ${t.ipAddress}
      User shamrock
      IdentityFile /run/secrets/ssh-agent-key
      CertificateFile ~/.ssh/certs/${t.hostname}-cert.pub
      IdentitiesOnly yes
      StrictHostKeyChecking yes
  '';

  mkJumpTargetConf = t: ''
    Host ${t.hostname}
      HostName ${t.ipAddress}
      User agent-ro
      ProxyJump agent-jump-greennet
      IdentityFile /run/secrets/ssh-agent-key
      IdentitiesOnly yes
      StrictHostKeyChecking yes

    Host ${t.hostname}-ops
      HostName ${t.ipAddress}
      User shamrock
      ProxyJump agent-jump-greennet
      IdentityFile /run/secrets/ssh-agent-key
      CertificateFile ~/.ssh/certs/${t.hostname}-cert.pub
      IdentitiesOnly yes
      StrictHostKeyChecking yes
  '';

  mkK8sForward = name: target: ''
    Host ${name}
      HostName ${wg.greennet}
      User agent-jump
      IdentityFile /run/secrets/ssh-agent-key
      IdentitiesOnly yes
      StrictHostKeyChecking yes
      SessionType none
      ExitOnForwardFailure yes
      LocalForward 127.0.0.1:6443 ${target}
  '';
  mkK8sForwardConf =
    c:
    lib.concatStringsSep "\n" (
      [ (mkK8sForward "k8s-${c.name}" "${c.api.clusterIp}:443") ]
      ++ map (
        n:
        mkK8sForward "k8s-${c.name}-${n}" "${
          (ipam.staticByName ipam.networks.${c.networks.service} n).ipAddress
        }:${toString c.api.port}"
      ) c.nodes
    );

  herdrSshAgentsConf = pkgs.writeText "herdr-agents.conf" ''
    # Managed by the infrastructure flake (services/herdr/_guest.nix) -- overwritten on VM boot.
    # Put custom SSH entries in ~/.ssh/config outside this include.

    Host agent-jump-greennet
      HostName ${wg.greennet}
      User agent-jump
      IdentityFile /run/secrets/ssh-agent-key
      IdentitiesOnly yes
      StrictHostKeyChecking yes

    Host greennet
      HostName ${wg.greennet}
      User agent-ro
      IdentityFile /run/secrets/ssh-agent-key
      IdentitiesOnly yes
      StrictHostKeyChecking yes

    Host greennet-ops
      HostName ${wg.greennet}
      User shamrock
      IdentityFile /run/secrets/ssh-agent-key
      CertificateFile ~/.ssh/certs/greennet-cert.pub
      IdentitiesOnly yes
      StrictHostKeyChecking yes

    ${lib.concatMapStringsSep "\n" mkJumpTargetConf jumpTargets}

    # Cloud VMs: direct, over the internet.
    ${lib.concatMapStringsSep "\n" mkDirectConf cloudHosts}

    # Kubernetes API forwards: `ssh -f k8s-<cluster>` holds
    # 127.0.0.1:<port> open to the cluster's API (its announced
    # ClusterIP); `k8s-<cluster>-<node>` goes to one node's API server
    # directly, for before Cilium announces the ClusterIP.
    ${lib.concatMapStringsSep "\n" mkK8sForwardConf k8sClusters}
  '';

  # ── GitHub App identity ──────────────────────────────────
  #
  # Prints an installation token for the Shamrock Agents app
  # (shamrock.herdr.githubApp). Installation tokens last an hour; one is
  # cached per user in the runtime dir (tmpfs, 0700) and replaced once it
  # has under 15 minutes left, so a long push or `gh` session never starts
  # on a token about to expire. flock keeps parallel agents from minting
  # one each.
  #
  # Where the token comes from (since 2026-12-10, B2 of the OpenBao work):
  # with shamrock.herdr.githubTokens set, from OpenBao, which holds the
  # app's key (modules/kubernetes/apps/openbao-github.nix):
  #   the guest's Keycloak workload token --client_credentials--> Keycloak
  #   access token (aud openbao) --> auth/keycloak/login role herdr -->
  #   github/token/herdr, a permission set the caller can't widen.
  # The OpenBao token is never revoked: the GitHub token is a lease of it
  # and would be revoked at GitHub with it; it expires 5 minutes after the
  # GitHub token. Secrets stay out of argv (curl reads the assertion from
  # its file, jq takes the JWT from the environment, the OpenBao token goes
  # in a 0600 header file).
  # There is no other path: the guest holds no app key. It did until
  # 2026-12-15 (minted locally with gh-token, which replaced the operator's
  # own `gh auth login`, a PAT with repo, workflow, gist and read:org
  # scopes, on 2026-12-04); the key was rotated once it lived in OpenBao.
  # The agent user needs the platform's token-reading group in its session
  # (herdr.nix): processes started before it joined can't log in.
  tokens = cfg.githubTokens;
  herdrGhToken = pkgs.writeShellApplication {
    name = "herdr-gh-token";
    runtimeInputs = [
      pkgs.jq
      pkgs.curl
      pkgs.util-linux
      pkgs.coreutils
    ];
    text = ''
      dir="''${XDG_RUNTIME_DIR:-/tmp/herdr-gh-token-$(id -u)}"
      [ -d "$dir" ] || mkdir -m 0700 "$dir"
      cache="$dir/herdr-gh-token.json"
      exec 9>"$cache.lock"
      flock 9
      if [ -s "$cache" ] \
        && jq -e --argjson now "$(date +%s)" \
          '(.expires_at | fromdateiso8601) - $now > 900' "$cache" >/dev/null 2>&1; then
        jq -r .token "$cache"
        exit 0
      fi
      umask 077

      if [ ! -r ${lib.escapeShellArg tokens.keycloakTokenPath} ]; then
        echo "herdr-gh-token: can't read ${tokens.keycloakTokenPath}; this session predates joining its group (id -nG), so log in again" >&2
        exit 1
      fi
      JWT="$(curl -fsS --max-time 20 ${lib.escapeShellArg tokens.keycloakTokenUrl} \
        --data-urlencode grant_type=client_credentials \
        --data-urlencode client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer \
        --data-urlencode client_assertion@${lib.escapeShellArg tokens.keycloakTokenPath} \
        | jq -er .access_token)" || { echo "herdr-gh-token: no access token from Keycloak" >&2; exit 1; }
      export JWT
      bao="$(jq -n '{role: "${tokens.role}", jwt: env.JWT}' \
        | curl -fsS --max-time 20 -X POST --data @- ${tokens.openbaoUrl}/v1/auth/keycloak/login \
        | jq -er .auth.client_token)" || { echo "herdr-gh-token: no OpenBao login" >&2; exit 1; }
      unset JWT
      hdr="$dir/openbao.hdr"
      printf 'X-Vault-Token: %s\n' "$bao" >"$hdr"
      unset bao
      if ! curl -fsS --max-time 30 -H @"$hdr" ${tokens.openbaoUrl}/v1/github/token/${tokens.permissionSet} \
          | jq -e '{token: .data.token, expires_at: .data.expires_at}' >"$cache.new"; then
        rm -f "$hdr" "$cache.new"
        echo "herdr-gh-token: OpenBao minted no GitHub token" >&2
        exit 1
      fi
      rm -f "$hdr"
      mv "$cache.new" "$cache"
      jq -r .token "$cache"
    '';
  };

  # Read-only metrics and logs for the agents (INFRA-17): mint the guest's
  # Keycloak workload token (client_credentials, with the `monitoring`
  # audience mapper from modules/kubernetes/apps/victoria-metrics.nix) and
  # query VMAuth `query` there. The route map there is read-only and its
  # claim checks require `aud` monitoring, `azp` herdr and the realm issuer;
  # the helper also refuses paths outside those routes before sending. The
  # token goes to curl on stdin, never argv; no Grafana or cluster-admin.
  herdrMonitoring = pkgs.writeShellApplication {
    name = "herdr-monitoring";
    runtimeInputs = [
      pkgs.curl
      pkgs.jq
      pkgs.coreutils
    ];
    text = ''
      api=${lib.escapeShellArg cfg.monitoringQueryUrl}
      token_url=${lib.escapeShellArg tokens.keycloakTokenUrl}
      token_path=${lib.escapeShellArg tokens.keycloakTokenPath}

      usage() {
        cat >&2 <<'USAGE'
      usage: herdr-monitoring metrics <promql> [<time>]
             herdr-monitoring range <promql> <start> <end> <step>
             herdr-monitoring series <match[]>
             herdr-monitoring labels
             herdr-monitoring logs <logsql> [<start> <end>]
             herdr-monitoring get <path> [key=value ...]
      Read-only metrics (PromQL/MetricsQL) through /api/v1/query*,
      /api/v1/series and /api/v1/labels (VMSingle), and logs (LogsQL) through
      /select/logsql/* (VictoriaLogs), with herdr's Keycloak access token
      (audience monitoring) at the read-only VMAuth.
      USAGE
      }
      die() { echo "herdr-monitoring: $*" >&2; exit 1; }

      [ $# -ge 1 ] || { usage; exit 2; }
      case "$1" in
        -h|--help|help) usage; exit 0 ;;
      esac
      path=""
      args=()
      case "$1" in
        metrics)
          [ $# -ge 2 ] || { usage; exit 2; }
          path=/api/v1/query
          args=(-G --data-urlencode "query=$2")
          [ $# -lt 3 ] || args+=(--data-urlencode "time=$3")
          ;;
        range)
          [ $# -eq 5 ] || { usage; exit 2; }
          path=/api/v1/query_range
          args=(-G --data-urlencode "query=$2" --data-urlencode "start=$3" --data-urlencode "end=$4" --data-urlencode "step=$5")
          ;;
        series)
          [ $# -eq 2 ] || { usage; exit 2; }
          path=/api/v1/series
          args=(-G --data-urlencode "match[]=$2")
          ;;
        labels)
          [ $# -eq 1 ] || { usage; exit 2; }
          path=/api/v1/labels
          ;;
        logs)
          [ $# -ge 2 ] || { usage; exit 2; }
          path=/select/logsql/query
          args=(-G --data-urlencode "query=$2")
          [ $# -lt 3 ] || args+=(--data-urlencode "start=$3")
          [ $# -lt 4 ] || args+=(--data-urlencode "end=$4")
          ;;
        get)
          [ $# -ge 2 ] || { usage; exit 2; }
          path=$2
          shift 2
          args=(-G)
          for kv in "$@"; do args+=(--data-urlencode "$kv"); done
          ;;
        *) usage; exit 2 ;;
      esac
      case "$path" in
        /api/v1/query*|/api/v1/series|/api/v1/labels|/select/logsql/*) ;;
        *) die "not a read-only metrics/logs path: $path" ;;
      esac

      [ -r "$token_path" ] || die "can't read $token_path; this session predates joining its group (id -nG), so log in again"
      JWT="$(curl -fsS --max-time 20 "$token_url" \
        --data-urlencode grant_type=client_credentials \
        --data-urlencode client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer \
        --data-urlencode "client_assertion@$token_path" \
        | jq -er .access_token)" || die "no access token from Keycloak"
      out="$(printf 'Authorization: Bearer %s\n' "$JWT" \
        | curl -sS --max-time 60 -H @- -w '\n%{http_code}' "''${args[@]}" "$api$path")" \
        || die "can't reach $api"
      code="$(tail -n1 <<<"$out")"
      body="$(sed '$d' <<<"$out")"
      [ "$code" = 200 ] || die "VMAuth returned $code: $body"
      printf '%s\n' "$body"
    '';
  };
  # ── Elevated access, approved by the operator ─────────────
  #
  # herdr-grant asks the grants service (modules/kubernetes/apps/grants.nix)
  # for a Tier 2 SSH certificate or a cluster-admin token, prints the link
  # the operator approves it at, waits, and installs what comes back where
  # the `<host>-ops` aliases and KUBECONFIG already look. It authenticates
  # with the guest's Keycloak access token (aud grants), the same exchange
  # as herdr-gh-token; nothing it holds can approve or sign.
  herdrGrant = pkgs.writeShellApplication {
    name = "herdr-grant";
    runtimeInputs = [
      pkgs.jq
      pkgs.curl
      pkgs.coreutils
      pkgs.gnused
      pkgs.kubectl
    ];
    text = ''
      api=${lib.escapeShellArg cfg.grantsUrl}
      usage() {
        cat >&2 <<'USAGE'
      usage: herdr-grant ssh <host> --reason "<why>" [--ttl 30m] [--no-wait]
             herdr-grant k8s [<cluster>] --reason "<why>" [--ttl 30m] [--no-wait]
             herdr-grant wait <id>      wait for the approval and install it
             herdr-grant status <id>    show a request (installs it if approved)
      Prints a link for the operator to approve at, then (unless --no-wait)
      waits up to 30 minutes and installs the grant:
        ssh: ~/.ssh/certs/<host>-cert.pub, used by `ssh <host>-ops`
        k8s: ~/.kube/<cluster>-admin.yaml, context shamrock-agents-admin@<cluster>
      TTL: 1m..12h for ssh, 10m..12h for k8s; the operator may shorten it.
      USAGE
        exit 2
      }
      die() { echo "herdr-grant: $*" >&2; exit 1; }

      token_at=0
      JWT=""
      token() {
        if [ $(( $(date +%s) - token_at )) -gt 200 ]; then
          [ -r ${lib.escapeShellArg tokens.keycloakTokenPath} ] \
            || die "can't read ${tokens.keycloakTokenPath}; this session predates joining its group (id -nG), so log in again"
          JWT="$(curl -fsS --max-time 20 ${lib.escapeShellArg tokens.keycloakTokenUrl} \
            --data-urlencode grant_type=client_credentials \
            --data-urlencode client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer \
            --data-urlencode client_assertion@${lib.escapeShellArg tokens.keycloakTokenPath} \
            | jq -er .access_token)" || die "no access token from Keycloak"
          token_at=$(date +%s)
        fi
      }
      # Sets $body and $code. The token reaches curl on stdin, never argv.
      call() {
        local method=$1 path=$2 data=''${3:-} out
        token
        local args=(-sS --max-time 20 -X "$method" -H @- -w '\n%{http_code}')
        [ -z "$data" ] || args+=(-H 'Content-Type: application/json' --data "$data")
        out="$(printf 'Authorization: Bearer %s\n' "$JWT" | curl "''${args[@]}" "$api$path")" \
          || die "can't reach $api"
        body="$(sed '$d' <<<"$out")"
        code="$(tail -n1 <<<"$out")"
      }
      errmsg() { jq -r '.error // .' <<<"$body" 2>/dev/null || echo "$body"; }

      install_grant() {
        local kind target cred until
        kind="$(jq -r .kind <<<"$body")"
        target="$(jq -r .target <<<"$body")"
        until="$(jq -r .valid_until <<<"$body")"
        cred="$(jq -r .credential <<<"$body")"
        umask 077
        case "$kind" in
          ssh)
            mkdir -p ~/.ssh/certs
            printf '%s\n' "$cred" >~/.ssh/certs/"$target"-cert.pub.new
            chmod 644 ~/.ssh/certs/"$target"-cert.pub.new
            mv ~/.ssh/certs/"$target"-cert.pub.new ~/.ssh/certs/"$target"-cert.pub
            echo "granted: ssh $target-ops until $until"
            ;;
          k8s)
            local standing="/run/secrets/kubeconfig-$target" out
            [ -r "$standing" ] || die "no standing kubeconfig $standing to take the cluster from"
            out=~/.kube/"$target"-admin.yaml
            mkdir -p ~/.kube
            # The standing kubeconfig's cluster (server, CA), this token.
            # JSON, which is YAML too.
            kubectl --kubeconfig "$standing" config view --raw -o json \
              | CRED="$cred" jq --arg c "$target" '{
                  apiVersion: "v1", kind: "Config",
                  clusters: [.clusters[] | select(.name == $c)],
                  users: [{name: "shamrock-agents-admin", user: {token: env.CRED}}],
                  contexts: [{name: ("shamrock-agents-admin@" + $c), context: {cluster: $c, user: "shamrock-agents-admin"}}],
                  "current-context": ("shamrock-agents-admin@" + $c)
                }' >"$out.new"
            mv "$out.new" "$out"
            echo "granted: kubectl --context shamrock-agents-admin@$target until $until"
            ;;
          *) die "unknown kind $kind" ;;
        esac
      }
      has_cred() { jq -e '(.credential // "") | length > 0' <<<"$body" >/dev/null; }

      wait_for() {
        local id=$1 deadline status
        deadline=$(( $(date +%s) + 1800 ))
        while :; do
          call GET "/v1/requests/$id"
          [ "$code" = 200 ] || die "status $code: $(errmsg)"
          status="$(jq -r .status <<<"$body")"
          case "$status" in
            pending|signing) ;;
            delivered)
              has_cred || die "request $id was already collected"
              install_grant
              return 0
              ;;
            *) die "request $id is $status" ;;
          esac
          [ "$(date +%s)" -lt "$deadline" ] \
            || die "not approved within 30 minutes; run \`herdr-grant wait $id\` to keep waiting"
          sleep 5
        done
      }

      [ $# -ge 1 ] || usage
      cmd=$1
      shift
      case "$cmd" in
        ssh|k8s)
          target=""
          [ "$cmd" = ssh ] || target=${lib.escapeShellArg k8sDefaultCluster.name}
          ttl=30m
          reason=""
          wait=1
          while [ $# -gt 0 ]; do
            case "$1" in
              --ttl) ttl=''${2:?}; shift 2 ;;
              --reason) reason=''${2:?}; shift 2 ;;
              --no-wait) wait=0; shift ;;
              -*) usage ;;
              *) target=$1; shift ;;
            esac
          done
          [ -n "$target" ] && [ -n "$reason" ] || usage
          req="$(jq -nc --arg k "$cmd" --arg t "$target" --arg ttl "$ttl" --arg r "$reason" \
            '{kind: $k, target: $t, ttl: $ttl, reason: $r}')"
          call POST /v1/requests "$req"
          [ "$code" = 201 ] || die "refused ($code): $(errmsg)"
          id="$(jq -r .id <<<"$body")"
          echo "approve at: $(jq -r .url <<<"$body")"
          echo "request id: $id (pending until $(jq -r .pending_until <<<"$body"))"
          [ "$wait" = 1 ] || exit 0
          wait_for "$id"
          ;;
        wait)
          [ $# -eq 1 ] || usage
          wait_for "$1"
          ;;
        status)
          [ $# -eq 1 ] || usage
          call GET "/v1/requests/$1"
          [ "$code" = 200 ] || die "status $code: $(errmsg)"
          jq 'del(.credential)' <<<"$body"
          if has_cred; then install_grant; fi
          ;;
        *) usage ;;
      esac
    '';
  };

  # git's credential helper protocol: answer `get` with the app
  # token (an installation token authenticates as user
  # x-access-token), ignore `store` and `erase`.
  herdrGitCredential = pkgs.writeShellApplication {
    name = "herdr-git-credential";
    text = ''
      [ "''${1:-}" = get ] || exit 0
      cat >/dev/null
      # Assigned first, so a failed mint fails the helper (errexit)
      # instead of answering with an empty password.
      token="$(${herdrGhToken}/bin/herdr-gh-token)"
      printf 'username=x-access-token\npassword=%s\n' "$token"
    '';
  };
  # `gh stack`, the official GitHub CLI extension for stacked PRs, pinned
  # to github/gh-stack v0.3.0 instead of the imperative
  # `gh extension install` from the INFRA-141 pilot (2026-12-17). gh looks
  # for extensions under ~/.local/share/gh/extensions, so herdr-seed-config
  # seeds this directory there for both interactive sessions and
  # herdr-runner (both call gh through herdrGh).
  ghStack = pkgs.buildGoModule (finalAttrs: {
    pname = "gh-stack";
    version = "0.3.0";
    src = pkgs.fetchFromGitHub {
      owner = "github";
      repo = "gh-stack";
      # The v0.3.0 tag's commit, pinned so a moved tag cannot change the source.
      rev = "2a49e6751238633db504655d8a8eba3e433e827d";
      hash = "sha256-dENuxVuz68Y7P8WW5C7pzVbfJRxGMGIKQ2AnWrTacOs=";
    };
    vendorHash = "sha256-y+eTfmZTdSkHh943o/XtFrrMWv/lxvWekKUp/JKb0h4=";
    env.CGO_ENABLED = "0";
    ldflags = [
      "-s"
      "-w"
      "-X=github.com/github/gh-stack/cmd.Version=${finalAttrs.version}"
    ];
    # Upstream runs its tests through scripts/test (isolated processes and
    # race), not plain `go test`, which fails in the sandbox.
    doCheck = false;
    meta.mainProgram = "gh-stack";
  });
  # What gh expects inside ~/.local/share/gh/extensions/gh-stack: a symlink
  # keeps the seeded home copy a link to the store, not a 20 MB rewrite.
  ghStackExtension = pkgs.runCommand "gh-stack-extension" { } ''
    mkdir -p $out
    ln -s ${ghStack}/bin/gh-stack $out/gh-stack
  '';

  # gh with the app token in GH_TOKEN, which gh prefers over any
  # stored login. No fallback to a stored login: if the token
  # can't be minted, gh fails rather than quietly acting as
  # someone else. An explicit GH_TOKEN is left alone.
  herdrGh = pkgs.writeShellScriptBin "gh" ''
    if [ -z "''${GH_TOKEN:-}" ]; then
      GH_TOKEN="$(${herdrGhToken}/bin/herdr-gh-token)" || exit 1
      export GH_TOKEN
    fi
    # Nix owns gh-stack's version; there is no `gh extension upgrade` for
    # a store-managed extension, so silence its own release check.
    export GH_STACK_NO_UPDATE_NOTIFIER=1
    exec ${pkgs.gh}/bin/gh "$@"
  '';

  projectsCli = import ../../../kubernetes/apps/_projects/package.nix {
    inherit pkgs;
    withFrontend = false;
  };
  projectMcp = pkgs.writeShellApplication {
    name = "project-mcp";
    text = ''
      export PROJECTS_API_URL="''${PROJECTS_API_URL:-${
        lib.escapeShellArg (if cfg.projectsUrl != null then cfg.projectsUrl else "")
      }}"
      export PROJECTS_KEYCLOAK_TOKEN_URL="''${PROJECTS_KEYCLOAK_TOKEN_URL:-${lib.escapeShellArg tokens.keycloakTokenUrl}}"
      export PROJECTS_KEYCLOAK_TOKEN_PATH="''${PROJECTS_KEYCLOAK_TOKEN_PATH:-${lib.escapeShellArg tokens.keycloakTokenPath}}"
      # No arguments: the stdio MCP server the agents' configs start. With
      # one, a shell fallback for a session whose harness can't reach the
      # MCP tools (the runner's task prompt and nudges point at it):
      #   project-mcp call <tool> '<json arguments>'   (or - for stdin)
      #   project-mcp finish --outcome <o> [--pr-url <u>] < summary.md
      case "''${1:-}" in
        "") exec ${lib.getExe projectsCli} mcp-stdio ;;
        call) shift; exec ${lib.getExe projectsCli} mcp-call "$@" ;;
        finish) shift; exec ${lib.getExe projectsCli} finish-run "$@" ;;
        *)
          echo "usage: project-mcp [call <tool> [json|-] | finish --outcome <o> [--pr-url <u>] [--summary <s>]]" >&2
          exit 2
          ;;
      esac
    '';
  };

  # Fleet host keys (keys/default.nix), pinned so SSH from herdr checks them
  # instead of trusting whatever answers first (`accept-new`, until
  # 2026-12-05). Matched by the address ssh connects to, and by name.
  knownHosts = {
    greennet = {
      hostNames = [
        "greennet"
        wg.greennet
      ];
      publicKey = keys.hostKeys.greennet;
    };
  }
  // lib.listToAttrs (
    map (t: {
      name = t.hostname;
      value = {
        hostNames = [
          t.hostname
          t.ipAddress
        ];
        publicKey = keys.hostKeys.${t.hostname};
      };
    }) (jumpTargets ++ cloudHosts)
  )
  // lib.genAttrs kubevirtHosts (name: {
    hostNames = [ name ];
    publicKey = keys.hostKeys.${name};
  });
in
{
  imports = [
    ./_home.nix
    (import ./_agents.nix { inherit ipam; })
  ];

  options.shamrock.herdr = {
    llmBaseUrl = lib.mkOption {
      type = lib.types.str;
      description = "OpenAI-compatible base URL of the LiteLLM gateway, as reached from this platform.";
    };
    whereAmI = lib.mkOption {
      type = lib.types.str;
      description = "Where herdr runs, completing \"You are running inside …\" in the agents' guide.";
    };
    isolation = lib.mkOption {
      type = lib.types.str;
      description = "One sentence on what stops herdr reaching private networks directly, for the agents' guide.";
    };
    # The "Shamrock Agents" GitHub App, which git and gh act as (see
    # `herdr-gh-token`). Created by the operator on 2026-12-04 and installed
    # on ShamrockSystems/infrastructure only, with contents, pull requests
    # and issues (write), repository Webhooks read/write (granted by the
    # operator on 2026-12-17 for failed webhook delivery recovery) and
    # metadata (read). Deliberately without checks, statuses, workflows or
    # administration: agents must not be able to report CI results, edit
    # Actions workflows, or change repository settings. Its private key is in
    # OpenBao only (githubTokens). None of these ids is secret.
    githubTokens = lib.mkOption {
      description = ''
        Where herdr-gh-token gets the app's installation tokens: OpenBao's
        GitHub engine, logging in with the guest's Keycloak workload token.
      '';
      type = (
        lib.types.submodule {
          options = {
            openbaoUrl = lib.mkOption {
              type = lib.types.str;
              description = "OpenBao's address, https://...";
            };
            keycloakTokenUrl = lib.mkOption {
              type = lib.types.str;
              description = "Keycloak's token endpoint, for the client_credentials exchange.";
            };
            keycloakTokenPath = lib.mkOption {
              type = lib.types.str;
              description = "The guest's Keycloak workload-identity token (the client assertion), readable by the agent user.";
            };
            role = lib.mkOption {
              type = lib.types.str;
              default = "herdr";
              description = "OpenBao's keycloak login role.";
            };
            permissionSet = lib.mkOption {
              type = lib.types.str;
              default = "herdr";
              description = "The GitHub engine's permission set (github/token/<set>).";
            };
          };
        }
      );
    };
    grantsUrl = lib.mkOption {
      type = lib.types.str;
      description = "The grants service's agent API (modules/kubernetes/apps/grants.nix), for herdr-grant.";
    };
    projectsUrl = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "In-cluster API URL for the Shamrock Projects control plane (modules/kubernetes/apps/projects.nix).";
    };
    monitoringQueryUrl = lib.mkOption {
      type = lib.types.str;
      description = "In-cluster URL for the read-only agent VMAuth `query` (modules/kubernetes/apps/victoria-metrics.nix), for herdr-monitoring.";
    };
    githubApp = lib.mkOption {
      type = lib.types.attrsOf lib.types.str;
      description = "The GitHub App git and gh act as: id, installationId, botUserId, slug.";
      default = {
        id = "6068588";
        installationId = "189245581";
        # The app's bot user, for the noreply address that links commits to it.
        botUserId = "365081080";
        slug = "shamrock-agents";
      };
    };
  };

  config = {
    # Point-to-point WireGuard overlay to greennet. Declared as plain
    # networkd units (same pattern as slzb-mr3u / nut-node) so a
    # missing secret never prevents eth0 from coming up.
    systemd.network.netdevs."40-${wg.interface}" = {
      netdevConfig = {
        Name = wg.interface;
        Kind = "wireguard";
      };
      wireguardConfig = {
        PrivateKeyFile = "/run/secrets/wg-herdr-private-key";
        RouteTable = "main";
      };
      wireguardPeers = [
        {
          PublicKey = wg.greennetPublicKey;
          PresharedKeyFile = "/run/secrets/wg-herdr-preshared-key";
          Endpoint = "${ipam.transit.greennet}:${toString wg.listenPort}";
          AllowedIPs = [ "${wg.greennet}/32" ];
          PersistentKeepalive = 25;
        }
      ];
    };

    systemd.network.networks."40-${wg.interface}" = {
      matchConfig.Name = wg.interface;
      address = [ "${wgPeer.ipAddress}/32" ];
      linkConfig.RequiredForOnline = "no";
    };

    time.timeZone = "America/New_York";
    i18n.defaultLocale = "en_US.UTF-8";

    # POSIX bash login shell: herdr-core's SSH transport invokes
    # `sh -c '...'` expecting zero stdout/stderr noise on login, and
    # coding agents expect POSIX sh/bash for tool execution.
    # `linger = true` keeps `herdr-core` and all agent PTYs alive
    # after SSH disconnects and laptop sleep/shutdown.
    users.users.shamrock = {
      uid = 1000;
      isNormalUser = true;
      group = "users";
      extraGroups = [ "wheel" ];
      linger = true;
      openssh.authorizedKeys.keys = [
        keys.shamrock
        keys.herdrMobilePixel10
      ];
    };

    security.sudo.wheelNeedsPassword = false;

    # ── Kubernetes API forward ──────────────────────────────────
    #
    # kubectl's default kubeconfig talks to 127.0.0.1:6443, which is
    # only open while an `ssh k8s-<cluster>` forward runs. Holding
    # it from a lingering user unit makes kubectl work with no
    # setup, and lets agents stop it without sudo when they need
    # the port for a per-node forward (`k8s-<cluster>-<node>`).
    # It reads the managed alias file from the store rather than
    # ~/.ssh/config, so it does not race herdr-seed-config at boot.
    # Keepalives notice a dead path (greennet reboot, wg-herdr
    # rekey) within ~45 s; Restart reconnects, never giving up, and
    # ExitOnForwardFailure makes it retry while a manual forward
    # holds the port.
    systemd.user.services.k8s-api-forward = {
      description = "Kubernetes API forward to ${k8sDefaultCluster.name} on 127.0.0.1:6443";
      wantedBy = [ "default.target" ];
      unitConfig.StartLimitIntervalSec = 0;
      serviceConfig = {
        ExecStart = lib.escapeShellArgs [
          "${pkgs.openssh}/bin/ssh"
          "-F"
          "${herdrSshAgentsConf}"
          "-N"
          "-o"
          "BatchMode=yes"
          "-o"
          "ServerAliveInterval=15"
          "-o"
          "ServerAliveCountMax=3"
          "k8s-${k8sDefaultCluster.name}"
        ];
        Restart = "always";
        RestartSec = "10s";
      };
    };

    systemd.user.services.herdr-runner = lib.mkIf (cfg.projectsUrl != null) {
      description = "Shamrock Projects herdr session runner (GPU lane & steering daemon)";
      wantedBy = [ "default.target" ];
      unitConfig.StartLimitIntervalSec = 0;
      path = [
        unstable.herdr-core
        unstable.pi-coding-agent
        unstable.claude-code
        unstable.antigravity-cli
        unstable.opencode
        pkgs.git
        herdrGh
        pkgs.bash
        pkgs.coreutils
      ];
      environment = {
        PROJECTS_API_URL = cfg.projectsUrl;
        PROJECTS_KEYCLOAK_TOKEN_URL = tokens.keycloakTokenUrl;
        PROJECTS_KEYCLOAK_TOKEN_PATH = tokens.keycloakTokenPath;
        # Each run works in its own worktree or scratch directory under
        # here (internal/workspace), never in a checkout under ~/work.
        PROJECTS_WORKSPACE_ROOT = "${home}/work/.projects";
        # Concurrent cloud-backend runs (go:, pi:, claude, agy). The
        # runner's built-in default of 3 held a normal burst of 8
        # dispatched runs in `queued`; 8 lets them all launch at once
        # (INFRA-65). The local lanes keep their defaults of 1: Strata and
        # the P4000 each serve one model request at a time.
        PROJECTS_LANE_CLOUD_MAX = "8";
        # Failed GitHub webhook delivery recovery (INFRA-93): every 5m the
        # runner scans the repository webhook's deliveries and executes the
        # redeliveries Projects schedules, through gh as the app. On by
        # default; "off" disables the loop. Projects owns retry state and
        # policy and the reconciler never reads the webhook secret.
        PROJECTS_WEBHOOK_RECOVERY = "on";
        PROJECTS_WEBHOOK_RECOVERY_INTERVAL = "5m";
      };
      serviceConfig = {
        ExecStart = "${lib.getExe projectsCli} runner";
        Restart = "always";
        RestartSec = "10s";
      };
    };

    # ── Nix & dynamic binary compatibility inside the VM ────────
    nix = {
      settings = {
        # nix-ninja, used to build LLVM one compilation unit at a time,
        # turns each object into a content-addressed dynamic derivation, so
        # the daemon has to accept those features. mkForce, not the mkDefault
        # this used to be: ../../base.nix sets the same option fleet-wide as
        # a plain string, which silently won (herdr reported only
        # "nix-command flakes").
        experimental-features = lib.mkForce [
          "nix-command"
          "flakes"
          "dynamic-derivations"
          "ca-derivations"
          "recursive-nix"
        ];
        # Append the store capability nix-ninja builds each object through
        # to whatever the platform already advertises. The builder RPC is a
        # system feature, not an experimental one: without it the daemon
        # rejects every per-object derivation with "missing system features".
        system-features = lib.mkAfter [ "builder-rpc-v0" ];
        trusted-users = [
          "root"
          "@wheel"
        ];
        # Cap local build fan-out on an 8-vCPU interactive VM: defaults
        # (`max-jobs = auto`, `cores = 0`) let one build spawn 8×8 jobs.
        # nix-ninja overrides this per invocation (shamrock is trusted):
        # one derivation is one compiler, so the cap would serialise a build.
        max-jobs = 2;
        cores = 4;
      };
      channel.enable = false;
    };

    # ── Memory & OOM protection ───────────────────────────────────
    # On 2026-12-09 (16 GiB, no swap) herdr hit an OOM on nix-eval-jobs and
    # later wedged in page-cache thrashing: TCP :22 accepted connections, but
    # sshd never sent a banner and qemu-guest-agent timed out (the same failure
    # mode nixbot hit at 16 GiB on 2026-12-07).
    #
    # Unlike nixbot, user workloads here run under herdr-core inside
    # user@1000.service, so cgroup-wide killers like systemd-oomd would wipe out
    # every active agent PTY at once. Instead:
    #   - zramSwap (25% = 6 GiB zstd) lets cold anonymous pages compress in
    #     RAM without Ceph RBD swap I/O, keeping executable pages (sshd,
    #     qemu-ga) from thrashing.
    #   - earlyoom kills only the single highest-oom_score process once
    #     MemAvailable drops below 5% (SIGTERM) / 2% (SIGKILL) regardless of
    #     remaining zram, biasing away from sshd/qemu-ga/herdr-core/systemd and
    #     toward evaluators/compilers.
    #   - system.slice keeps a 512M MemoryMin floor (64M each for sshd and
    #     qemu-guest-agent, plus OOMScoreAdjust = -900); user.slice is capped
    #     at 22G so user work always leaves 2 GiB for the kernel and system
    #     daemons; nix-daemon is capped at 12G with MemorySwapMax = 0 so a
    #     runaway build OOM-kills inside its own cgroup without filling zram.
    zramSwap = {
      enable = true;
      memoryPercent = 25;
    };

    services.earlyoom = {
      enable = true;
      freeMemThreshold = 5;
      freeMemKillThreshold = 2;
      freeSwapThreshold = 100;
      freeSwapKillThreshold = 100;
      extraArgs = [
        "--avoid"
        "^(sshd.*|qemu-ga|herdr-core|systemd.*)$"
        "--prefer"
        "^(nix-eval-jobs|nix|iets|cc1plus|c[+][+]|rustc|ld|lld)$"
      ];
    };

    systemd.slices.system.sliceConfig.MemoryMin = "512M";
    systemd.slices.user.sliceConfig.MemoryMax = "22G";
    systemd.services = {
      sshd.serviceConfig = {
        MemoryMin = "64M";
        OOMScoreAdjust = -900;
      };
      qemu-guest-agent.serviceConfig = {
        MemoryMin = "64M";
        OOMScoreAdjust = -900;
      };
      nix-daemon.serviceConfig = {
        MemoryMax = "12G";
        MemorySwapMax = "0";
      };
    };

    programs.nix-ld.enable = true;

    # Commits made by agents in herdr are attributed to them, not to
    # the operator. System-wide (/etc/gitconfig), so it holds for
    # every agent and survives a fresh home. The address is the
    # app's bot noreply address, which GitHub links to the app.
    # herdr-seed-config strips the operator's old identity and gh
    # helper from ~/.gitconfig, which would otherwise win.
    #
    # The credential helper list starts with "" to drop any helper
    # set earlier, so pushes over https only ever use the app.
    programs.git = {
      enable = true;
      config = {
        user = {
          name = "Shamrock Agents";
          email = "${cfg.githubApp.botUserId}+${cfg.githubApp.slug}[bot]@users.noreply.github.com";
        };
        credential."https://github.com".helper = [
          ""
          "${herdrGitCredential}/bin/herdr-git-credential"
        ];
      };
    };

    # Keep global npm installs (including `pi install npm:...`) on
    # persistent /home/shamrock instead of the read-only /nix/store
    # nodejs prefix, and expose user-installed CLIs on PATH.
    environment.localBinInPath = true;
    environment.sessionVariables = {
      NPM_CONFIG_PREFIX = "$HOME/.local/npm";
      PATH = [ "$HOME/.local/npm/bin" ];
      # Every cluster's standing kubeconfig (read-only RBAC, since
      # 2026-12-16), then its time-bounded admin grant if the operator
      # got one (`herdr-grant k8s`, or the operator's `just k8s
      # agent-grant`; kubectl skips a missing
      # file), as context shamrock-agents-admin@<cluster>. The
      # standing ones come first, so they stay the default context.
      # Each talks to 127.0.0.1:6443, the local end of
      # `ssh k8s-<cluster>` (held by `k8s-api-forward` below).
      KUBECONFIG = lib.concatStringsSep ":" (
        map (c: "/run/secrets/kubeconfig-${c.name}") k8sClusters
        ++ map (c: "${home}/.kube/${c.name}-admin.yaml") k8sClusters
      );
    };

    # ── Herdr core + coding agents + developer toolchain ────────
    environment.systemPackages = with pkgs; [
      # Persistent terminal runtime (`hc` / `herdr-core`)
      unstable.herdr-core

      # Coding agents (claude-code 2.1.327+, pi 1.5.2+, and opencode
      # speak OSC 7501 natively for Herdr's agent status sidebar)
      unstable.claude-code
      unstable.antigravity-cli
      unstable.pi-coding-agent
      unstable.opencode

      # Core dev tools agents rely on
      git
      # gh, as the app (see herdrGh)
      herdrGh
      herdrGhToken
      herdrGrant
      # Read-only metrics/logs queries (INFRA-17)
      herdrMonitoring
      (lib.mkIf (cfg.projectsUrl != null) projectMcp)
      ripgrep
      fd
      jq
      yq-go
      curl
      wget
      just
      neovim
      tmux
      nushell
      nodejs
      bun
      python3
      uv
      gcc
      gnumake
      pkg-config
      nixfmt
      # Go, pnpm and PostgreSQL for Projects work (`just projects test`)
      (import ../../../kubernetes/apps/_projects/toolchain.nix pkgs)
      btop
      unzip
      gnutar
      gzip
      openssh
      wireguard-tools
      libsecret

      # Kubernetes clusters (see KUBECONFIG above)
      kubectl
      kubernetes-helm
      cilium-cli
      # KubeVirt's client, at the cluster's version
      # (modules/kubernetes/virtctl.nix)
      inputs.self.packages.x86_64-linux.virtctl
    ];

    programs.ssh.knownHosts = knownHosts;

    # sshd; the platform says where the host key lives (it must survive a
    # rebuild, or every client sees a changed key).
    services.openssh = {
      enable = true;
      settings = {
        PasswordAuthentication = false;
        KbdInteractiveAuthentication = false;
      };
    };
    networking.firewall.allowedTCPPorts = [ 22 ];

    # ── The home directory (./_home.nix) ──────────────────────────
    shamrock.herdr.home = {
      directories = [
        {
          path = ".ssh";
          mode = "0700";
        }
        {
          path = ".ssh/config.d";
          mode = "0700";
        }
        {
          path = ".ssh/certs";
          mode = "0700";
        }
      ];
      files.".ssh/config.d/herdr-agents.conf" = {
        source = herdrSshAgentsConf;
        mode = "0600";
      };
      # Replaced whole at boot, so the imperative pilot install (and its
      # manifest.yml) gives way to the pinned store binary.
      files.".local/share/gh/extensions/gh-stack" = {
        source = ghStackExtension;
        mode = "0755";
      };
      preScript = ''
        # git and gh authenticate as the GitHub App. Strip what
        # `gh auth login` / `gh auth setup-git` left in ~/.gitconfig (the
        # operator's credential helper) and the old identity, both of which
        # would override /etc/gitconfig.
        if [ -e "$home/.gitconfig" ]; then
          for key in \
            credential.https://github.com.helper \
            credential.https://gist.github.com.helper \
            user.name \
            user.email; do
            git config --file "$home/.gitconfig" --unset-all "$key" || true
          done
          git config --file "$home/.gitconfig" --remove-section credential.https://github.com 2>/dev/null || true
          git config --file "$home/.gitconfig" --remove-section credential.https://gist.github.com 2>/dev/null || true
        fi

        # ~/.ssh/config is the user's; it only has to include ours.
        if [ ! -e "$home/.ssh/config" ]; then
          printf 'Include ~/.ssh/config.d/*.conf\n' > "$home/.ssh/config"
          chmod 0600 "$home/.ssh/config"
        elif ! grep -qF 'Include ~/.ssh/config.d/*.conf' "$home/.ssh/config"; then
          tmp="$(mktemp "$home/.ssh/config.XXXXXX")"
          {
            printf 'Include ~/.ssh/config.d/*.conf\n\n'
            cat "$home/.ssh/config"
          } > "$tmp"
          chmod 0600 "$tmp"
          mv "$tmp" "$home/.ssh/config"
        fi
      '';
    };

    # The home directory belongs to the user even when it is a mount: a
    # freshly formatted data disk's root is root:root 0755, which left the
    # user unable to write their own home on the KubeVirt VM's first boot
    # (2026-12-05; the MicroVM's share was created as 1000:100 by
    # dandelion0). tmpfiles runs after local mounts, so this applies to the
    # mounted disk, and `d` fixes an existing directory's owner and mode.
    systemd.tmpfiles.rules = [ "d ${home} 0700 ${cfg.home.user} users -" ];

    # Writes the home directory's managed files (./_home.nix) at every boot,
    # so IPAM, tool and doc changes reach the agents with the next restart.
    systemd.services.herdr-seed-config = {
      description = "Write the flake-managed files in ${home}";
      wantedBy = [ "multi-user.target" ];
      unitConfig.RequiresMountsFor = [ home ];
      serviceConfig = {
        Type = "oneshot";
        User = cfg.home.user;
        Group = "users";
        ExecStart = lib.getExe cfg.home.script;
      };
    };

    # A fresh home gets the infrastructure checkout, over https as the app.
    # Never touches an existing one.
    systemd.services.herdr-clone-infrastructure = {
      description = "Clone ShamrockSystems/infrastructure into ${home}/work if missing";
      wantedBy = [ "multi-user.target" ];
      wants = [ "network-online.target" ];
      after = [ "network-online.target" ];
      unitConfig = {
        RequiresMountsFor = [ "${home}/work" ];
        ConditionPathExists = "!${home}/work/infrastructure";
      };
      path = [ config.programs.git.package ];
      environment.HOME = home;
      serviceConfig = {
        Type = "oneshot";
        User = cfg.home.user;
        Group = "users";
        ExecStart = "${config.programs.git.package}/bin/git clone https://github.com/ShamrockSystems/infrastructure.git ${home}/work/infrastructure";
      };
    };
  };
}
