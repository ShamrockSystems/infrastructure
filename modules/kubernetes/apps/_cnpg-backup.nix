# Nightly volume-snapshot backups for a CloudNativePG database: the Cluster's
# `spec.backup` and its ScheduledBackup. Every database Cluster here uses it
# (keycloak-db, grafana-db, attic-db, projects-db, transit-tracker-db). The
# pruning DeletingPolicy and the staleness alert live in ./cnpg.nix.
#
# Why snapshots: until 2026-12-19 no database had any backup; the only copy
# was three replicas on Ceph, which replicate a bad migration or a dropped
# table instantly. A Ceph RBD snapshot (class `ceph-rbd`, ./rook-ceph.nix)
# needs no object store and no WAL archive. It covers logical damage (a bad
# migration, an app bug, a mistaken DELETE), not the loss of Ceph itself: the
# snapshot lives in the same pool as the volume. Off-site backups (Barman to
# object storage) were deferred by the operator, 2026-12-19.
#
# Cold, not hot (`online = false`): these databases have no WAL archive, and
# CNPG 1.30's docs say recovering an online snapshot always needs one. A
# cold backup is consistent by itself ("instances can be restarted from a
# cold backup without the need of a WAL archive", docs/src/backup.md). The
# default target, prefer-standby, takes it on a replica: CNPG fences that
# standby, shuts PostgreSQL down, snapshots its PVC and starts it again. All
# five clusters have three instances with asynchronous replication (no
# minSyncReplicas), so the primary keeps taking writes throughout. Never
# set `target = "primary"` here: a cold backup would fence the primary.
#
# Retention: CNPG has no retention for snapshot backups. With
# `snapshotOwnerReference = "backup"`, deleting a Backup deletes its
# VolumeSnapshot, and the class's `deletionPolicy = Delete` deletes the RBD
# snapshot. ./cnpg.nix's Kyverno DeletingPolicy deletes a scheduled Backup
# once seven newer ones of the same ScheduledBackup completed, so a run of
# failures never prunes the last good snapshots. Backups created by hand (no
# `cnpg.io/scheduled-backup` label), such as one taken before a risky
# migration, are never pruned: delete them by hand.
#
# Backups own nothing above them (`backupOwnerReference = "none"`): with
# `self` or `cluster`, removing the ScheduledBackup or the Cluster (an Argo
# prune, a rename) would garbage-collect every Backup and so every snapshot,
# just when they are needed. Argo CD never tracks the Backups, so it never
# prunes them either.
#
# Restore: bootstrap a new Cluster with
# `bootstrap.recovery.volumeSnapshots.storage` naming the Backup's
# VolumeSnapshot (`kubectl -n <ns> get volumesnapshots`); see
# docs/kubernetes/platform.md.
#
# Usage (import like ./_monitoring.nix):
#   let cnpgBackup = import ./_cnpg-backup.nix; in
#   # in the Cluster spec:
#   backup = cnpgBackup.spec;
#   # beside the Cluster, minute = this database's slot in the 02:00 UTC window:
#   (cnpgBackup.scheduledBackup { name = "attic-db"; inherit namespace; minute = 20; })
{
  spec.volumeSnapshot = {
    className = "ceph-rbd";
    online = false;
    snapshotOwnerReference = "backup";
  };

  # Daily at 02:<minute> UTC (CNPG's cron has a seconds field first). Each
  # database gets its own minute so two standbys are not fenced at once.
  # `immediate` takes the first backup as soon as the object exists, so a
  # new database is covered (and the alert clears) without waiting a night.
  scheduledBackup =
    {
      name,
      namespace,
      minute,
    }:
    {
      apiVersion = "postgresql.cnpg.io/v1";
      kind = "ScheduledBackup";
      metadata = {
        inherit name namespace;
      };
      spec = {
        schedule = "0 ${toString minute} 2 * * *";
        immediate = true;
        backupOwnerReference = "none";
        cluster.name = name;
        method = "volumeSnapshot";
      };
    };
}
