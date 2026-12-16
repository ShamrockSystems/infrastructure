# The bucket the OpenTofu stacks keep their state in (../../tofu/tofu.nix):
# phase 1 of ~/plans/iac-deploys.md on herdr. Until 2026-12 each stack's
# state lived in .tofu/<stack>/ on the operator's workstation, which nothing
# else could plan against; CI plans and applies need it shared.
#
#   s3://tofu-state/<stack>/terraform.tfstate   on the `shamrock` object store
#                                               (RGW), https://s3.shamrock.systems
#
# The claim's Secret `tofu-state` (namespace tofu-state) holds the bucket
# owner's keys, which `just tofu state-setup` copies into the operator-only
# secrets/tofu.yaml and uses once to turn on versioning (every state write is
# kept; noncurrent versions expire after 180 days) -- Rook can set a policy
# and lifecycle from a claim but not versioning. Locking is OpenTofu's S3
# lockfile (a conditional PUT of <key>.tflock); the state itself is encrypted
# by OpenTofu before it leaves the machine (the passphrase is in
# secrets/tofu.yaml), since the Cloudflare state holds the Access client
# secret.
#
# `tofu-state-ro` is a separate CephObjectStoreUser with opMask=["read"],
# granted read-only bucket access by `just tofu ci-setup` (which copies its
# keys and the state passphrase into OpenBao kv), so CI's PR plan effect
# cannot modify state or lockfiles. `tofu-state-rw` has read/write/delete
# (`use_lockfile` deletes `.tflock` after applying), scoped by bucket policy
# to `cloudflare/*` only, for CI's `tofu-apply-cloudflare` effect.
#
# Deleting the claim deletes the bucket (the class's reclaim policy), and
# every stack's state with it: the wrapper keeps local backups, but don't.
_: {
  den.aspects.tofu-state.k8s =
    let
      namespace = "tofu-state";
    in
    {
      applications.tofu-state = {
        inherit namespace;
        createNamespace = true;
        yamls = [
          (builtins.toJSON {
            apiVersion = "objectbucket.io/v1alpha1";
            kind = "ObjectBucketClaim";
            metadata = {
              name = "tofu-state";
              inherit namespace;
              annotations."argocd.argoproj.io/sync-options" = "SkipDryRunOnMissingResource=true";
            };
            spec = {
              bucketName = "tofu-state";
              storageClassName = "shamrock-bucket";
              # State files are small; versions add up slowly.
              additionalConfig.maxSize = "2G";
            };
          })
          (builtins.toJSON {
            apiVersion = "ceph.rook.io/v1";
            kind = "CephObjectStoreUser";
            metadata = {
              name = "tofu-state-ro";
              inherit namespace;
              annotations."argocd.argoproj.io/sync-options" = "SkipDryRunOnMissingResource=true";
            };
            spec = {
              store = "shamrock";
              clusterNamespace = "rook-ceph";
              displayName = "OpenTofu state read-only (CI plans)";
              opMask = [ "read" ];
            };
          })
          (builtins.toJSON {
            apiVersion = "ceph.rook.io/v1";
            kind = "CephObjectStoreUser";
            metadata = {
              name = "tofu-state-rw";
              inherit namespace;
              annotations."argocd.argoproj.io/sync-options" = "SkipDryRunOnMissingResource=true";
            };
            spec = {
              store = "shamrock";
              clusterNamespace = "rook-ceph";
              displayName = "OpenTofu state read-write (CI cloudflare applies)";
              opMask = [
                "read"
                "write"
                "delete"
              ];
            };
          })
        ];
      };
    };
}
