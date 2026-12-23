-- Storage pools with their EVSs, filesystems, virtual volumes, SMB shares and NFS exports.
-- One row per share or export. Pools, filesystems and virtual volumes without any
-- still get a row. A virtual volume's capacity and usage come from its quota, and are
-- NULL if it has none.
-- Needs the tables from load_nas_schema.sh, and nas_vvol.contact_emails, which
-- hnasctl's scripts/vvol-emails.py --add-column creates. From the repo root:
--   ./sandb -db nas.sdb -format csv -f scripts/nas_report.sql > report.csv

WITH shares AS (
    SELECT fs_id, vvol_id, share_name AS name, 'SMB' AS type, comment, access_config
    FROM nas_cifs_share
    UNION ALL
    SELECT fs_id, vvol_id, export_name AS name, 'NFS' AS type, NULL AS comment, access_config
    FROM nas_nfs_export
    UNION ALL
    SELECT v.fs_id, v.vvol_id, NULL AS name, NULL AS type, NULL AS comment, NULL AS access_config
    FROM nas_vvol v
    WHERE NOT EXISTS (SELECT 1 FROM nas_cifs_share cs WHERE cs.vvol_id = v.vvol_id)
      AND NOT EXISTS (SELECT 1 FROM nas_nfs_export ne WHERE ne.vvol_id = v.vvol_id)
),
vvol_quotas AS (
    SELECT vvol_id, MAX(usage_limit_gb) AS capacity_gb, MAX(used_gb) AS used_gb
    FROM nas_quota
    WHERE quota_type = 'VIRTUAL_VOLUME' AND vvol_id IS NOT NULL
    GROUP BY vvol_id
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
    v.vvol_name,
    CASE WHEN q.capacity_gb >= 1024 THEN CONCAT(ROUND(q.capacity_gb / 1024, 2), ' TiB')
         WHEN q.capacity_gb >= 1 THEN CONCAT(ROUND(q.capacity_gb, 2), ' GiB')
         WHEN q.capacity_gb > 0 THEN CONCAT(ROUND(q.capacity_gb * 1024, 2), ' MiB')
         WHEN q.capacity_gb = 0 THEN '0 B' END AS vvol_capacity,
    CASE WHEN q.used_gb >= 1024 THEN CONCAT(ROUND(q.used_gb / 1024, 2), ' TiB')
         WHEN q.used_gb >= 1 THEN CONCAT(ROUND(q.used_gb, 2), ' GiB')
         WHEN q.used_gb > 0 THEN CONCAT(ROUND(q.used_gb * 1024, 2), ' MiB')
         WHEN q.used_gb = 0 THEN '0 B' END AS vvol_used,
    v.contact_emails,
    s.name AS share_or_export,
    s.type,
    s.comment AS share_comment,
    CASE WHEN s.access_config = '' THEN '(no host list set)'
         ELSE REPLACE(s.access_config, ';', ', ') END AS exposed_to
FROM nas_storage_pool p
JOIN nas_cluster c ON c.cluster_id = p.cluster_id
LEFT JOIN nas_filesystem f ON f.pool_id = p.pool_id
LEFT JOIN nas_evs e ON e.evs_id = f.evs_id
LEFT JOIN shares s ON s.fs_id = f.fs_id
LEFT JOIN nas_vvol v ON v.vvol_id = s.vvol_id
LEFT JOIN vvol_quotas q ON q.vvol_id = v.vvol_id
ORDER BY c.cluster_name, p.span_name, f.fs_name, s.type, s.name, v.vvol_name;
