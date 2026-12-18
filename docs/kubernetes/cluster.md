# Kubernetes: the `hellebore` cluster

Declared in `ipam.kubernetes.clusters.hellebore`, built by
`modules/kubernetes/`. Every node runs etcd, the
control plane and workloads.

| What | IPv4 | IPv6 | Leaves the cluster? |
|---|---|---|---|
| Pods | `10.244.0.0/16` (/24 per node) | `fd91:c924:a9ee:244::/64` (Cilium pool `/96`, /112 per node) | No, masqueraded to the node |
| Services | `10.245.0.0/16` | `fd91:c924:a9ee:245::/108` | Only `10.245.0.1` (the API) |
| Load balancers | `10.246.0.0/24` | `fd91:c924:a9ee:246::/112` | Yes, /32 and /128 over BGP |

- **Kubernetes 1.36** built from source by Nix (`modules/kubernetes/node/_overlay.nix`),
  run as systemd units, not kubeadm static pods. kubeadm only issues
  certificates. No in-tree cloud code exists upstream any more.
- **containerd 2.x + nix-snapshotter**: Pods can use `nix:0/nix/store/...`
  images; CoreDNS runs from one. A nix-snapshotter fault stops all pulls.
- **Cilium 1.20**: the CNI only. Kube-proxy replacement, native routing on
  `cluster40`, dual-stack, BGP (AS 65010) from every node to the Arista over
  `internet30`, load-balancer addresses. Agents reach the API as
  `k8s-api.localhost` (an /etc/hosts entry on every node). Configured to sit
  under Istio ambient: `cni.exclusive=false`, `socketLB.hostNamespaceOnly`,
  iptables masquerade (ambient breaks under BPF masquerade), and no Cilium
  Envoy or L7 policy. Cilium's own Prometheus metrics are on: agent 9962
  and operator 9963, both hostNetwork on the node addresses and scraped by
  VMAgent via day-2 `VMPodScrape`s (`monitoring-apps`), with TCP 9962/9963
  allowed on `cluster40` by the node firewall. Hubble metrics stay off.
- **Istio 1.32 ambient** (`modules/kubernetes/apps/istio.nix`): the service
  mesh. istiod, istio-cni and ztunnel, rendered by `istioctl manifest
  generate` from an IstioOperator (no Helm). The istioctl pinned in
  `node/_overlay.nix` sets the version, both charts and images. Bootstrap,
  like Cilium, with the Gateway API CRDs (v1.6.1, experimental channel).
  A namespace joins with the label `istio.io/dataplane-mode=ambient`:
  argocd, cert-manager, canary, istio-ingress, cloudflared, cnpg-system and
  nix-cache have it. rook-ceph doesn't
  (host networking isn't captured). A namespace with NetworkPolicies must
  allow TCP 15008 (HBONE) in first, or meshed traffic is dropped (argocd's
  `allow-hbone`). Ingress is the Gateway API `Gateway`
  `istio-ingress/ingress` at `10.246.0.11` / `::11` (`ipam ...
  loadBalancers.addresses.ingress`), HTTP on :80; apps attach HTTPRoutes.
  Public names reach it through the cluster's own tunnel (`hellebore`), whose
  connectors are pods in the cluster (below). The
  `allow-ambient-hostprobes` CiliumClusterwideNetworkPolicy lets kubelet
  probes (SNATed from 169.254.7.127) through any future default-deny. Istio
  documents its dual-stack settings (set here) for sidecars only, so
  check IPv6 before relying on it in the mesh. Debug with `istioctl
  ztunnel-config workloads` (istioctl is on the nodes).
- **API off-cluster**: `api.hellebore.lan.shamrock.systems` → `10.245.0.1`,
  the `kubernetes` Service's ClusterIP, announced by Cilium. Presents a
  Let's Encrypt certificate (DNS-01, Cloudflare token in
  `secrets/clusters/hellebore.yaml`) for that name, the cluster CA's
  certificate otherwise. IPv4 only: the apiserver gives that Service one
  family.
- **Public ingress** (`modules/kubernetes/apps/cloudflared.nix`): the
  `hellebore` Cloudflare tunnel, one catch-all ingress rule to the Gateway's
  Service, connectors as a cloudflared Deployment (one per node, PDB, Nix
  image) in namespace `cloudflared`. Not greennet's connector: that one is
  the IdP and WARP path, kept apart from app traffic. Publishing an app is an
  HTTPRoute plus a proxied CNAME to the tunnel on an aspect greennet includes
  (`canary-public` in `canary.nix`), and an Access app if it is private.
  One label under the zone (`<app>.shamrock.systems`, what Universal SSL
  covers), never a wildcard. The token is `cloudflared/tunnel-token` in
  `secrets/clusters/hellebore.yaml`, enabled by
  `shamrock.kubernetes.cloudflared.tunnelToken`. Standing check:
  `https://canary.shamrock.systems`.
- **Manifests** are den aspects rendered by nixidy
  (`modules/kubernetes/clusters.nix`). Each cluster is a den `cluster`
  entity; its aspect (`modules/kubernetes/hellebore.nix`) includes app
  aspects (`modules/kubernetes/apps/`) whose `k8s-bootstrap` or `k8s` key is
  a nixidy module (typed resources, Helm releases from pinned charts, or
  `yamls` for CRD kinds nixidy has no types for). `k8s-bootstrap` (RBAC,
  Cilium, CoreDNS, Gateway API CRDs, Istio, Cilium BGP, Argo CD) renders to `.#nixidyEnvs.x86_64-linux.<cluster>-bootstrap`
  and is applied by every node's `kubernetes-bootstrap.service` in
  `bootstrapWave` order. `k8s` (day-2) renders to
  `.#nixidyEnvs.x86_64-linux.<cluster>`; on every push to main, nixbot's
  `k8s-render-<cluster>` effect (`modules/ci/effects.nix`) pushes its images
  to attic and commits it to the orphan `manifests` branch (`<cluster>/`) as
  `shamrock-ci[bot]`, and Argo CD syncs it from there, within a second of the
  push (the webhook below). `just k8s render` does
  the same by hand (CI down, or `--dry-run`); `manifests` is a protected
  branch, pushed only by nixbot's `shamrock-ci` app and the operator's
  by-hand render, never by the agents app.
  An app aspect must be included by the cluster aspect, not a host: a class
  key lands in the scope that includes it.
- **Argo CD** (`modules/kubernetes/apps/argocd.nix`) is itself bootstrap,
  so it never depends on itself to exist. Its root Application (`apps`)
  syncs `<cluster>/apps/` on the `manifests` branch, where nixidy writes one
  Application per `k8s` app, all auto-synced with prune and self-heal. It
  never manages the bootstrap set. The repository is public; Argo still reads
  it with the read-only SSH deploy key kept from when it was private
  (`secrets/clusters/<cluster>.yaml`, `argocd/repo-key`), enabled by
  `shamrock.kubernetes.argocd.repoKey` (steps in
  `modules/kubernetes/node/bootstrap.nix`), targeting
  `git@github.com:ShamrockSystems/infrastructure.git`
  (`modules/kubernetes/clusters.nix`). No SSO, and the UI and API
  are not published: the admin path is a port-forward, and since the server runs
  with `server.insecure` (the webhook's TLS ends at the Gateway) it is
  `kubectl -n argocd port-forward svc/argocd-server 8080:80` and http. The one
  public path is the GitHub webhook: `argocd.shamrock.systems/api/webhook`, on
  the `hellebore` tunnel behind Access with a bypass policy for that path (the
  `argocd-public` shape is nixbot's), and the HTTPRoute in the app routes
  **only** that path, which is what keeps `argocd-server` (open in-cluster: dex
  off) off the internet. Argo checks every delivery's `X-Hub-Signature-256`
  against `webhook.github.secret`, from sops `argocd/webhook-secret` merged into
  `argocd-secret` by the bootstrap unit, off until
  `shamrock.kubernetes.argocd.webhookSecret` is on.
- **Adding a node**: IPAM statics on 30/40/50 and a `serverPorts` trunk +
  storage port, append it to `nodes`, add its age key to the
  `secrets/clusters/hellebore.yaml` rule and rekey. etcd membership is
  manual: `etcdctl member add <name> --peer-urls=https://<node ip>:2380`
  on a running member first, then start the new node with
  `services.etcd.initialClusterState = "existing"`. Build the node's system
  before the member add, so the switch follows within a minute (a 3-member
  cluster with the new member not yet started is one failure from losing
  quorum). On the joining switch, `kubernetes-bootstrap` fails once against
  the new API server (`informer-sync` not ready yet) and nixos-rebuild exits
  4; it retries and succeeds within seconds (hellebore2, 2026-12-02).
