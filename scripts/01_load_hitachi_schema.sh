#!/usr/bin/env bash
# 01_load_hitachi_schema.sh
# Loads the Hitachi Enterprise Storage Operations schema into a sandb database.
# Covers: 2 Data Centers, Hitachi VSP / RAIDCOM (CCI/HORCM), Cisco MDS SAN Fabrics,
#         Hitachi NAS (HNAS), Hitachi Content Platform (HCP) Classic, and Ops Change Log.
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
-- 2. Hitachi VSP / RAIDCOM / HORCM (Block Storage)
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
CREATE INDEX IF NOT EXISTS idx_vsp_repl_pvol ON vsp_replication_pairs (pvol_array_id, pvol_ldev_id);
CREATE INDEX IF NOT EXISTS idx_vsp_repl_svol ON vsp_replication_pairs (svol_array_id, svol_ldev_id);

-- =============================================================================
-- 3. Cisco MDS SAN Fabric (Switches, VSANs, FC Ports/Optics, Smart Zones)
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
-- 4. Hitachi NAS Platform (HNAS Clusters, EVSs, Spans & Filesystems)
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

CREATE TABLE IF NOT EXISTS hnas_spans_filesystems (
    fs_id                INTEGER PRIMARY KEY,
    cluster_id           INTEGER NOT NULL,
    evs_id               INTEGER NOT NULL,
    span_name            TEXT NOT NULL,
    fs_name              TEXT NOT NULL UNIQUE,
    capacity_tb          DOUBLE PRECISION NOT NULL,
    used_tb              DOUBLE PRECISION NOT NULL,
    dedup_enabled        BOOLEAN NOT NULL DEFAULT TRUE,
    snapshot_reserve_pct INTEGER NOT NULL DEFAULT 10,
    replication_policy   TEXT NOT NULL,
    dr_peer_fs_name      TEXT,
    nfs_export_count     INTEGER NOT NULL DEFAULT 0,
    smb_share_count      INTEGER NOT NULL DEFAULT 0,
    status               TEXT NOT NULL DEFAULT 'MOUNTED'
);
CREATE INDEX IF NOT EXISTS idx_hnas_fs_cluster ON hnas_spans_filesystems (cluster_id, evs_id);

-- =============================================================================
-- 5. Hitachi Content Platform (HCP) Classic (Object Storage)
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
    replication_link_name TEXT,
    peer_hcp_id           INTEGER,
    status                TEXT NOT NULL DEFAULT 'ACTIVE'
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_hcp_tenants_cluster_name ON hcp_tenants (hcp_id, tenant_name);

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
-- 6. Cross-Platform Storage Operations & Change Audit Log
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
