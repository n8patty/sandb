-- Storage pools with their EVSs, filesystems, SMB shares and NFS exports.
-- One row per share or export; empty pools and filesystems still get a row.
-- Needs the tables from load_nas_schema.sh. From the repo root:
--   ./sandb -db nas.sdb -format csv -f scripts/nas_report.sql > report.csv

WITH shares AS (
    SELECT fs_id, share_name AS name, 'SMB' AS type, access_config
    FROM nas_cifs_share
    UNION ALL
    SELECT fs_id, export_name AS name, 'NFS' AS type, access_config
    FROM nas_nfs_export
)
SELECT
    c.cluster_name AS cluster,
    e.evs_name,
    p.span_name AS storage_pool,
    CASE WHEN p.capacity_tb >= 1024 THEN CONCAT(ROUND(p.capacity_tb / 1024, 2), ' PiB')
         WHEN p.capacity_tb >= 1 THEN CONCAT(ROUND(p.capacity_tb, 2), ' TiB')
         WHEN p.capacity_tb > 0 THEN CONCAT(ROUND(p.capacity_tb * 1024, 2), ' GiB')
         WHEN p.capacity_tb = 0 THEN '0 B' END AS pool_capacity,
    CASE WHEN p.allocated_tb >= 1024 THEN CONCAT(ROUND(p.allocated_tb / 1024, 2), ' PiB')
         WHEN p.allocated_tb >= 1 THEN CONCAT(ROUND(p.allocated_tb, 2), ' TiB')
         WHEN p.allocated_tb > 0 THEN CONCAT(ROUND(p.allocated_tb * 1024, 2), ' GiB')
         WHEN p.allocated_tb = 0 THEN '0 B' END AS pool_used,
    CONCAT(ROUND(100.0 * p.allocated_tb / p.capacity_tb, 1), '%') AS pool_pct_used,
    f.fs_name AS filesystem,
    f.status AS fs_mount_status,
    CASE WHEN f.object_replication_target THEN 'yes'
         WHEN NOT f.object_replication_target THEN 'no' END AS fs_object_replication_target,
    CASE WHEN f.capacity_tb >= 1024 THEN CONCAT(ROUND(f.capacity_tb / 1024, 2), ' PiB')
         WHEN f.capacity_tb >= 1 THEN CONCAT(ROUND(f.capacity_tb, 2), ' TiB')
         WHEN f.capacity_tb > 0 THEN CONCAT(ROUND(f.capacity_tb * 1024, 2), ' GiB')
         WHEN f.capacity_tb = 0 THEN '0 B' END AS fs_capacity,
    CASE WHEN f.used_tb >= 1024 THEN CONCAT(ROUND(f.used_tb / 1024, 2), ' PiB')
         WHEN f.used_tb >= 1 THEN CONCAT(ROUND(f.used_tb, 2), ' TiB')
         WHEN f.used_tb > 0 THEN CONCAT(ROUND(f.used_tb * 1024, 2), ' GiB')
         WHEN f.used_tb = 0 THEN '0 B' END AS fs_used,
    CASE WHEN f.fs_id IS NOT NULL
         THEN CONCAT(ROUND(100.0 * f.used_tb / f.capacity_tb, 1), '%') END AS fs_pct_used,
    s.name AS share_or_export,
    s.type,
    CASE WHEN s.access_config = '' THEN '(no host list set)'
         ELSE REPLACE(s.access_config, ';', ', ') END AS exposed_to
FROM nas_storage_pool p
JOIN nas_cluster c ON c.cluster_id = p.cluster_id
LEFT JOIN nas_filesystem f ON f.pool_id = p.pool_id
LEFT JOIN nas_evs e ON e.evs_id = f.evs_id
LEFT JOIN shares s ON s.fs_id = f.fs_id
ORDER BY c.cluster_name, p.span_name, f.fs_name, s.type, s.name;
