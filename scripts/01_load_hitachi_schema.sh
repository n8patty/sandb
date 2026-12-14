#!/usr/bin/env bash
# 01_load_hitachi_schema.sh
# Loads the Hitachi Enterprise Storage Operations schema into a sandb database.
# Covers 2 Data Centers across:
#   - Hitachi VSP / RAIDCOM / HORCM (Arrays, Pools, LDEVs, V-VOLs/HTI/VMware vVols,
#     FC Ports, Host Groups, Host HBA WWPNs, LUN Mappings, GAD/HUR Replication Pairs)
#   - Cisco MDS SAN Fabrics (Switches, VSANs, FC Ports/Optics, Smart Zones)
#   - Hitachi NAS / HNAS (Clusters, EVSs, Storage Pools/Spans, System Drives,
#     Filesystems, Virtual Volumes/ViVols, Quotas, CIFS/SMB Shares, NFS Exports)
#   - Hitachi Content Platform (HCP) Classic (Clusters, Tenants, Namespaces)
#   - Unified Cross-DC Replication Policies & Operations Change Log
#
# Usage:
#   ./scripts/01_load_hitachi_schema.sh [db_path]
# Example:
#   ./scripts/01_load_hitachi_schema.sh hitachi_storage.sdb

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
DB_PATH="${1:-${REPO_ROOT}/hitachi_storage.sdb}"

if [[ -x "${REPO_ROOT}/sandb" ]]; then
    SANDB_CMD=("${REPO_ROOT}/sandb")
else
    SANDB_CMD=(go run "${REPO_ROOT}/cmd/sandb")
fi

SQL_FILE="$(mktemp "${TMPDIR:-/tmp}/sandb_hitachi_schema.XXXXXX.sql")"
trap 'rm -f "${SQL_FILE}"' EXIT

cat <<'EOF' > "${SQL_FILE}"
-- =============================================================================
-- Hitachi Enterprise Storage Operations Schema (Dual Data Center)
-- Platforms: Hitachi VSP (RAIDCOM/HORCM), Cisco MDS, Hitachi NAS (HNAS),
--            Hitachi Content Platform (HCP) Classic
-- =============================================================================

-- 1. Data Centers
CREATE TABLE IF NOT EXISTS datacenters (
    dc_id            INTEGER PRIMARY KEY,
    dc_code          TEXT NOT NULL UNIQUE,
    name             TEXT NOT NULL,
    city             TEXT NOT NULL,
    state            TEXT NOT NULL,
    tier_level       TEXT NOT NULL,
    replication_role TEXT NOT NULL,
    ntp_server       TEXT NOT NULL,
    created_at       TIMESTAMP NOT NULL
);

-- =============================================================================
-- 2. Unified Cross-DC Replication Policies (VSP GAD/HUR/HTI, HNAS, HCP Classic)
-- =============================================================================

CREATE TABLE IF NOT EXISTS replication_policies (
    policy_id                 INTEGER PRIMARY KEY,
    policy_name               TEXT NOT NULL UNIQUE,
    platform                  TEXT NOT NULL,
    source_dc_id              INTEGER NOT NULL,
    target_dc_id              INTEGER NOT NULL,
    source_asset              TEXT NOT NULL,
    target_asset              TEXT NOT NULL,
    replication_mode          TEXT NOT NULL,
    schedule_cron_or_interval TEXT NOT NULL,
    rpo_target_seconds        INTEGER NOT NULL,
    rto_target_seconds        INTEGER NOT NULL,
    retention_days            INTEGER NOT NULL DEFAULT 0,
    bandwidth_limit_mbps      INTEGER NOT NULL DEFAULT 0,
    compression_enabled       BOOLEAN NOT NULL DEFAULT TRUE,
    encryption_in_transit     BOOLEAN NOT NULL DEFAULT TRUE,
    failover_mode             TEXT NOT NULL,
    last_run_status           TEXT NOT NULL DEFAULT 'HEALTHY',
    last_run_at               TIMESTAMP NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_repl_pol_platform ON replication_policies (platform, last_run_status);
CREATE INDEX IF NOT EXISTS idx_repl_pol_dcs ON replication_policies (source_dc_id, target_dc_id);

-- =============================================================================
-- 3. Hitachi VSP / RAIDCOM / HORCM (Block Storage, V-VOLs, Host Groups & Pairs)
-- =============================================================================

CREATE TABLE IF NOT EXISTS vsp_arrays (
    array_id          INTEGER PRIMARY KEY,
    dc_id             INTEGER NOT NULL,
    array_name        TEXT NOT NULL UNIQUE,
    model             TEXT NOT NULL,
    serial_number     INTEGER NOT NULL UNIQUE,
    microcode_version TEXT NOT NULL,
    horcm_inst        INTEGER NOT NULL,
    cmd_dev_ldev      TEXT NOT NULL,
    mgmt_ip           TEXT NOT NULL,
    total_raw_tb      DOUBLE PRECISION NOT NULL,
    usable_tb         DOUBLE PRECISION NOT NULL,
    status            TEXT NOT NULL DEFAULT 'ONLINE'
);
CREATE INDEX IF NOT EXISTS idx_vsp_arrays_dc ON vsp_arrays (dc_id);

CREATE TABLE IF NOT EXISTS vsp_pools (
    pool_id          INTEGER PRIMARY KEY,
    array_id         INTEGER NOT NULL,
    raidcom_pool_id  INTEGER NOT NULL,
    pool_name        TEXT NOT NULL,
    pool_type        TEXT NOT NULL,
    raid_level       TEXT NOT NULL,
    drive_type       TEXT NOT NULL,
    total_gb         DOUBLE PRECISION NOT NULL,
    used_gb          DOUBLE PRECISION NOT NULL,
    subscribed_gb    DOUBLE PRECISION NOT NULL,
    dedup_comp_ratio DOUBLE PRECISION NOT NULL DEFAULT 1.0,
    warning_pct      INTEGER NOT NULL DEFAULT 70,
    depletion_pct    INTEGER NOT NULL DEFAULT 80,
    status           TEXT NOT NULL DEFAULT 'NORMAL'
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_vsp_pools_array_pid ON vsp_pools (array_id, raidcom_pool_id);

CREATE TABLE IF NOT EXISTS vsp_ldevs (
    ldev_id           INTEGER PRIMARY KEY,
    array_id          INTEGER NOT NULL,
    pool_id           INTEGER,
    ldev_hex          TEXT NOT NULL,
    ldev_dec          INTEGER NOT NULL,
    ldev_label        TEXT NOT NULL,
    capacity_gb       DOUBLE PRECISION NOT NULL,
    used_gb           DOUBLE PRECISION NOT NULL DEFAULT 0.0,
    emulation         TEXT NOT NULL DEFAULT 'OPEN-V',
    provisioning_type TEXT NOT NULL,
    dedup_compression TEXT NOT NULL DEFAULT 'DISABLED',
    vsm_serial        INTEGER,
    vsm_ldev_hex      TEXT,
    status            TEXT NOT NULL DEFAULT 'NORMAL'
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_vsp_ldevs_array_hex ON vsp_ldevs (array_id, ldev_hex);
CREATE INDEX IF NOT EXISTS idx_vsp_ldevs_pool ON vsp_ldevs (pool_id);
CREATE INDEX IF NOT EXISTS idx_vsp_ldevs_vsm ON vsp_ldevs (vsm_serial, vsm_ldev_hex);

-- VSP V-VOLs: Hitachi Thin Image (HTI) snapshot V-VOLs & VMware vVols
CREATE TABLE IF NOT EXISTS vsp_vvols (
    vvol_id                INTEGER PRIMARY KEY,
    array_id               INTEGER NOT NULL,
    ldev_hex               TEXT NOT NULL,
    vvol_name              TEXT NOT NULL,
    vvol_type              TEXT NOT NULL,
    parent_ldev_id         INTEGER,
    hti_pool_id            INTEGER,
    snapshot_group_name    TEXT,
    mu_number              INTEGER,
    storage_container_name TEXT,
    protocol_endpoint_ldev TEXT,
    policy_id              INTEGER,
    capacity_gb            DOUBLE PRECISION NOT NULL,
    used_delta_gb          DOUBLE PRECISION NOT NULL DEFAULT 0.0,
    retention_hours        INTEGER NOT NULL DEFAULT 0,
    pair_status            TEXT NOT NULL DEFAULT 'PAIR',
    created_at             TIMESTAMP NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_vsp_vvols_array_hex ON vsp_vvols (array_id, ldev_hex);
CREATE INDEX IF NOT EXISTS idx_vsp_vvols_parent ON vsp_vvols (parent_ldev_id);
CREATE INDEX IF NOT EXISTS idx_vsp_vvols_type ON vsp_vvols (vvol_type, pair_status);

CREATE TABLE IF NOT EXISTS vsp_ports (
    port_id          INTEGER PRIMARY KEY,
    array_id         INTEGER NOT NULL,
    port_name        TEXT NOT NULL,
    wwpn             TEXT NOT NULL UNIQUE,
    port_attribute   TEXT NOT NULL,
    speed_gbps       INTEGER NOT NULL,
    fabric_side      TEXT NOT NULL,
    security_enabled BOOLEAN NOT NULL DEFAULT TRUE,
    status           TEXT NOT NULL DEFAULT 'ONLINE'
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_vsp_ports_array_name ON vsp_ports (array_id, port_name);

CREATE TABLE IF NOT EXISTS vsp_host_groups (
    hg_id             INTEGER PRIMARY KEY,
    array_id          INTEGER NOT NULL,
    port_id           INTEGER NOT NULL,
    gid               INTEGER NOT NULL,
    host_group_name   TEXT NOT NULL,
    host_mode         TEXT NOT NULL,
    host_mode_options TEXT NOT NULL,
    cluster_or_app    TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_vsp_hg_port_gid ON vsp_host_groups (port_id, gid);
CREATE INDEX IF NOT EXISTS idx_vsp_hg_array ON vsp_host_groups (array_id);

-- Host HBA WWPNs registered to VSP Host Groups (raidcom get hba_wwn)
CREATE TABLE IF NOT EXISTS vsp_host_wwpns (
    host_wwpn_id INTEGER PRIMARY KEY,
    array_id     INTEGER NOT NULL,
    hg_id        INTEGER NOT NULL,
    hba_wwpn     TEXT NOT NULL,
    wwn_nickname TEXT NOT NULL,
    host_fqdn    TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_vsp_hba_hg_wwpn ON vsp_host_wwpns (hg_id, hba_wwpn);
CREATE INDEX IF NOT EXISTS idx_vsp_hba_wwpn ON vsp_host_wwpns (hba_wwpn);

CREATE TABLE IF NOT EXISTS vsp_lun_mappings (
    mapping_id INTEGER PRIMARY KEY,
    array_id   INTEGER NOT NULL,
    hg_id      INTEGER NOT NULL,
    ldev_id    INTEGER NOT NULL,
    lun_id     INTEGER NOT NULL,
    mapped_at  TIMESTAMP NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_vsp_lun_hg_lun ON vsp_lun_mappings (hg_id, lun_id);
CREATE INDEX IF NOT EXISTS idx_vsp_lun_ldev ON vsp_lun_mappings (ldev_id);

CREATE TABLE IF NOT EXISTS vsp_replication_pairs (
    pair_id         INTEGER PRIMARY KEY,
    policy_id       INTEGER NOT NULL,
    pair_type       TEXT NOT NULL,
    copy_group_name TEXT NOT NULL,
    pair_name       TEXT NOT NULL,
    pvol_array_id   INTEGER NOT NULL,
    pvol_ldev_id    INTEGER NOT NULL,
    svol_array_id   INTEGER NOT NULL,
    svol_ldev_id    INTEGER NOT NULL,
    quorum_id       INTEGER,
    journal_id      INTEGER,
    fence_level     TEXT NOT NULL,
    pair_status     TEXT NOT NULL,
    rpo_seconds     INTEGER NOT NULL DEFAULT 0,
    last_sync_at    TIMESTAMP NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_vsp_repl_cg ON vsp_replication_pairs (copy_group_name, pair_status);
CREATE INDEX IF NOT EXISTS idx_vsp_repl_policy ON vsp_replication_pairs (policy_id);
CREATE INDEX IF NOT EXISTS idx_vsp_repl_pvol ON vsp_replication_pairs (pvol_array_id, pvol_ldev_id);
CREATE INDEX IF NOT EXISTS idx_vsp_repl_svol ON vsp_replication_pairs (svol_array_id, svol_ldev_id);

-- =============================================================================
-- 4. Cisco MDS SAN Fabric (Switches, VSANs, FC Ports/Optics, Smart Zones)
-- =============================================================================

CREATE TABLE IF NOT EXISTS mds_switches (
    switch_id        INTEGER PRIMARY KEY,
    dc_id            INTEGER NOT NULL,
    switch_name      TEXT NOT NULL UNIQUE,
    model            TEXT NOT NULL,
    serial_number    TEXT NOT NULL UNIQUE,
    nxos_version     TEXT NOT NULL,
    fabric_side      TEXT NOT NULL,
    mgmt_ip          TEXT NOT NULL,
    domain_id        INTEGER NOT NULL,
    principal_switch BOOLEAN NOT NULL DEFAULT FALSE,
    isl_peer_switch  TEXT,
    status           TEXT NOT NULL DEFAULT 'ONLINE'
);
CREATE INDEX IF NOT EXISTS idx_mds_switches_dc_fab ON mds_switches (dc_id, fabric_side);

CREATE TABLE IF NOT EXISTS mds_vsans (
    vsan_db_id           INTEGER PRIMARY KEY,
    switch_id            INTEGER NOT NULL,
    vsan_id              INTEGER NOT NULL,
    vsan_name            TEXT NOT NULL,
    purpose              TEXT NOT NULL,
    active_zoneset       TEXT NOT NULL,
    smart_zoning_enabled BOOLEAN NOT NULL DEFAULT TRUE,
    interop_mode         TEXT NOT NULL DEFAULT 'DEFAULT'
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_mds_vsans_sw_vsan ON mds_vsans (switch_id, vsan_id);

CREATE TABLE IF NOT EXISTS mds_fc_ports (
    fc_port_id       INTEGER PRIMARY KEY,
    switch_id        INTEGER NOT NULL,
    vsan_id          INTEGER NOT NULL,
    interface_name   TEXT NOT NULL,
    port_mode        TEXT NOT NULL,
    admin_speed_gbps INTEGER NOT NULL,
    oper_speed_gbps  INTEGER NOT NULL,
    connected_wwpn   TEXT,
    device_alias     TEXT NOT NULL,
    device_type      TEXT NOT NULL,
    tx_power_dbm     DOUBLE PRECISION,
    rx_power_dbm     DOUBLE PRECISION,
    crc_errors       INTEGER NOT NULL DEFAULT 0,
    link_resets      INTEGER NOT NULL DEFAULT 0,
    oper_status      TEXT NOT NULL DEFAULT 'UP'
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_mds_ports_sw_if ON mds_fc_ports (switch_id, interface_name);
CREATE INDEX IF NOT EXISTS idx_mds_ports_wwpn ON mds_fc_ports (connected_wwpn);
CREATE INDEX IF NOT EXISTS idx_mds_ports_crc ON mds_fc_ports (crc_errors DESC);

CREATE TABLE IF NOT EXISTS mds_zones (
    zone_id         INTEGER PRIMARY KEY,
    switch_id       INTEGER NOT NULL,
    vsan_id         INTEGER NOT NULL,
    zoneset_name    TEXT NOT NULL,
    zone_name       TEXT NOT NULL,
    zone_type       TEXT NOT NULL,
    initiator_alias TEXT NOT NULL,
    initiator_wwpn  TEXT NOT NULL,
    target_alias    TEXT NOT NULL,
    target_wwpn     TEXT NOT NULL,
    active_flag     BOOLEAN NOT NULL DEFAULT TRUE
);
CREATE INDEX IF NOT EXISTS idx_mds_zones_sw_vsan ON mds_zones (switch_id, vsan_id);
CREATE INDEX IF NOT EXISTS idx_mds_zones_target ON mds_zones (target_wwpn);

-- =============================================================================
-- 5. Hitachi NAS Platform (Clusters, EVSs, Storage Pools, SDs, Filesystems, ViVols, Quotas, CIFS, NFS)
-- =============================================================================

CREATE TABLE IF NOT EXISTS hnas_clusters (
    cluster_id           INTEGER PRIMARY KEY,
    dc_id                INTEGER NOT NULL,
    cluster_name         TEXT NOT NULL UNIQUE,
    model                TEXT NOT NULL,
    node_count           INTEGER NOT NULL,
    firmware_version     TEXT NOT NULL,
    smu_ip               TEXT NOT NULL,
    admin_ip             TEXT NOT NULL,
    backing_vsp_array_id INTEGER NOT NULL,
    status               TEXT NOT NULL DEFAULT 'ONLINE'
);
CREATE INDEX IF NOT EXISTS idx_hnas_clusters_dc ON hnas_clusters (dc_id);

CREATE TABLE IF NOT EXISTS hnas_evs (
    evs_id     INTEGER PRIMARY KEY,
    cluster_id INTEGER NOT NULL,
    evs_number INTEGER NOT NULL,
    evs_name   TEXT NOT NULL UNIQUE,
    service_ip TEXT NOT NULL,
    vlan_id    INTEGER NOT NULL,
    ad_domain  TEXT,
    protocols  TEXT NOT NULL,
    status     TEXT NOT NULL DEFAULT 'ONLINE'
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_hnas_evs_cl_num ON hnas_evs (cluster_id, evs_number);

-- HNAS Storage Pools (Spans: span-list)
CREATE TABLE IF NOT EXISTS hnas_storage_pools (
    pool_id              INTEGER PRIMARY KEY,
    cluster_id           INTEGER NOT NULL,
    span_name            TEXT NOT NULL,
    span_instance_id     INTEGER NOT NULL,
    backing_vsp_array_id INTEGER NOT NULL,
    tier_class           TEXT NOT NULL,
    stripe_sets_count    INTEGER NOT NULL DEFAULT 1,
    sd_count             INTEGER NOT NULL,
    chunk_size_mb        INTEGER NOT NULL DEFAULT 128,
    capacity_tb          DOUBLE PRECISION NOT NULL,
    allocated_tb         DOUBLE PRECISION NOT NULL,
    used_tb              DOUBLE PRECISION NOT NULL,
    free_tb              DOUBLE PRECISION NOT NULL,
    hdp_backed           BOOLEAN NOT NULL DEFAULT TRUE,
    auto_expand_enabled  BOOLEAN NOT NULL DEFAULT TRUE,
    confinement_status   TEXT NOT NULL DEFAULT 'UNCONFINED',
    status               TEXT NOT NULL DEFAULT 'HEALTHY'
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_hnas_pools_cl_name ON hnas_storage_pools (cluster_id, span_name);
CREATE INDEX IF NOT EXISTS idx_hnas_pools_vsp ON hnas_storage_pools (backing_vsp_array_id);

-- HNAS System Drives (SDs: sd-list, linking HNAS Storage Pools to backing VSP LDEVs)
CREATE TABLE IF NOT EXISTS hnas_system_drives (
    sd_id            INTEGER PRIMARY KEY,
    cluster_id       INTEGER NOT NULL,
    pool_id          INTEGER NOT NULL,
    sd_number        INTEGER NOT NULL,
    vsp_array_id     INTEGER NOT NULL,
    vsp_ldev_id      INTEGER NOT NULL,
    stripe_set_index INTEGER NOT NULL DEFAULT 0,
    capacity_gb      DOUBLE PRECISION NOT NULL,
    access_status    TEXT NOT NULL DEFAULT 'HEALTHY',
    licensed         BOOLEAN NOT NULL DEFAULT TRUE
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_hnas_sd_cl_num ON hnas_system_drives (cluster_id, sd_number);
CREATE INDEX IF NOT EXISTS idx_hnas_sd_pool ON hnas_system_drives (pool_id);
CREATE INDEX IF NOT EXISTS idx_hnas_sd_ldev ON hnas_system_drives (vsp_ldev_id);

-- HNAS Filesystems carved from HNAS Storage Pools (Spans)
CREATE TABLE IF NOT EXISTS hnas_filesystems (
    fs_id                 INTEGER PRIMARY KEY,
    cluster_id            INTEGER NOT NULL,
    evs_id                INTEGER NOT NULL,
    pool_id               INTEGER NOT NULL,
    fs_name               TEXT NOT NULL UNIQUE,
    capacity_tb           DOUBLE PRECISION NOT NULL,
    used_tb               DOUBLE PRECISION NOT NULL,
    block_size_kb         INTEGER NOT NULL DEFAULT 32,
    dedup_enabled         BOOLEAN NOT NULL DEFAULT TRUE,
    worm_enabled          BOOLEAN NOT NULL DEFAULT FALSE,
    snapshot_reserve_pct  INTEGER NOT NULL DEFAULT 10,
    replication_policy_id INTEGER,
    dr_peer_fs_name       TEXT,
    status                TEXT NOT NULL DEFAULT 'MOUNTED'
);
CREATE INDEX IF NOT EXISTS idx_hnas_fs_cluster ON hnas_filesystems (cluster_id, evs_id);
CREATE INDEX IF NOT EXISTS idx_hnas_fs_pool ON hnas_filesystems (pool_id);
CREATE INDEX IF NOT EXISTS idx_hnas_fs_policy ON hnas_filesystems (replication_policy_id);

-- HNAS Virtual Volumes (ViVols / V-VOLs)
CREATE TABLE IF NOT EXISTS hnas_virtual_volumes (
    vvol_id    INTEGER PRIMARY KEY,
    cluster_id INTEGER NOT NULL,
    evs_id     INTEGER NOT NULL,
    fs_id      INTEGER NOT NULL,
    vvol_name  TEXT NOT NULL,
    root_path  TEXT NOT NULL,
    status     TEXT NOT NULL DEFAULT 'ACTIVE',
    created_at TIMESTAMP NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_hnas_vvol_fs_name ON hnas_virtual_volumes (fs_id, vvol_name);
CREATE INDEX IF NOT EXISTS idx_hnas_vvol_cluster ON hnas_virtual_volumes (cluster_id, evs_id);

-- HNAS Quotas (Virtual Volume, User, and Group usage & file-count quotas)
CREATE TABLE IF NOT EXISTS hnas_quotas (
    quota_id               INTEGER PRIMARY KEY,
    cluster_id             INTEGER NOT NULL,
    evs_id                 INTEGER NOT NULL,
    fs_id                  INTEGER NOT NULL,
    vvol_id                INTEGER,
    quota_type             TEXT NOT NULL,
    target_name            TEXT NOT NULL,
    usage_limit_gb         DOUBLE PRECISION NOT NULL,
    usage_warning_pct      INTEGER NOT NULL DEFAULT 80,
    usage_severe_pct       INTEGER NOT NULL DEFAULT 90,
    usage_reset_pct        INTEGER NOT NULL DEFAULT 75,
    used_gb                DOUBLE PRECISION NOT NULL DEFAULT 0.0,
    file_count_limit       INTEGER NOT NULL DEFAULT 0,
    file_count_warning_pct INTEGER NOT NULL DEFAULT 80,
    file_count_used        INTEGER NOT NULL DEFAULT 0,
    hard_limit_enforced    BOOLEAN NOT NULL DEFAULT TRUE,
    log_events             BOOLEAN NOT NULL DEFAULT TRUE,
    status                 TEXT NOT NULL DEFAULT 'OK'
);
CREATE INDEX IF NOT EXISTS idx_hnas_quotas_fs_vvol ON hnas_quotas (fs_id, vvol_id);
CREATE INDEX IF NOT EXISTS idx_hnas_quotas_status ON hnas_quotas (status);

-- HNAS CIFS / SMB Shares
CREATE TABLE IF NOT EXISTS hnas_cifs_shares (
    share_id          INTEGER PRIMARY KEY,
    cluster_id        INTEGER NOT NULL,
    evs_id            INTEGER NOT NULL,
    fs_id             INTEGER NOT NULL,
    vvol_id           INTEGER,
    share_name        TEXT NOT NULL,
    fs_path           TEXT NOT NULL,
    comment           TEXT,
    abe_enabled       BOOLEAN NOT NULL DEFAULT TRUE,
    smb_encryption    TEXT NOT NULL DEFAULT 'DESIRED',
    offline_caching   TEXT NOT NULL DEFAULT 'MANUAL',
    show_snapshots    BOOLEAN NOT NULL DEFAULT TRUE,
    follow_symlinks   BOOLEAN NOT NULL DEFAULT FALSE,
    max_users         INTEGER NOT NULL DEFAULT 0,
    share_permissions TEXT NOT NULL,
    status            TEXT NOT NULL DEFAULT 'ACTIVE'
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_hnas_cifs_evs_name ON hnas_cifs_shares (evs_id, share_name);
CREATE INDEX IF NOT EXISTS idx_hnas_cifs_fs ON hnas_cifs_shares (fs_id, vvol_id);

-- HNAS NFS Exports / Shares
CREATE TABLE IF NOT EXISTS hnas_nfs_exports (
    export_id        INTEGER PRIMARY KEY,
    cluster_id       INTEGER NOT NULL,
    evs_id           INTEGER NOT NULL,
    fs_id            INTEGER NOT NULL,
    vvol_id          INTEGER,
    export_name      TEXT NOT NULL,
    export_path      TEXT NOT NULL,
    nfs_versions     TEXT NOT NULL DEFAULT 'NFSv3,NFSv4.1',
    access_config    TEXT NOT NULL,
    root_squash      BOOLEAN NOT NULL DEFAULT TRUE,
    security_flavors TEXT NOT NULL DEFAULT 'sys',
    show_snapshots   BOOLEAN NOT NULL DEFAULT TRUE,
    read_caching     BOOLEAN NOT NULL DEFAULT TRUE,
    status           TEXT NOT NULL DEFAULT 'ACTIVE'
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_hnas_nfs_evs_name ON hnas_nfs_exports (evs_id, export_name);
CREATE INDEX IF NOT EXISTS idx_hnas_nfs_fs ON hnas_nfs_exports (fs_id, vvol_id);

-- =============================================================================
-- 6. Hitachi Content Platform (HCP) Classic (Object Storage)
-- =============================================================================

CREATE TABLE IF NOT EXISTS hcp_clusters (
    hcp_id            INTEGER PRIMARY KEY,
    dc_id             INTEGER NOT NULL,
    cluster_name      TEXT NOT NULL UNIQUE,
    fqdn              TEXT NOT NULL UNIQUE,
    hcp_version       TEXT NOT NULL,
    node_model        TEXT NOT NULL,
    node_count        INTEGER NOT NULL,
    protection_level  TEXT NOT NULL,
    total_capacity_tb DOUBLE PRECISION NOT NULL,
    used_capacity_tb  DOUBLE PRECISION NOT NULL,
    object_count      INTEGER NOT NULL,
    mgmt_ip           TEXT NOT NULL,
    status            TEXT NOT NULL DEFAULT 'HEALTHY'
);
CREATE INDEX IF NOT EXISTS idx_hcp_clusters_dc ON hcp_clusters (dc_id);

CREATE TABLE IF NOT EXISTS hcp_tenants (
    tenant_id             INTEGER PRIMARY KEY,
    hcp_id                INTEGER NOT NULL,
    tenant_name           TEXT NOT NULL,
    hard_quota_tb         DOUBLE PRECISION NOT NULL,
    soft_quota_pct        INTEGER NOT NULL DEFAULT 85,
    used_tb               DOUBLE PRECISION NOT NULL,
    object_count          INTEGER NOT NULL,
    auth_type             TEXT NOT NULL,
    compliance_mode       TEXT NOT NULL,
    replication_policy_id INTEGER,
    peer_hcp_id           INTEGER,
    status                TEXT NOT NULL DEFAULT 'ACTIVE'
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_hcp_tenants_cluster_name ON hcp_tenants (hcp_id, tenant_name);
CREATE INDEX IF NOT EXISTS idx_hcp_tenants_policy ON hcp_tenants (replication_policy_id);

CREATE TABLE IF NOT EXISTS hcp_namespaces (
    namespace_id           INTEGER PRIMARY KEY,
    tenant_id              INTEGER NOT NULL,
    hcp_id                 INTEGER NOT NULL,
    namespace_name         TEXT NOT NULL,
    hard_quota_tb          DOUBLE PRECISION NOT NULL,
    used_tb                DOUBLE PRECISION NOT NULL,
    object_count           INTEGER NOT NULL,
    protocol_s3            BOOLEAN NOT NULL DEFAULT TRUE,
    protocol_hs3_rest      BOOLEAN NOT NULL DEFAULT TRUE,
    protocol_nfs           BOOLEAN NOT NULL DEFAULT FALSE,
    versioning_enabled     BOOLEAN NOT NULL DEFAULT TRUE,
    retention_default_days INTEGER NOT NULL DEFAULT 0,
    shredding_enabled      BOOLEAN NOT NULL DEFAULT FALSE,
    mqe_search_enabled     BOOLEAN NOT NULL DEFAULT TRUE,
    status                 TEXT NOT NULL DEFAULT 'ONLINE'
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_hcp_ns_tenant_name ON hcp_namespaces (tenant_id, namespace_name);
CREATE INDEX IF NOT EXISTS idx_hcp_ns_hcp ON hcp_namespaces (hcp_id);

-- =============================================================================
-- 7. Cross-Platform Storage Operations & Change Audit Log
-- =============================================================================

CREATE TABLE IF NOT EXISTS storage_change_log (
    change_id         INTEGER PRIMARY KEY AUTO_INCREMENT,
    dc_id             INTEGER NOT NULL,
    platform          TEXT NOT NULL,
    asset_name        TEXT NOT NULL,
    ticket_ref        TEXT NOT NULL,
    engineer          TEXT NOT NULL,
    command_or_action TEXT NOT NULL,
    severity          TEXT NOT NULL DEFAULT 'CHANGE',
    executed_at       TIMESTAMP NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_chg_platform_time ON storage_change_log (platform, executed_at DESC);
CREATE INDEX IF NOT EXISTS idx_chg_dc ON storage_change_log (dc_id);

CHECKPOINT;
SHOW TABLES;
EOF

echo "Loading Hitachi storage operations schema into: ${DB_PATH}"
"${SANDB_CMD[@]}" -db "${DB_PATH}" -f "${SQL_FILE}"
echo "Schema load complete."
