# Builders for VMRule alert rules, shared by every app that ships rules for
# VMAlert (./alerting.nix). One home for three conventions:
#
#   - Every alerting rule has a `summary` and a `description`, and the
#     description ends by saying what to check first. Our own rules write
#     that sentence themselves (`alert`); rules pinned from upstream get a
#     per-source "Check first: ..." appended (`withCheckFirst`), because
#     upstream descriptions say what is wrong but rarely where to look. The
#     `alert-rules-<cluster>` flake check (../../ci/ci.nix) fails on any
#     rendered alerting rule without a summary or a description saying what
#     to check first ("Check first:").
#   - Severity is one of critical, warning, info or none. Alertmanager
#     (./alerting.nix) sends critical and warning to Discord and drops info
#     and none (still visible in Grafana's Alertmanager datasource).
#   - Rules live in namespace `monitoring`, beside the other VMRules, so one
#     `kubectl -n monitoring get vmrules` lists them (VMAlert selects VMRules
#     in every namespace all the same: KubeVirt's and CDI's stay in theirs).
#
# Pinned upstream rule files (`pinnedGroups`) are fetched with a hash,
# converted to JSON at build time, trimmed (whole groups and/or single rules
# by name) and rewritten with literal string replacements (job names), the
# way ../../aspects/monitoring-agent.nix already rewrote kube-prometheus'
# node-exporter rules. Trimming is by name so that a version bump that adds
# a rule does not silently start paging: an allowlist (`keepRules`) where
# only a few of a file's rules are wanted, a denylist (`dropRules`) where
# most are.
#
# Usage:
#   rules = import ./_alert-rules.nix { inherit lib pkgs; };
#   rules.vmRule "openbao" [
#     {
#       name = "openbao";
#       rules = [ (rules.alert { name = "OpenBaoSealed"; ... }) ];
#     }
#   ]
{ lib, pkgs }:
let
  namespace = "monitoring";
in
rec {
  inherit namespace;

  # One alerting rule. `description` must say what to check first
  # ("Check first: ...", which the flake check enforces).
  alert =
    {
      name,
      expr,
      severity,
      summary,
      description,
      for ? null,
      labels ? { },
      runbook ? null,
    }:
    assert lib.assertMsg (builtins.elem severity [
      "critical"
      "warning"
      "info"
      "none"
    ]) "alert ${name}: severity must be critical, warning, info or none";
    {
      alert = name;
      inherit expr;
      labels = labels // {
        inherit severity;
      };
      annotations = {
        inherit summary description;
      }
      // lib.optionalAttrs (runbook != null) { runbook_url = runbook; };
    }
    // lib.optionalAttrs (for != null) { inherit for; };

  # A VMRule in `monitoring`.
  vmRule = name: groups: {
    apiVersion = "operator.victoriametrics.com/v1beta1";
    kind = "VMRule";
    metadata = { inherit name namespace; };
    spec = { inherit groups; };
  };

  # Append "Check first: <text>" to every alerting rule's description.
  withCheckFirst =
    text: groups:
    map (
      g:
      g
      // {
        rules = map (
          r:
          if r ? alert then
            r
            // {
              annotations = (r.annotations or { }) // {
                description =
                  lib.removeSuffix "\n" (r.annotations.description or r.annotations.summary or r.alert)
                  + "\nCheck first: ${text}";
              };
            }
          else
            r
        ) g.rules;
      }
    ) groups;

  # Groups from a pinned upstream rules file (YAML), trimmed and rewritten.
  #   src        the fetched file
  #   path       yq path to the groups: ".groups" for a plain rules file,
  #              ".spec.groups" for a PrometheusRule
  #   groups     group names to keep (null: all)
  #   keepRules  alert/record names to keep (null: all), across kept groups
  #   dropRules  alert/record names to drop
  #   replace    literal string replacements, { "from" = "to"; }, in every
  #              string (expressions, labels, annotations)
  #   checkFirst the sentence appended to every description (withCheckFirst)
  pinnedGroups =
    {
      name,
      src,
      path ? ".groups",
      groups ? null,
      keepRules ? null,
      dropRules ? [ ],
      replace ? { },
      checkFirst,
    }:
    let
      args = pkgs.writeText "${name}-rules-args.json" (
        builtins.toJSON {
          inherit groups keepRules dropRules;
          replace = lib.mapAttrsToList (from: to: [
            from
            to
          ]) replace;
        }
      );
      json =
        pkgs.runCommand "${name}-rules.json"
          {
            nativeBuildInputs = [
              pkgs.yq-go
              pkgs.jq
            ];
          }
          ''
            yq --output-format=json '${path}' ${src} > groups.json
            jq --slurpfile a ${args} '
              $a[0] as $a
              | map(select($a.groups == null or (.name as $n | $a.groups | index($n))))
              | map(.rules |= map(select(
                  (.alert // .record) as $n
                  | ($a.keepRules == null or ($a.keepRules | index($n)))
                    and (($a.dropRules | index($n)) | not))))
              | map(select(.rules | length > 0))
              | walk(if type == "string"
                  then reduce $a.replace[] as $r (.; split($r[0]) | join($r[1]))
                  else . end)
            ' groups.json > $out
            # Every name asked for must exist, so a typo or an upstream
            # rename fails the build instead of quietly dropping a rule.
            jq -e --slurpfile a ${args} '
              $a[0] as $a
              | [.[].name] as $have
              | [.[].rules[] | (.alert // .record)] as $rules
              | (($a.groups // []) - $have) as $g
              | (($a.keepRules // []) - $rules) as $k
              | if ($g | length) > 0 or ($k | length) > 0
                then error("missing groups \($g) or rules \($k)") else true end
            ' $out > /dev/null
            jq -e --slurpfile a ${args} '
              $a[0] as $a
              | ($a.dropRules - [.[].rules[] | (.alert // .record)]) as $d
              | if ($d | length) > 0 then error("missing dropped rules \($d)") else true end
            ' groups.json > /dev/null
          '';
    in
    withCheckFirst checkFirst (lib.importJSON json);
}
