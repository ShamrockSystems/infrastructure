# Build a GrafanaDashboard CR from an upstream Grafana dashboard JSON pinned
# with pkgs.fetchurl (fixed-output, never fetched at reconcile time).
#
# The JSON's Prometheus datasource type and template-variable query are
# rewritten to the VictoriaMetrics metrics plugin, as ./grafana.nix and
# ./nut-ups.nix do, because the cluster only has VictoriaMetrics, not
# Prometheus. A dashboard whose JSON declares `__inputs` maps each named
# input to the VictoriaMetrics datasource through spec.datasources; a
# dashboard that uses a datasource template variable (Node Exporter Full, etcd
# mixin) gets its `prometheus` query rewritten instead.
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
          if .type? == "datasource" then
            .pluginId = $vm | .pluginName = "VictoriaMetrics" | .label = "VictoriaMetrics"
          else . end
        ) else . end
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
