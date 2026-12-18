# Build a GrafanaDashboard CR from an upstream Grafana dashboard JSON pinned
# with pkgs.fetchurl (fixed-output, never fetched at reconcile time).
#
# The JSON's Prometheus datasource types and template-variable queries are
# rewritten to the VictoriaMetrics metrics plugin, as ./grafana.nix and
# ./nut-ups.nix do, because the cluster only has VictoriaMetrics, not
# Prometheus. A dashboard whose JSON declares `__inputs` maps each named
# input to the VictoriaMetrics datasource through spec.datasources; a
# dashboard that uses a datasource template variable (Node Exporter Full, etcd
# mixin) gets its `prometheus` query rewritten instead. Callers may pass an
# `inputNames` entry that is only a template placeholder (Kyverno's
# DS_PROMETHEUS_KYVERNO) or a canonical `__inputs` name (DS_PROMETHEUS,
# DS_PROMXY); the operator replaces `${name}` with the datasource name in the
# rendered JSON.
#
# Some upstream exports leave hard-coded Prometheus datasource UIDs (e.g.
# CNPG's `{"uid": "prometheus"}` row panels and Rook's generated UID) or use
# Grafana's expression datasource input (DS_EXPRESSION, __expr__). Those are
# normalised here: literals become the canonical `${DS_PROMETHEUS}` placeholder
# (callers with such a dashboard pass `DS_PROMETHEUS` in inputNames) and
# expressions use Grafana's built-in `__expr__` UID. `__inputs` only rewrites
# entries whose plugin is Prometheus; other datasource inputs (the expression
# datasource) stay as Grafana expects them.
#
# Callers pass either `url` + `hash` (pkgs.fetchurl) or an already-rendered
# `source` (a derivation, e.g. the etcd mixin rendered with jsonnet). The
# rendered JSON is embedded in the CR at render time via an
# import-from-derivation; nothing is fetched at reconcile time.
{ pkgs }:
{
  name,
  folder,
  url ? null,
  hash ? null,
  source ? null,
  inputNames ? [ ],
}:
let
  vmDatasourceType = "victoriametrics-metrics-datasource";
  vmDatasourceName = "VictoriaMetrics";
  sourceJson =
    if source != null then
      source
    else
      pkgs.fetchurl {
        inherit url hash;
      };
  rendered = pkgs.runCommand "${name}-grafana-dashboard.json" { nativeBuildInputs = [ pkgs.jq ]; } ''
    jq -c --arg vm ${vmDatasourceType} '
      walk(if type == "object" and .type? == "prometheus" then .type = $vm else . end)
      | if .templating? then .templating.list = (
          (.templating.list // []) | map(
            if .type? == "datasource" and .query? == "prometheus" then .query = $vm else . end
          )
        ) else . end
      | if .__inputs? then .__inputs |= map(
          if .type? == "datasource" and .pluginId? == "prometheus" then
            .pluginId = $vm | .pluginName = "VictoriaMetrics" | .label = "VictoriaMetrics"
          else . end
        ) else . end
      | walk(
          if type == "object" and (.datasource? | type) == "object" then
            if .datasource.type? == "__expr__" then
              .datasource.uid = "__expr__"
            elif (.datasource.uid? | type) == "string"
                 and (.datasource.uid | startswith("$") | not)
                 and (.datasource.uid as $u | (["grafana", "__expr__", "-- Grafana --"] | index($u)) == null)
            then
              .datasource.uid = "''${DS_PROMETHEUS}"
              | if .datasource.type? == null then .datasource.type = $vm else . end
            else . end
          else . end
        )
    ' ${sourceJson} > $out
  '';
in
{
  apiVersion = "grafana.integreatly.org/v1beta1";
  kind = "GrafanaDashboard";
  metadata = {
    inherit name;
    namespace = "monitoring";
    annotations."argocd.argoproj.io/sync-wave" = "1";
  };
  spec = {
    instanceSelector.matchLabels.dashboards = "grafana";
    inherit folder;
    json = builtins.readFile rendered;
  }
  // (
    if inputNames == [ ] then
      { }
    else
      {
        datasources = map (inputName: {
          inherit inputName;
          datasourceName = vmDatasourceName;
        }) inputNames;
      }
  );
}
