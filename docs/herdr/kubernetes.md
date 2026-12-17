# Kubernetes

## Read-only kubeconfigs

- `KUBECONFIG` lists `/run/secrets/kubeconfig-<cluster>` (identity
  `shamrock-agents`, group `shamrock:agents`): **read-only**. It
  reads nearly every kind, logs included, but no Secrets, and no
  exec, attach, port-forward, proxy or VM console. Each points at
  `https://127.0.0.1:6443`.

## Admin by grant

- **Admin is a time-bounded grant**, like Tier 2 SSH: `herdr-grant
  k8s [cluster] --ttl 30m --reason "<what and why>"` (10m..12h)
  prints a link for the operator to approve, waits, and writes
  `~/.kube/<cluster>-admin.yaml` (also on `KUBECONFIG`; the operator
  can also push one with `just k8s agent-grant` on hawthorn). Use
  it explicitly: `kubectl --context shamrock-agents-admin@<cluster>
  ...`. It stops working at its expiry (`Unauthorized`); ask for a
  grant when a task needs writes, exec or Secrets.

## API forward and direct node access

- `kubectl` works with no setup: the `k8s-api-forward` user unit
  keeps `ssh k8s-@defaultCluster@` (the cluster's API
  ClusterIP, announced over BGP once Cilium is up) holding
  127.0.0.1:6443 open, reconnecting if it drops
  (`systemctl --user status k8s-api-forward`).
- Only one forward can hold 127.0.0.1:6443 at a time. To reach one
  node's API server directly (bootstrapping, or Cilium down):
  `systemctl --user stop k8s-api-forward`, then
  `ssh -f k8s-<cluster>-<node>`; kill it and
  `systemctl --user start k8s-api-forward` when done.

## Clusters

@clusterRows@
