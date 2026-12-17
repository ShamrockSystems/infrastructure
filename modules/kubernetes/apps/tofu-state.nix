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
# kept) -- Rook cannot set versioning. Locking is OpenTofu's S3 lockfile (a
# conditional PUT of <key>.tflock); the state itself is encrypted by OpenTofu
# before it leaves the machine (the passphrase is in secrets/tofu.yaml), since
# the Cloudflare state holds the Access client secret.
#
# The bucket policy and lifecycle are declared on the claim below
# (`additionalConfig.bucketPolicy`/`bucketLifecycle`), not applied out of
# band: Rook's OBC provisioner deletes any policy and lifecycle the claim
# does not declare whenever it re-provisions the bound claim. It did so on
# 2026-12-17 after a CephCluster reconcile, which removed CI's access and
# made the deploy-plan and tofu-apply-cloudflare effects fail with S3 403s.
# Noncurrent versions expire after 180 days and incomplete multipart uploads
# after 7 (the lifecycle below). Allowing those keys needs
# `obcAllowAdditionalConfigFields` in ./rook-ceph.nix. Keep the two in sync.
#
# `tofu-state-ro` is a separate CephObjectStoreUser with opMask=["read"],
# granted read-only bucket access by the policy below, so CI's PR plan effect
# cannot modify state or lockfiles (`just tofu ci-setup` copies its keys and
# the state passphrase into OpenBao kv, and verifies that access).
# `tofu-state-rw` has read/write/delete (`use_lockfile` deletes `.tflock`
# after applying), scoped by the same policy to `cloudflare/*` only, for
# CI's `tofu-apply-cloudflare` effect.
#
# Deleting the claim deletes the bucket (the class's reclaim policy), and
# every stack's state with it: the wrapper keeps local backups, but don't.
_: {
  den.aspects.tofu-state.k8s =
    let
      namespace = "tofu-state";
      bucket = "tofu-state";
      # Rook parses this JSON into the S3 SDK's lifecycle rules; rules must
      # be sorted by ID to be idempotent (only one here).
      bucketLifecycle = builtins.toJSON {
        Rules = [
          {
            ID = "old-versions";
            Status = "Enabled";
            Filter.Prefix = "";
            NoncurrentVersionExpiration.NoncurrentDays = 180;
            AbortIncompleteMultipartUpload.DaysAfterInitiation = 7;
          }
        ];
      };
      # The same statements `just tofu ci-setup` used to put out of band.
      bucketPolicy = builtins.toJSON {
        Version = "2012-10-17";
        Statement = [
          {
            Sid = "TofuStateReadOnly";
            Effect = "Allow";
            Principal.AWS = [ "arn:aws:iam:::user/tofu-state-ro" ];
            Action = [
              "s3:GetObject"
              "s3:ListBucket"
              "s3:GetBucketLocation"
            ];
            Resource = [
              "arn:aws:s3:::${bucket}"
              "arn:aws:s3:::${bucket}/*"
            ];
          }
          {
            Sid = "TofuStateCloudflareList";
            Effect = "Allow";
            Principal.AWS = [ "arn:aws:iam:::user/tofu-state-rw" ];
            Action = [
              "s3:ListBucket"
              "s3:GetBucketLocation"
            ];
            Resource = [ "arn:aws:s3:::${bucket}" ];
          }
          {
            Sid = "TofuStateCloudflareRW";
            Effect = "Allow";
            Principal.AWS = [ "arn:aws:iam:::user/tofu-state-rw" ];
            Action = [
              "s3:GetObject"
              "s3:PutObject"
              "s3:DeleteObject"
            ];
            Resource = [ "arn:aws:s3:::${bucket}/cloudflare/*" ];
          }
        ];
      };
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
              bucketName = bucket;
              storageClassName = "shamrock-bucket";
              # State files are small; versions add up slowly.
              additionalConfig = {
                maxSize = "2G";
                inherit bucketLifecycle bucketPolicy;
              };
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
