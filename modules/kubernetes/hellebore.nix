# The hellebore cluster's aspect: which apps it runs. Its facts (nodes,
# networks, address ranges) are ipam.kubernetes.clusters.hellebore; its nodes
# are the hosts hellebore0-2, which include den.aspects.kubernetes.
{ den, ... }:
{
  den.aspects.hellebore.includes = [
    # k8s-bootstrap: applied by every node (./node/bootstrap.nix).
    den.aspects.rbac
    den.aspects.cilium
    den.aspects.coredns
    den.aspects.cilium-bgp
    den.aspects.istio # and its Gateway API CRDs
    den.aspects.argocd

    # k8s: synced by Argo CD from the `manifests` branch (`just k8s render`).
    den.aspects.canary # and the public-ingress canary page
    den.aspects.cert-manager
    den.aspects.rook-ceph
    den.aspects.snapshot-controller # VolumeSnapshot CRDs and controller
    den.aspects.istio-ingress
    den.aspects.metrics-server
    den.aspects.victoria-metrics # monitoring core: VM operator, VMSingle/VLSingle, VMAgent, core scrapes
    den.aspects.monitoring-apps # day-2 scrapes for Cilium, CoreDNS, Istio, Argo CD, metrics-server, cloudflared and OpenBao
    den.aspects.grafana # grafana-operator, Grafana (Keycloak SSO), its datasources and dashboards
    den.aspects.monitoring-agent-dashboards # Node Exporter Full and node-exporter rules
    den.aspects.monitoring-router-dashboards # WAN failover alerts and Internet Status dashboard
    den.aspects.monitoring-dandelion0-dashboards # GPU and SMART dashboards
    den.aspects.monitoring-hellebore-dashboards # etcd dashboard and etcd mixin rules
    den.aspects.cloudflared # public ingress: the cluster's tunnel connectors
    den.aspects.cnpg # PostgreSQL operator
    den.aspects.nix-cache # attic: where nodes get day-2 Nix images
    den.aspects.keycloak # the IdP: people (passkeys) and workload identity
    den.aspects.kubevirt # VMs (KubeVirt) and their disks (CDI)
    den.aspects.kubevirt-vms # the NixOS VMs declared in hosts.nix
    den.aspects.nixbot-app # CI: nixbot's HTTPRoute and Keycloak client (the VM is a host)
    den.aspects.transit-tracker # NJ TRANSIT departure boards' API, Postgres and Valkey
    den.aspects.openbao # secrets and identity: SSH CA, GitHub tokens (unsealed by the nodes' TPMs)
    den.aspects.openbao-github # GitHub tokens for herdr: the Keycloak audience (the engine is the openbao stack)
    den.aspects.tofu-state # the OpenTofu stacks' state bucket
    den.aspects.grants # agents ask for SSH and cluster-admin grants, the operator approves (OpenBao signs)
    den.aspects.kyverno # policy engine (also clones confidential Keycloak client secrets)
    den.aspects.projects # Kanban, STS/RBAC, MCP, herdr runner, scheduler, Discord bot
    den.aspects.nut-ups # NUT UPS metrics: nut_exporter, VMStaticScrape, VMRule and dashboard
    den.aspects.alerting # VMAlert, VMAlertmanager (Discord, Watchdog heartbeat) and the pinned rules
  ];
}
