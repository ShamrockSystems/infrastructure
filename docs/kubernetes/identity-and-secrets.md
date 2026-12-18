# Identity and secrets

- **Identity: Keycloak** (`modules/kubernetes/apps/keycloak.nix`), which replaced
  Pocket ID on greennet as `id.shamrock.systems` (realm `shamrock`). The
  official keycloak-operator runs it (2 instances, CNPG `keycloak-db`), and
  edp-keycloak-operator configures it from CRs: the Access client, the
  `kubernetes` IdP and one `federated-jwt` client per workload
  (`shamrock.keycloak.workloads.<client>`; how a pod uses it:
  `apps/_workload-identity.nix`, check: canary's `workload-identity-probe`).
  People log in with passkeys (no SMTP: an admin issues a temporary password,
  the user registers a passkey, the admin deletes the password). Only the
  realm and `/resources` are public; the admin console is
  `kubectl -n keycloak port-forward svc/keycloak-service 8080`, then
  http://localhost:8080/admin. Its sync waves depend on Argo health checks
  for the official operator's kinds (`argocd.nix`). Secrets: sops
  `keycloak/*` behind `shamrock.kubernetes.keycloak.secrets`. Being the only
  Access IdP, a cluster outage stops new Access sessions (operator's call,
  2026-12-03). Pocket ID, the IdP before it, ran on greennet until
  2026-12-03.

- **PKI**: cluster CAs in `secrets/clusters/hellebore.yaml` (`pki/`), created
  once with `just k8s pki-init`. Each node issues its own leaves
  (`kubernetes-pki.service`) and renews them daily within 30 days of expiry.

- **Admin access** is RBAC, never `system:masters`: group
  `shamrock:cluster-admins` (people, `just k8s kubeconfig <name>`) and
  `shamrock:agents-admin` (herdr, for a while: `just k8s agent-grant`, a
  client certificate of 30 minutes by default, kept as break-glass). The
  usual way herdr gets admin is a grant the operator approves at
  `grants.shamrock.systems` (`herdr-grant k8s`, below): a token of the
  ServiceAccount `grants/agents-admin`, bound to cluster-admin, minted by
  OpenBao for 10 minutes to 12 hours. herdr's standing
  kubeconfig (`shamrock:agents`, `just k8s agent-kubeconfig`) only reads,
  no Secrets, exec or VM console, since 2026-12-16: with cluster-admin it
  could reach everything OpenBao protects (`modules/kubernetes/apps/rbac.nix`).
  A new CRD group is unreadable to it until listed there. On a node,
  `sudo kubectl` uses kubeadm's admin.conf.

- **Secrets and identity: OpenBao** (`modules/kubernetes/apps/openbao.nix`,
  design in its header), at `https://bao.lan.shamrock.systems` (LB `10.246.0.14`,
  internal only), 3 servers (Raft on `ceph-block`, one per node), Let's Encrypt
  TLS. Shamir 5 shares, threshold 2: one sealed to each hellebore's TPM
  (`systemd-creds`, PCR 7 only), whose `openbao-unseal.service` submits it to
  every sealed server, so any two nodes unseal it by themselves; the
  operator holds the other two (password vault, YubiKey). People log in
  with Keycloak (`bao login -method=oidc`); there is no standing root token.
  The ceremony (`just bao init|rekey|unseal|root|bootstrap`) runs on the
  operator's workstation only, never in herdr: agents never see a share or
  a root token. A node whose share stops decrypting (BIOS update, Secure
  Boot keys) needs a `just bao rekey`, then a bump of `unsealGeneration`.
  Auth methods, roles and policies are the `openbao` OpenTofu stack; pods
  log in with a projected token of audience `openbao` (`kubernetes` auth),
  nixbot effects with their ID tokens (`nixbot`), workloads with Keycloak
  tokens (`keycloak`). A CronJob saves a Raft snapshot daily into the RGW
  bucket `openbao-backup` (30 days); a snapshot opens only with the shares
  current when it was taken. VMAgent scrapes all three servers through
  OpenBao's dedicated unauthenticated metrics-only TLS listener on 8203
  (`metrics`, same Let's Encrypt cert; the primary 8200 listener disallows
  metrics, 8203 is on neither Service, and Cilium admits only the VMAgent
  pods) via the `VMPodScrape` in `monitoring-apps`. The deploy SSH CA
  (`ssh-deploy`, `modules/ci/deploy-ca.nix`) signs CI's deploy effects 10-minute
  certificates, each valid only for its own host's `deploy` user (and
  `deploy-jump`), once `keys.deployCa` is set; break-glass is the
  operator's own `just switch`, which doesn't need OpenBao.

- **Alerting secrets** (`modules/kubernetes/apps/alerting.nix`): the
  Alertmanager's Discord webhook and dead-man's switch URL,
  `monitoring/discord-webhook` and `monitoring/heartbeat-url` in
  `secrets/clusters/hellebore.yaml`, behind
  `shamrock.kubernetes.alerting.{discordWebhook,heartbeatUrl}`; the
  heartbeat host's own (`heartbeat/token`, `heartbeat/discord-webhook`,
  `cloudflared/token`) in `secrets/hosts/helianthus-oci-e2-1micro-000.yaml`
  behind `shamrock.heartbeat.enable`. The token is in both files.

## Hazards

- **Kubernetes builds need their secrets.** A hellebore build fails sops
  validation until `secrets/clusters/hellebore.yaml` holds `pki/` (`just
  k8s pki-init`) and, with `shamrock.kubernetes.argocd.repoKey` on (it is,
  for hellebore), `argocd/repo-key` (the read-only SSH deploy key Argo still
  uses for the now-public repository, `git@github.com:...`); a new cluster
  turns that option on only after its deploy key is in sops. A herdr build
  fails until
  `secrets/hosts/herdr.yaml` holds `kubeconfig-<cluster>` for every
  cluster (`just k8s agent-kubeconfig <cluster>`).
