#!/usr/bin/env bash
# 02_seed_hitachi_data.sh
# Seeds the Enterprise Storage Operations schema in a sandb database with
# realistic dual-site inventory across:
#   - Sites (Ashburn VA / America/New_York & Phoenix AZ / America/Phoenix),
#     Servers & Physical FC HBAs
#   - Unified Replication Policies (Block GAD/HUR/HTI, NAS File Repl, Object Links)
#   - Block Storage (Hitachi VSP / RAIDCOM: Arrays, Pools, Volumes/LDEVs,
#     HORCM Instances [Mgmt, SI PVOL/SVOL, TrueCopy], V-VOLs, Ports,
#     Host Groups, Host-Group Server Members, Host HBA WWPNs, LUN Mappings, Pairs)
#   - SAN Fibre Channel Fabrics (Cisco MDS: Switches w/ ISL Peers, VSANs, Ports, Smart Zones)
#   - NAS / File Storage (Hitachi NAS: Clusters, EVSs, Storage Pools/Spans, System Drives,
#     Filesystems, Virtual Volumes/ViVols, Quotas, CIFS/SMB Shares, NFS Exports)
#   - Object Storage (HCP Classic: Clusters, Tenants, Namespaces)
#   - Operations & Change Audit Log (with site-local TIMESTAMPTZ queries)
#
# Usage:
#   ./scripts/02_seed_hitachi_data.sh [db_path]
# Example:
#   ./scripts/02_seed_hitachi_data.sh hitachi_storage.sdb

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
DB_PATH="${1:-${REPO_ROOT}/hitachi_storage.sdb}"

if [[ -n "${SANDB_BIN:-}" ]]; then
    SANDB_CMD=("${SANDB_BIN}")
elif [[ -x "${REPO_ROOT}/sandb" ]]; then
    SANDB_CMD=("${REPO_ROOT}/sandb")
else
    SANDB_CMD=(go run "${REPO_ROOT}/cmd/sandb")
fi

SQL_FILE="$(mktemp "${TMPDIR:-/tmp}/sandb_hitachi_seed.XXXXXX.sql")"
trap 'rm -f "${SQL_FILE}"' EXIT

cat <<'EOF' > "${SQL_FILE}"
SET TIME ZONE 'UTC';

BEGIN TRANSACTION;

-- =============================================================================
-- 1. Sites (2 Active/DR Peer Sites with IANA Timezones)
-- =============================================================================
INSERT INTO site (site_id, site_code, name, city, state, timezone, tier_level, replication_role, ntp_server, created_at) VALUES
    (1, 'DC1-EAST', 'Ashburn Primary Data Center',     'Ashburn', 'VA', 'America/New_York', 'TIER-4', 'PRIMARY', '10.10.0.10', '2024-01-15 00:00:00-05:00'),
    (2, 'DC2-WEST', 'Phoenix DR & Active Peer Center', 'Phoenix', 'AZ', 'America/Phoenix',  'TIER-4', 'DR_PEER', '10.20.0.10', '2024-01-15 00:00:00-07:00');

-- Servers & Physical FC HBAs
INSERT INTO server (server_id, site_id, hostname, fqdn, server_role, os_family, os_version, cluster_name, environment, mgmt_ip, owner_team, multipath_policy, status) VALUES
    (1, 1, 'esx01',       'esx01.dc1.corp.local',       'HYPERVISOR', 'VMWARE_ESXI',  '8.0 U3', 'VMware vSphere Metro Cluster', 'PROD', '10.10.100.11', 'Virtualization Ops', 'ROUND_ROBIN', 'ONLINE'),
    (2, 1, 'esx02',       'esx02.dc1.corp.local',       'HYPERVISOR', 'VMWARE_ESXI',  '8.0 U3', 'VMware vSphere Metro Cluster', 'PROD', '10.10.100.12', 'Virtualization Ops', 'ROUND_ROBIN', 'ONLINE'),
    (3, 1, 'ora01',       'ora01.dc1.corp.local',       'DATABASE',   'ORACLE_LINUX', '9.4',    'Oracle 19c ERP RAC',           'PROD', '10.10.110.21', 'ERP Database Team',  'HDLM',        'ONLINE'),
    (4, 1, 'ora02',       'ora02.dc1.corp.local',       'DATABASE',   'ORACLE_LINUX', '9.4',    'Oracle 19c ERP RAC',           'PROD', '10.10.110.22', 'ERP Database Team',  'HDLM',        'ONLINE'),
    (5, 1, 'hnas5300-n1', 'hnas5300-n1.dc1.corp.local', 'NAS_NODE',   'HNAS_OS',      '14.8',   'HNAS5300-DC1-CL01',            'PROD', '10.10.40.12',  'Storage Engineering','NATIVE',      'ONLINE'),
    (6, 2, 'esx01',       'esx01.dc2.corp.local',       'HYPERVISOR', 'VMWARE_ESXI',  '8.0 U3', 'VMware vSphere Metro Cluster', 'DR',   '10.20.100.11', 'Virtualization Ops', 'ROUND_ROBIN', 'ONLINE'),
    (7, 2, 'esx02',       'esx02.dc2.corp.local',       'HYPERVISOR', 'VMWARE_ESXI',  '8.0 U3', 'VMware vSphere Metro Cluster', 'DR',   '10.20.100.12', 'Virtualization Ops', 'ROUND_ROBIN', 'ONLINE'),
    (8, 2, 'ora01',       'ora01.dc2.corp.local',       'DATABASE',   'ORACLE_LINUX', '9.4',    'Oracle 19c ERP DR Standby',    'DR',   '10.20.110.21', 'ERP Database Team',  'HDLM',        'ONLINE'),
    (9, 2, 'hnas5300-n1', 'hnas5300-n1.dc2.corp.local', 'NAS_NODE',   'HNAS_OS',      '14.8',   'HNAS5300-DC2-CL01',            'DR',   '10.20.40.12',  'Storage Engineering','NATIVE',      'ONLINE');

INSERT INTO server_hba (hba_id, server_id, hba_slot, wwpn, wwnn, fabric_side, speed_gbps, vendor_model, status) VALUES
    (101, 1, 'PCIe-1-P0', '21:00:00:24:ff:11:aa:01', '20:00:00:24:ff:11:aa:01', 'FABRIC-A', 32, 'QLogic QLE2772',  'ONLINE'),
    (102, 1, 'PCIe-2-P0', '21:00:00:24:ff:11:aa:02', '20:00:00:24:ff:11:aa:02', 'FABRIC-B', 32, 'QLogic QLE2772',  'ONLINE'),
    (103, 2, 'PCIe-1-P0', '21:00:00:24:ff:11:aa:11', '20:00:00:24:ff:11:aa:11', 'FABRIC-A', 32, 'QLogic QLE2772',  'ONLINE'),
    (104, 2, 'PCIe-2-P0', '21:00:00:24:ff:11:aa:12', '20:00:00:24:ff:11:aa:12', 'FABRIC-B', 32, 'QLogic QLE2772',  'ONLINE'),
    (105, 3, 'PCIe-1-P0', '21:00:00:24:ff:11:bb:01', '20:00:00:24:ff:11:bb:01', 'FABRIC-A', 32, 'Emulex LPe35002', 'ONLINE'),
    (106, 4, 'PCIe-1-P0', '21:00:00:24:ff:11:bb:11', '20:00:00:24:ff:11:bb:11', 'FABRIC-A', 32, 'Emulex LPe35002', 'ONLINE'),
    (107, 4, 'PCIe-2-P0', '21:00:00:24:ff:11:bb:12', '20:00:00:24:ff:11:bb:12', 'FABRIC-B', 32, 'Emulex LPe35002', 'ONLINE'),
    (108, 5, 'FC-0',      '50:01:43:80:09:cc:01:00', '50:01:43:80:09:cc:01:ff', 'FABRIC-A', 32, 'Hitachi HNAS FC', 'ONLINE'),
    (109, 6, 'PCIe-1-P0', '21:00:00:24:ff:22:aa:01', '20:00:00:24:ff:22:aa:01', 'FABRIC-A', 32, 'QLogic QLE2772',  'ONLINE'),
    (110, 6, 'PCIe-2-P0', '21:00:00:24:ff:22:aa:02', '20:00:00:24:ff:22:aa:02', 'FABRIC-B', 32, 'QLogic QLE2772',  'ONLINE'),
    (111, 7, 'PCIe-1-P0', '21:00:00:24:ff:22:aa:11', '20:00:00:24:ff:22:aa:11', 'FABRIC-A', 32, 'QLogic QLE2772',  'ONLINE'),
    (112, 7, 'PCIe-2-P0', '21:00:00:24:ff:22:aa:12', '20:00:00:24:ff:22:aa:12', 'FABRIC-B', 32, 'QLogic QLE2772',  'ONLINE'),
    (113, 8, 'PCIe-1-P0', '21:00:00:24:ff:22:bb:01', '20:00:00:24:ff:22:bb:01', 'FABRIC-A', 32, 'Emulex LPe35002', 'ONLINE'),
    (114, 9, 'FC-0',      '50:01:43:80:09:dd:01:00', '50:01:43:80:09:dd:01:ff', 'FABRIC-A', 32, 'Hitachi HNAS FC', 'ONLINE');

-- =============================================================================
-- 2. Unified Cross-Site Replication Policies
-- =============================================================================
INSERT INTO replication_policy (
    policy_id, policy_name, platform, source_site_id, target_site_id,
    source_asset, target_asset, replication_mode, schedule_cron_or_interval,
    rpo_target_seconds, rto_target_seconds, retention_days, bandwidth_limit_mbps,
    compression_enabled, encryption_in_transit, failover_mode, last_run_status, last_run_at
) VALUES
    (10, 'POL_BLK_GAD_METRO_ZERO_RPO',   'BLOCK_GAD',        1, 2, 'VSP5600-DC1-01',    'VSP5600-DC2-01',    'SYNC_ACTIVE_ACTIVE', 'CONTINUOUS',  0,    60,    0,  0,     FALSE, TRUE, 'AUTOMATIC_QUORUM', 'HEALTHY', '2026-12-14T16:15:00Z'),
    (11, 'POL_BLK_HUR_TIER1_ERP_DR',     'BLOCK_HUR',        1, 2, 'VSP5600-DC1-01',    'VSP5600-DC2-01',    'ASYNC_CONTINUOUS',   'CONTINUOUS',  30,   900,   0,  10000, TRUE,  TRUE, 'MANUAL_DR',        'HEALTHY', '2026-12-14T16:14:48Z'),
    (12, 'POL_BLK_TC_K8S_SYNC_DR',       'BLOCK_TC',         1, 2, 'VSPE1090-DC1-02',   'VSPE1090-DC2-02',   'SYNC_ACTIVE_PASSIVE','CONTINUOUS',  0,    300,   0,  4000,  FALSE, TRUE, 'MANUAL_DR',        'HEALTHY', '2026-12-14T16:15:00Z'),
    (13, 'POL_BLK_HTI_ORA_HOURLY_SNAP',  'BLOCK_HTI',        1, 1, 'VSP5600-DC1-01',    'VSP5600-DC1-01',    'SCHEDULED_SNAPSHOT', '0 * * * *',   3600, 300,   7,  0,     FALSE, FALSE,'LOCAL_RESTORE',    'HEALTHY', '2026-12-14T16:00:00Z'),
    (18, 'POL_BLK_SI_ORA_NIGHTLY_CLONE', 'BLOCK_SI',         1, 1, 'VSP5600-DC1-01',    'VSP5600-DC1-01',    'SCHEDULED_SNAPSHOT', '0 2 * * *',   86400, 600,  1,  0,     FALSE, FALSE,'LOCAL_RESTORE',    'HEALTHY', '2026-12-14T07:00:00Z'),
    (14, 'POL_NAS_CORP_SMB_REPL_15M',    'NAS_FILE_REPL',    1, 2, 'HNAS5300-DC1-CL01', 'HNAS5300-DC2-CL01', 'SCHEDULED_SNAPSHOT', 'EVERY_15M',   900,  1800, 14,  5000,  TRUE,  TRUE, 'MANUAL_DR',        'HEALTHY', '2026-12-14T16:15:00Z'),
    (15, 'POL_NAS_ENG_NFS_REPL_1H',      'NAS_FILE_REPL',    1, 2, 'HNAS5300-DC1-CL01', 'HNAS5300-DC2-CL01', 'SCHEDULED_SNAPSHOT', '0 * * * *',   3600, 3600,  7,  4000,  TRUE,  TRUE, 'MANUAL_DR',        'HEALTHY', '2026-12-14T16:00:00Z'),
    (16, 'POL_OBJ_COMPLIANCE_BIDIR',     'OBJECT_LINK_REPL', 1, 2, 'HCP-DC1-PROD01',    'HCP-DC2-PROD01',    'BI_DIRECTIONAL',     'CONTINUOUS',  60,   300, 2555, 10000, TRUE,  TRUE, 'ACTIVE_ACTIVE',    'HEALTHY', '2026-12-14T16:14:55Z'),
    (17, 'POL_OBJ_ENTERPRISE_BIDIR',     'OBJECT_LINK_REPL', 1, 2, 'HCP-DC1-PROD01',    'HCP-DC2-PROD01',    'BI_DIRECTIONAL',     'CONTINUOUS',  300,  600,  365, 8000,  TRUE,  TRUE, 'ACTIVE_ACTIVE',    'HEALTHY', '2026-12-14T16:14:50Z');

-- =============================================================================
-- 3. Block Storage (Arrays, Pools, Volumes/LDEVs, V-VOLs, Ports, Host Groups, WWPNs, LUNs & Pairs)
-- =============================================================================
INSERT INTO block_array (array_id, site_id, array_name, vendor, model, serial_number, microcode_version, mgmt_ip, total_raw_tb, usable_tb, status) VALUES
    (101, 1, 'VSP5600-DC1-01',  'Hitachi', 'VSP 5600H', 531201, '90-09-21-00/00', '10.10.20.11', 1200.0, 860.0, 'ONLINE'),
    (102, 1, 'VSPE1090-DC1-02', 'Hitachi', 'VSP E1090', 714501, '93-07-23-80/00', '10.10.20.12',  480.0, 340.0, 'ONLINE'),
    (201, 2, 'VSP5600-DC2-01',  'Hitachi', 'VSP 5600H', 531202, '90-09-21-00/00', '10.20.20.11', 1200.0, 860.0, 'ONLINE'),
    (202, 2, 'VSPE1090-DC2-02', 'Hitachi', 'VSP E1090', 714502, '93-07-23-80/00', '10.20.20.12',  480.0, 340.0, 'ONLINE');

INSERT INTO block_pool (pool_id, array_id, array_pool_id, pool_name, pool_type, raid_level, drive_type, total_gb, used_gb, subscribed_gb, dedup_comp_ratio, warning_pct, depletion_pct, status) VALUES
    (1001, 101, 0, 'DC1_NVME_TIER0_HDP', 'HDP', 'RAID6-6D+2P',  'NVMe-SSD-15.3TB', 409600.0, 238400.0, 520000.0, 2.45, 70, 80, 'NORMAL'),
    (1002, 101, 1, 'DC1_HNAS_SD_HDP',    'HDP', 'RAID6-14D+2P', 'NVMe-SSD-15.3TB', 327680.0, 212992.0, 310000.0, 1.85, 75, 85, 'NORMAL'),
    (1004, 101, 2, 'DC1_HTI_SNAP_POOL',  'HTI', 'RAID6-6D+2P',  'NVMe-SSD-7.6TB',   65536.0,  18420.0, 140000.0, 1.00, 70, 85, 'NORMAL'),
    (1003, 102, 0, 'DC1_E1090_APP_HDP',  'HDP', 'RAID6-6D+2P',  'NVMe-SSD-7.6TB',  245760.0, 151200.0, 290000.0, 2.10, 70, 80, 'NORMAL'),
    (2001, 201, 0, 'DC2_NVME_TIER0_HDP', 'HDP', 'RAID6-6D+2P',  'NVMe-SSD-15.3TB', 409600.0, 241100.0, 520000.0, 2.42, 70, 80, 'NORMAL'),
    (2002, 201, 1, 'DC2_HNAS_SD_HDP',    'HDP', 'RAID6-14D+2P', 'NVMe-SSD-15.3TB', 327680.0, 208500.0, 310000.0, 1.82, 75, 85, 'NORMAL'),
    (2004, 201, 2, 'DC2_HTI_SNAP_POOL',  'HTI', 'RAID6-6D+2P',  'NVMe-SSD-7.6TB',   65536.0,  16100.0, 140000.0, 1.00, 70, 85, 'NORMAL'),
    (2003, 202, 0, 'DC2_E1090_DR_HDP',   'HDP', 'RAID6-6D+2P',  'NVMe-SSD-7.6TB',  245760.0, 148800.0, 290000.0, 2.08, 70, 80, 'NORMAL');

INSERT INTO block_volume (volume_id, array_id, pool_id, ldev_hex, ldev_dec, volume_label, capacity_gb, used_gb, emulation, provisioning_type, dedup_compression, vsm_serial, vsm_ldev_hex, status) VALUES
    -- DC1 VSP5600-DC1-01 Volumes (LDEVs)
    (10001, 101, 1001, '00:10:00', 4096, 'VMW_PROD_DS01_GAD',   16384.0, 11420.0, 'OPEN-V', 'DP-VOL',  'DEDUP_AND_COMP', 539999, '00:10:00', 'NORMAL'),
    (10002, 101, 1001, '00:10:01', 4097, 'VMW_PROD_DS02_GAD',   16384.0, 10890.0, 'OPEN-V', 'DP-VOL',  'DEDUP_AND_COMP', 539999, '00:10:01', 'NORMAL'),
    (10003, 101, 1001, '00:20:00', 8192, 'ORA_ERP_DATA01_HUR',  32768.0, 24500.0, 'OPEN-V', 'DP-VOL',  'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (10004, 101, 1001, '00:20:01', 8193, 'ORA_ERP_FRA01_HUR',   16384.0,  9800.0, 'OPEN-V', 'DP-VOL',  'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (10005, 101, 1001, '00:30:00', 12288,'HUR_JNL_01_DC1',       8192.0,  1450.0, 'OPEN-V', 'JOURNAL', 'DISABLED',       NULL,   NULL,       'NORMAL'),
    (10006, 101, 1002, '00:40:00', 16384,'HNAS_DC1_SPAN01_SD0', 65536.0, 48200.0, 'OPEN-V', 'HNAS-SD', 'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (10007, 101, 1002, '00:40:01', 16385,'HNAS_DC1_SPAN01_SD1', 65536.0, 47900.0, 'OPEN-V', 'HNAS-SD', 'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (10010, 101, 1002, '00:40:02', 16386,'HNAS_DC1_SPAN02_SD2', 65536.0, 38100.0, 'OPEN-V', 'HNAS-SD', 'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (10011, 101, 1002, '00:40:03', 16387,'HNAS_DC1_SPAN02_SD3', 65536.0, 37800.0, 'OPEN-V', 'HNAS-SD', 'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (10008, 101, NULL, '00:00:FF',  255, 'RAIDCOM_CMD_DEV_DC1',     0.05,    0.05,'OPEN-V', 'CMD-DEV', 'DISABLED',       NULL,   NULL,       'NORMAL'),
    (10009, 101, NULL, '00:60:00', 24576,'VMW_VVOL_PE_DC1',         0.01,    0.01,'OPEN-V', 'ALU-PE',  'DISABLED',       NULL,   NULL,       'NORMAL'),
    (10012, 101, 1001, '00:21:00', 8448, 'ORA_ERP_DATA01_SI_CLONE',32768.0,24500.0,'OPEN-V','DP-VOL',  'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    -- DC1 VSPE1090-DC1-02 Volumes
    (10101, 102, 1003, '00:50:00', 20480,'GAD_QUORUM_DISK_00',     12.0,    12.0, 'OPEN-V', 'QUORUM',  'DISABLED',       NULL,   NULL,       'NORMAL'),
    (10102, 102, 1003, '00:51:00', 20736,'K8S_PROD_CSI_01',      8192.0,  4900.0, 'OPEN-V', 'DP-VOL',  'DEDUP_AND_COMP', NULL,   NULL,       'NORMAL'),
    (10103, 102, NULL, '00:00:FE',  254, 'RAIDCOM_CMD_DEV_E1090_1', 0.05,    0.05,'OPEN-V', 'CMD-DEV', 'DISABLED',       NULL,   NULL,       'NORMAL'),
    -- DC2 VSP5600-DC2-01 Volumes
    (20001, 201, 2001, '00:10:00', 4096, 'VMW_PROD_DS01_GAD',   16384.0, 11420.0, 'OPEN-V', 'DP-VOL',  'DEDUP_AND_COMP', 539999, '00:10:00', 'NORMAL'),
    (20002, 201, 2001, '00:10:01', 4097, 'VMW_PROD_DS02_GAD',   16384.0, 10890.0, 'OPEN-V', 'DP-VOL',  'DEDUP_AND_COMP', 539999, '00:10:01', 'NORMAL'),
    (20003, 201, 2001, '00:20:00', 8192, 'ORA_ERP_DATA01_DR',   32768.0, 24500.0, 'OPEN-V', 'DP-VOL',  'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (20004, 201, 2001, '00:20:01', 8193, 'ORA_ERP_FRA01_DR',    16384.0,  9800.0, 'OPEN-V', 'DP-VOL',  'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (20005, 201, 2001, '00:30:00', 12288,'HUR_JNL_01_DC2',       8192.0,  1410.0, 'OPEN-V', 'JOURNAL', 'DISABLED',       NULL,   NULL,       'NORMAL'),
    (20006, 201, 2002, '00:40:00', 16384,'HNAS_DC2_SPAN01_SD0', 65536.0, 47100.0, 'OPEN-V', 'HNAS-SD', 'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (20007, 201, 2002, '00:40:01', 16385,'HNAS_DC2_SPAN01_SD1', 65536.0, 46950.0, 'OPEN-V', 'HNAS-SD', 'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (20010, 201, 2002, '00:40:02', 16386,'HNAS_DC2_SPAN02_SD2', 65536.0, 37400.0, 'OPEN-V', 'HNAS-SD', 'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (20011, 201, 2002, '00:40:03', 16387,'HNAS_DC2_SPAN02_SD3', 65536.0, 37200.0, 'OPEN-V', 'HNAS-SD', 'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (20008, 201, NULL, '00:00:FF',  255, 'RAIDCOM_CMD_DEV_DC2',     0.05,    0.05,'OPEN-V', 'CMD-DEV', 'DISABLED',       NULL,   NULL,       'NORMAL'),
    (20009, 201, NULL, '00:60:00', 24576,'VMW_VVOL_PE_DC2',         0.01,    0.01,'OPEN-V', 'ALU-PE',  'DISABLED',       NULL,   NULL,       'NORMAL'),
    -- DC2 VSPE1090-DC2-02 Volumes
    (20101, 202, 2003, '00:51:00', 20736,'K8S_DR_CSI_01',        8192.0,  4900.0, 'OPEN-V', 'DP-VOL',  'DEDUP_AND_COMP', NULL,   NULL,       'NORMAL'),
    (20102, 202, NULL, '00:00:FE',  254, 'RAIDCOM_CMD_DEV_E1090_2', 0.05,    0.05,'OPEN-V', 'CMD-DEV', 'DISABLED',       NULL,   NULL,       'NORMAL');

-- Block HORCM / CCI Instances: 1 Management + 2 ShadowImage (PVOL & SVOL) + 1 TrueCopy per Array
INSERT INTO block_horcm_instance (
    horcm_id, array_id, instance_number, horcm_type, instance_role,
    horcm_host, udp_port, poll_interval_ms, timeout_ms,
    cmd_dev_volume_id, cmd_dev_path, config_file, peer_horcm_id, status
) VALUES
    -- VSP5600-DC1-01 (array 101)
    (1100, 101, 100, 'MANAGEMENT',  'MANAGEMENT', 'cci01.dc1.corp.local', 11100, 1000, 3000, 10008, '\\.\IPCMD-10.10.20.11-31001', '/etc/horcm100.conf', NULL, 'RUNNING'),
    (1110, 101, 110, 'SHADOWIMAGE', 'PVOL',       'cci01.dc1.corp.local', 11110, 1000, 3000, 10008, '/dev/mapper/cmd_vsp5600_dc1', '/etc/horcm110.conf', 1111, 'RUNNING'),
    (1111, 101, 111, 'SHADOWIMAGE', 'SVOL',       'cci01.dc1.corp.local', 11111, 1000, 3000, 10008, '/dev/mapper/cmd_vsp5600_dc1', '/etc/horcm111.conf', 1110, 'RUNNING'),
    (1120, 101, 120, 'TRUECOPY',    'PVOL',       'cci01.dc1.corp.local', 11120, 1000, 3000, 10008, '/dev/mapper/cmd_vsp5600_dc1', '/etc/horcm120.conf', 2120, 'RUNNING'),
    -- VSPE1090-DC1-02 (array 102)
    (1200, 102, 101, 'MANAGEMENT',  'MANAGEMENT', 'cci01.dc1.corp.local', 11101, 1000, 3000, 10103, '\\.\IPCMD-10.10.20.12-31001', '/etc/horcm101.conf', NULL, 'RUNNING'),
    (1210, 102, 112, 'SHADOWIMAGE', 'PVOL',       'cci01.dc1.corp.local', 11112, 1000, 3000, 10103, '/dev/mapper/cmd_e1090_dc1',   '/etc/horcm112.conf', 1211, 'RUNNING'),
    (1211, 102, 113, 'SHADOWIMAGE', 'SVOL',       'cci01.dc1.corp.local', 11113, 1000, 3000, 10103, '/dev/mapper/cmd_e1090_dc1',   '/etc/horcm113.conf', 1210, 'RUNNING'),
    (1220, 102, 121, 'TRUECOPY',    'PVOL',       'cci01.dc1.corp.local', 11121, 1000, 3000, 10103, '/dev/mapper/cmd_e1090_dc1',   '/etc/horcm121.conf', 2220, 'RUNNING'),
    -- VSP5600-DC2-01 (array 201)
    (2100, 201, 200, 'MANAGEMENT',  'MANAGEMENT', 'cci01.dc2.corp.local', 11200, 1000, 3000, 20008, '\\.\IPCMD-10.20.20.11-31001', '/etc/horcm200.conf', NULL, 'RUNNING'),
    (2110, 201, 210, 'SHADOWIMAGE', 'PVOL',       'cci01.dc2.corp.local', 11210, 1000, 3000, 20008, '/dev/mapper/cmd_vsp5600_dc2', '/etc/horcm210.conf', 2111, 'RUNNING'),
    (2111, 201, 211, 'SHADOWIMAGE', 'SVOL',       'cci01.dc2.corp.local', 11211, 1000, 3000, 20008, '/dev/mapper/cmd_vsp5600_dc2', '/etc/horcm211.conf', 2110, 'RUNNING'),
    (2120, 201, 220, 'TRUECOPY',    'SVOL',       'cci01.dc2.corp.local', 11220, 1000, 3000, 20008, '/dev/mapper/cmd_vsp5600_dc2', '/etc/horcm220.conf', 1120, 'RUNNING'),
    -- VSPE1090-DC2-02 (array 202)
    (2200, 202, 201, 'MANAGEMENT',  'MANAGEMENT', 'cci01.dc2.corp.local', 11201, 1000, 3000, 20102, '\\.\IPCMD-10.20.20.12-31001', '/etc/horcm201.conf', NULL, 'RUNNING'),
    (2210, 202, 212, 'SHADOWIMAGE', 'PVOL',       'cci01.dc2.corp.local', 11212, 1000, 3000, 20102, '/dev/mapper/cmd_e1090_dc2',   '/etc/horcm212.conf', 2211, 'RUNNING'),
    (2211, 202, 213, 'SHADOWIMAGE', 'SVOL',       'cci01.dc2.corp.local', 11213, 1000, 3000, 20102, '/dev/mapper/cmd_e1090_dc2',   '/etc/horcm213.conf', 2210, 'RUNNING'),
    (2220, 202, 221, 'TRUECOPY',    'SVOL',       'cci01.dc2.corp.local', 11221, 1000, 3000, 20102, '/dev/mapper/cmd_e1090_dc2',   '/etc/horcm221.conf', 1220, 'RUNNING');

-- Block V-VOLs: HTI Snapshot V-VOLs & VMware vVols
INSERT INTO block_vvol (
    vvol_id, array_id, ldev_hex, vvol_name, vvol_type, parent_volume_id, pool_id,
    snapshot_group_name, mu_number, storage_container_name, protocol_endpoint_ldev,
    policy_id, capacity_gb, used_delta_gb, retention_hours, pair_status, created_at
) VALUES
    (15001, 101, '00:70:00', 'VVOL_HTI_ORA_DATA_H00', 'HTI_SNAPSHOT',       10003, 1004, 'SG_ORA_ERP_HOURLY', 0, NULL,               NULL,      13, 32768.0, 412.5, 168, 'PSUS', '2026-12-14 10:00:00-05:00'),
    (15002, 101, '00:70:01', 'VVOL_HTI_ORA_DATA_H01', 'HTI_SNAPSHOT',       10003, 1004, 'SG_ORA_ERP_HOURLY', 1, NULL,               NULL,      13, 32768.0, 198.2, 168, 'PAIR', '2026-12-14 11:00:00-05:00'),
    (15003, 101, '00:70:02', 'VVOL_HTI_ORA_FRA_H01',  'HTI_SNAPSHOT',       10004, 1004, 'SG_ORA_ERP_HOURLY', 0, NULL,               NULL,      13, 16384.0, 104.8, 168, 'PAIR', '2026-12-14 11:00:00-05:00'),
    (15004, 101, '00:80:01', 'vvol_sqlprod01_cfg',    'VMWARE_VVOL_CONFIG', NULL,  1001, NULL,               NULL,'SC_VSP5600_DC1', '00:60:00', 10,     4.0,   0.4,   0, 'PAIR', '2026-08-20T10:15:00Z'),
    (15005, 101, '00:80:02', 'vvol_sqlprod01_data',   'VMWARE_VVOL_DATA',   NULL,  1001, NULL,               NULL,'SC_VSP5600_DC1', '00:60:00', 10,  4096.0, 2810.0,  0, 'PAIR', '2026-08-20T10:15:05Z'),
    (15006, 201, '00:70:00', 'VVOL_HTI_ORA_DR_TEST',  'HTI_SNAPSHOT',       20003, 2004, 'SG_ORA_DR_VERIFY',  0, NULL,               NULL,      13, 32768.0, 620.0,  72, 'PSUS', '2026-12-14 05:00:00-07:00'),
    (15007, 201, '00:80:02', 'vvol_sqlprod01_data_dr','VMWARE_VVOL_DATA',   NULL,  2001, NULL,               NULL,'SC_VSP5600_DC2', '00:60:00', 10,  4096.0, 2810.0,  0, 'PAIR', '2026-08-20T10:15:10Z');

INSERT INTO block_port (port_id, array_id, port_name, wwpn, port_attribute, speed_gbps, fabric_side, security_enabled, status) VALUES
    (1101, 101, 'CL1-A', '50:06:0e:80:08:1a:2b:00', 'TAR', 32, 'FABRIC-A', TRUE, 'ONLINE'),
    (1102, 101, 'CL2-A', '50:06:0e:80:08:1a:2b:10', 'TAR', 32, 'FABRIC-B', TRUE, 'ONLINE'),
    (1103, 101, 'CL1-B', '50:06:0e:80:08:1a:2b:01', 'TAR', 32, 'FABRIC-A', TRUE, 'ONLINE'),
    (1104, 101, 'CL2-B', '50:06:0e:80:08:1a:2b:11', 'TAR', 32, 'FABRIC-B', TRUE, 'ONLINE'),
    (1105, 101, 'CL3-A', '50:06:0e:80:08:1a:2b:20', 'MCU', 32, 'FABRIC-A', TRUE, 'ONLINE'),
    (1106, 101, 'CL4-A', '50:06:0e:80:08:1a:2b:30', 'MCU', 32, 'FABRIC-B', TRUE, 'ONLINE'),
    (1201, 102, 'CL1-A', '50:06:0e:80:13:45:01:00', 'TAR', 32, 'FABRIC-A', TRUE, 'ONLINE'),
    (1202, 102, 'CL2-A', '50:06:0e:80:13:45:01:10', 'TAR', 32, 'FABRIC-B', TRUE, 'ONLINE'),
    (2101, 201, 'CL1-A', '50:06:0e:80:08:2c:3d:00', 'TAR', 32, 'FABRIC-A', TRUE, 'ONLINE'),
    (2102, 201, 'CL2-A', '50:06:0e:80:08:2c:3d:10', 'TAR', 32, 'FABRIC-B', TRUE, 'ONLINE'),
    (2103, 201, 'CL1-B', '50:06:0e:80:08:2c:3d:01', 'TAR', 32, 'FABRIC-A', TRUE, 'ONLINE'),
    (2104, 201, 'CL2-B', '50:06:0e:80:08:2c:3d:11', 'TAR', 32, 'FABRIC-B', TRUE, 'ONLINE'),
    (2105, 201, 'CL3-A', '50:06:0e:80:08:2c:3d:20', 'RCU', 32, 'FABRIC-A', TRUE, 'ONLINE'),
    (2106, 201, 'CL4-A', '50:06:0e:80:08:2c:3d:30', 'RCU', 32, 'FABRIC-B', TRUE, 'ONLINE'),
    (2201, 202, 'CL1-A', '50:06:0e:80:13:45:02:00', 'TAR', 32, 'FABRIC-A', TRUE, 'ONLINE'),
    (2202, 202, 'CL2-A', '50:06:0e:80:13:45:02:10', 'TAR', 32, 'FABRIC-B', TRUE, 'ONLINE');

INSERT INTO block_host_group (hg_id, array_id, port_id, gid, host_group_name, host_mode, host_mode_options, cluster_or_app) VALUES
    (3001, 101, 1101, 10, 'ESX_PROD_CL01_DC1', 'VMWARE_EX',  '54,63,114', 'VMware vSphere Metro Cluster'),
    (3002, 101, 1102, 10, 'ESX_PROD_CL01_DC1', 'VMWARE_EX',  '54,63,114', 'VMware vSphere Metro Cluster'),
    (3003, 101, 1101, 20, 'ORA_ERP_RAC_DC1',   'LINUX/IRIX', '2,13,22',   'Oracle 19c ERP RAC'),
    (3009, 101, 1102, 20, 'ORA_ERP_RAC_DC1',   'LINUX/IRIX', '2,13,22',   'Oracle 19c ERP RAC'),
    (3004, 101, 1103, 30, 'HNAS5300_DC1_CL01', 'LINUX/IRIX', '2,54',      'Hitachi NAS DC1 Backend'),
    (3005, 201, 2101, 10, 'ESX_PROD_CL01_DC2', 'VMWARE_EX',  '54,63,114', 'VMware vSphere Metro Cluster'),
    (3006, 201, 2102, 10, 'ESX_PROD_CL01_DC2', 'VMWARE_EX',  '54,63,114', 'VMware vSphere Metro Cluster'),
    (3007, 201, 2101, 20, 'ORA_ERP_RAC_DC2',   'LINUX/IRIX', '2,13,22',   'Oracle 19c ERP DR Standby'),
    (3008, 201, 2103, 30, 'HNAS5300_DC2_CL01', 'LINUX/IRIX', '2,54',      'Hitachi NAS DC2 Backend');

-- Servers connected to each Block Host Group
INSERT INTO block_host_group_server (array_id, hg_id, server_id) VALUES
    -- DC1 VSP5600-DC1-01
    (101, 3001, 1), (101, 3001, 2), -- ESX_PROD_CL01_DC1 on CL1-A (Fabric-A)
    (101, 3002, 1), (101, 3002, 2), -- ESX_PROD_CL01_DC1 on CL2-A (Fabric-B)
    (101, 3003, 3), (101, 3003, 4), -- ORA_ERP_RAC_DC1   on CL1-A (Fabric-A): ora01 + ora02
    (101, 3009, 4),                 -- ORA_ERP_RAC_DC1   on CL2-A (Fabric-B): ora02 only (ora01 is single-path!)
    (101, 3004, 5),                 -- HNAS5300_DC1_CL01 on CL1-B
    -- DC2 VSP5600-DC2-01
    (201, 3005, 6), (201, 3005, 7), -- ESX_PROD_CL01_DC2 on CL1-A (Fabric-A)
    (201, 3006, 6), (201, 3006, 7), -- ESX_PROD_CL01_DC2 on CL2-A (Fabric-B)
    (201, 3007, 8),                 -- ORA_ERP_RAC_DC2   on CL1-A (Fabric-A)
    (201, 3008, 9);                 -- HNAS5300_DC2_CL01 on CL1-B

INSERT INTO block_host_wwpn (host_wwpn_id, array_id, hg_id, server_id, hba_id, hba_wwpn, wwn_nickname) VALUES
    (3501, 101, 3001, 1, 101, '21:00:00:24:ff:11:aa:01', 'ESX01_DC1_HBA0'),
    (3502, 101, 3002, 1, 102, '21:00:00:24:ff:11:aa:02', 'ESX01_DC1_HBA1'),
    (3507, 101, 3001, 2, 103, '21:00:00:24:ff:11:aa:11', 'ESX02_DC1_HBA0'),
    (3508, 101, 3002, 2, 104, '21:00:00:24:ff:11:aa:12', 'ESX02_DC1_HBA1'),
    (3503, 101, 3003, 3, 105, '21:00:00:24:ff:11:bb:01', 'ORA01_DC1_HBA0'),
    (3509, 101, 3003, 4, 106, '21:00:00:24:ff:11:bb:11', 'ORA02_DC1_HBA0'),
    (3510, 101, 3009, 4, 107, '21:00:00:24:ff:11:bb:12', 'ORA02_DC1_HBA1'),
    (3504, 101, 3004, 5, 108, '50:01:43:80:09:cc:01:00', 'HNAS5300_DC1_FC0'),
    (3505, 201, 3005, 6, 109, '21:00:00:24:ff:22:aa:01', 'ESX01_DC2_HBA0'),
    (3511, 201, 3006, 6, 110, '21:00:00:24:ff:22:aa:02', 'ESX01_DC2_HBA1'),
    (3512, 201, 3005, 7, 111, '21:00:00:24:ff:22:aa:11', 'ESX02_DC2_HBA0'),
    (3513, 201, 3006, 7, 112, '21:00:00:24:ff:22:aa:12', 'ESX02_DC2_HBA1'),
    (3514, 201, 3007, 8, 113, '21:00:00:24:ff:22:bb:01', 'ORA01_DC2_HBA0'),
    (3506, 201, 3008, 9, 114, '50:01:43:80:09:dd:01:00', 'HNAS5300_DC2_FC0');

INSERT INTO block_lun_mapping (mapping_id, array_id, hg_id, volume_id, lun_id, mapped_at) VALUES
    (4001, 101, 3001, 10001, 0,   '2025-03-10T14:00:00Z'),
    (4002, 101, 3001, 10002, 1,   '2025-03-10T14:02:00Z'),
    (4003, 101, 3001, 10009, 250, '2026-08-20T10:00:00Z'),
    (4004, 101, 3002, 10001, 0,   '2025-03-10T14:05:00Z'),
    (4005, 101, 3002, 10002, 1,   '2025-03-10T14:06:00Z'),
    (4006, 101, 3003, 10003, 0,   '2025-04-02T09:15:00Z'),
    (4007, 101, 3003, 10004, 1,   '2025-04-02T09:16:00Z'),
    (4023, 101, 3009, 10003, 0,   '2025-04-02T09:17:00Z'),
    (4024, 101, 3009, 10004, 1,   '2025-04-02T09:18:00Z'),
    (4008, 101, 3004, 10006, 0,   '2025-02-18T11:30:00Z'),
    (4009, 101, 3004, 10007, 1,   '2025-02-18T11:32:00Z'),
    (4019, 101, 3004, 10010, 2,   '2025-02-18T11:34:00Z'),
    (4020, 101, 3004, 10011, 3,   '2025-02-18T11:36:00Z'),
    (4010, 201, 3005, 20001, 0,   '2025-03-10T14:10:00Z'),
    (4011, 201, 3005, 20002, 1,   '2025-03-10T14:12:00Z'),
    (4012, 201, 3005, 20009, 250, '2026-08-20T10:05:00Z'),
    (4013, 201, 3006, 20001, 0,   '2025-03-10T14:15:00Z'),
    (4014, 201, 3006, 20002, 1,   '2025-03-10T14:16:00Z'),
    (4015, 201, 3007, 20003, 0,   '2025-04-02T09:20:00Z'),
    (4016, 201, 3007, 20004, 1,   '2025-04-02T09:22:00Z'),
    (4017, 201, 3008, 20006, 0,   '2025-02-18T11:45:00Z'),
    (4018, 201, 3008, 20007, 1,   '2025-02-18T11:47:00Z'),
    (4021, 201, 3008, 20010, 2,   '2025-02-18T11:49:00Z'),
    (4022, 201, 3008, 20011, 3,   '2025-02-18T11:51:00Z');

INSERT INTO block_replication_pair (pair_id, policy_id, pair_type, copy_group_name, pair_name, pvol_array_id, pvol_volume_id, pvol_horcm_id, svol_array_id, svol_volume_id, svol_horcm_id, quorum_id, journal_id, fence_level, pair_status, rpo_seconds, last_sync_at) VALUES
    (5001, 10, 'GAD', 'CG_VMW_PROD_GAD', 'vmw_ds01',  101, 10001, 1120, 201, 20001, 2120, 0,    NULL, 'NEVER', 'PAIR', 0,  '2026-12-14T16:15:00Z'),
    (5002, 10, 'GAD', 'CG_VMW_PROD_GAD', 'vmw_ds02',  101, 10002, 1120, 201, 20002, 2120, 0,    NULL, 'NEVER', 'PAIR', 0,  '2026-12-14T16:15:00Z'),
    (5003, 11, 'HUR', 'CG_ORA_ERP_HUR',  'ora_dat1',  101, 10003, 1120, 201, 20003, 2120, NULL, 1,    'ASYNC', 'PAIR', 12, '2026-12-14T16:14:48Z'),
    (5004, 11, 'HUR', 'CG_ORA_ERP_HUR',  'ora_fra1',  101, 10004, 1120, 201, 20004, 2120, NULL, 1,    'ASYNC', 'PAIR', 14, '2026-12-14T16:14:46Z'),
    (5005, 12, 'TC',  'CG_K8S_SYNC_TC',  'k8s_vol1',  102, 10102, 1220, 202, 20101, 2220, NULL, NULL, 'DATA',  'PAIR', 0,  '2026-12-14T16:15:00Z'),
    (5006, 18, 'SI',  'CG_ORA_ERP_SI',   'ora_clone', 101, 10003, 1110, 101, 10012, 1111, NULL, NULL, 'NEVER', 'PSUS', 0,  '2026-12-14T07:00:00Z');

-- =============================================================================
-- 4. SAN Fibre Channel Fabric (Cisco MDS Switches w/ Mutual ISL Peer FKs, VSANs, Ports & Zones)
-- =============================================================================
INSERT INTO san_switch (switch_id, site_id, switch_name, vendor, model, serial_number, os_version, fabric_side, mgmt_ip, domain_id, principal_switch, isl_peer_switch_id, status) VALUES
    (601, 1, 'MDS9710-DC1-FAB-A', 'Cisco', 'MDS 9710', 'JAE24120A01', '9.4(2a)', 'FABRIC-A', '10.10.30.11', 11, TRUE,  603, 'ONLINE'),
    (602, 1, 'MDS9710-DC1-FAB-B', 'Cisco', 'MDS 9710', 'JAE24120B02', '9.4(2a)', 'FABRIC-B', '10.10.30.12', 12, TRUE,  604, 'ONLINE'),
    (603, 2, 'MDS9710-DC2-FAB-A', 'Cisco', 'MDS 9710', 'JAE24180A01', '9.4(2a)', 'FABRIC-A', '10.20.30.11', 21, FALSE, 601, 'ONLINE'),
    (604, 2, 'MDS9710-DC2-FAB-B', 'Cisco', 'MDS 9710', 'JAE24180B02', '9.4(2a)', 'FABRIC-B', '10.20.30.12', 22, FALSE, 602, 'ONLINE');

INSERT INTO san_vsan (vsan_db_id, switch_id, vsan_id, vsan_name, purpose, active_zoneset, smart_zoning_enabled, interop_mode) VALUES
    (6101, 601, 101, 'VSAN101_DC1_PROD_A', 'PROD_BLOCK',        'ZS_DC1_VSAN101_202612', TRUE, 'DEFAULT'),
    (6102, 601, 111, 'VSAN111_DC1_NAS_A',  'NAS_BACKEND',       'ZS_DC1_VSAN111_202611', TRUE, 'DEFAULT'),
    (6103, 601, 301, 'VSAN301_REPL_FAB_A', 'ARRAY_REPLICATION', 'ZS_REPL_VSAN301_202612',TRUE, 'DEFAULT'),
    (6104, 602, 102, 'VSAN102_DC1_PROD_B', 'PROD_BLOCK',        'ZS_DC1_VSAN102_202612', TRUE, 'DEFAULT'),
    (6105, 602, 302, 'VSAN302_REPL_FAB_B', 'ARRAY_REPLICATION', 'ZS_REPL_VSAN302_202612',TRUE, 'DEFAULT'),
    (6106, 603, 201, 'VSAN201_DC2_PROD_A', 'PROD_BLOCK',        'ZS_DC2_VSAN201_202612', TRUE, 'DEFAULT'),
    (6107, 603, 211, 'VSAN211_DC2_NAS_A',  'NAS_BACKEND',       'ZS_DC2_VSAN211_202611', TRUE, 'DEFAULT'),
    (6108, 603, 301, 'VSAN301_REPL_FAB_A', 'ARRAY_REPLICATION', 'ZS_REPL_VSAN301_202612',TRUE, 'DEFAULT'),
    (6109, 604, 202, 'VSAN202_DC2_PROD_B', 'PROD_BLOCK',        'ZS_DC2_VSAN202_202612', TRUE, 'DEFAULT'),
    (6110, 604, 302, 'VSAN302_REPL_FAB_B', 'ARRAY_REPLICATION', 'ZS_REPL_VSAN302_202612',TRUE, 'DEFAULT');

INSERT INTO san_fc_port (fc_port_id, switch_id, vsan_id, interface_name, port_mode, admin_speed_gbps, oper_speed_gbps, connected_wwpn, device_alias, device_type, tx_power_dbm, rx_power_dbm, crc_errors, link_resets, oper_status) VALUES
    (6201, 601, 101, 'fc1/1',  'F',  32, 32, '50:06:0e:80:08:1a:2b:00', 'VSP5600_DC1_CL1A', 'BLOCK_TARGET', -1.8, -2.1,  0, 0, 'UP'),
    (6202, 601, 101, 'fc1/10', 'F',  32, 32, '21:00:00:24:ff:11:aa:01', 'ESX01_DC1_HBA0',   'HOST_HBA',     -2.1, -2.6,  0, 0, 'UP'),
    (6203, 601, 101, 'fc1/11', 'F',  32, 32, '21:00:00:24:ff:11:bb:01', 'ORA01_DC1_HBA0',   'HOST_HBA',     -2.4, -7.8, 19, 2, 'UP'),
    (6204, 601, 111, 'fc2/1',  'F',  32, 32, '50:06:0e:80:08:1a:2b:01', 'VSP5600_DC1_CL1B', 'BLOCK_TARGET', -1.7, -2.0,  0, 0, 'UP'),
    (6205, 601, 111, 'fc2/2',  'F',  32, 32, '50:01:43:80:09:cc:01:00', 'HNAS5300_DC1_FC0', 'NAS_PORT',     -1.9, -2.3,  0, 0, 'UP'),
    (6206, 601, 301, 'fc3/1',  'F',  32, 32, '50:06:0e:80:08:1a:2b:20', 'VSP5600_DC1_CL3A', 'BLOCK_RCU',    -1.6, -2.2,  0, 0, 'UP'),
    (6207, 601, 301, 'fc8/1',  'TE', 32, 32, '20:01:8c:60:4f:aa:01:00', 'ISL_DC1_TO_DC2_A', 'ISL_PEER',     -0.9, -3.4,  0, 0, 'UP'),
    (6208, 602, 102, 'fc1/1',  'F',  32, 32, '50:06:0e:80:08:1a:2b:10', 'VSP5600_DC1_CL2A', 'BLOCK_TARGET', -1.8, -2.2,  0, 0, 'UP'),
    (6209, 602, 102, 'fc1/10', 'F',  32, 32, '21:00:00:24:ff:11:aa:02', 'ESX01_DC1_HBA1',   'HOST_HBA',     -2.0, -2.5,  0, 0, 'UP'),
    (6210, 603, 201, 'fc1/1',  'F',  32, 32, '50:06:0e:80:08:2c:3d:00', 'VSP5600_DC2_CL1A', 'BLOCK_TARGET', -1.9, -2.3,  0, 0, 'UP'),
    (6211, 603, 201, 'fc1/10', 'F',  32, 32, '21:00:00:24:ff:22:aa:01', 'ESX01_DC2_HBA0',   'HOST_HBA',     -2.2, -2.7,  0, 0, 'UP'),
    (6212, 603, 301, 'fc3/1',  'F',  32, 32, '50:06:0e:80:08:2c:3d:20', 'VSP5600_DC2_CL3A', 'BLOCK_RCU',    -1.7, -2.4,  0, 0, 'UP'),
    (6213, 603, 301, 'fc8/1',  'TE', 32, 32, '20:01:8c:60:4f:bb:01:00', 'ISL_DC2_TO_DC1_A', 'ISL_PEER',     -1.0, -3.5,  0, 0, 'UP'),
    (6214, 604, 202, 'fc1/1',  'F',  32, 32, '50:06:0e:80:08:2c:3d:10', 'VSP5600_DC2_CL2A', 'BLOCK_TARGET', -2.0, -8.4, 34, 4, 'UP');

INSERT INTO san_zone (zone_id, switch_id, vsan_id, zoneset_name, zone_name, zone_type, initiator_alias, initiator_wwpn, target_alias, target_wwpn, active_flag) VALUES
    (6301, 601, 101, 'ZS_DC1_VSAN101_202612', 'SZ_ESX_PROD_DC1_VSP5600_A', 'SMART_ZONE', 'ESX01_DC1_HBA0',   '21:00:00:24:ff:11:aa:01', 'VSP5600_DC1_CL1A', '50:06:0e:80:08:1a:2b:00', TRUE),
    (6302, 601, 101, 'ZS_DC1_VSAN101_202612', 'SZ_ORA_ERP_DC1_VSP5600_A',  'SMART_ZONE', 'ORA01_DC1_HBA0',   '21:00:00:24:ff:11:bb:01', 'VSP5600_DC1_CL1A', '50:06:0e:80:08:1a:2b:00', TRUE),
    (6303, 601, 111, 'ZS_DC1_VSAN111_202611', 'SZ_HNAS_DC1_VSP5600_A',     'SMART_ZONE', 'HNAS5300_DC1_FC0', '50:01:43:80:09:cc:01:00', 'VSP5600_DC1_CL1B', '50:06:0e:80:08:1a:2b:01', TRUE),
    (6304, 601, 301, 'ZS_REPL_VSAN301_202612','Z_REPL_VSP5600_DC1_DC2_A',  'ARRAY_REPL', 'VSP5600_DC1_CL3A', '50:06:0e:80:08:1a:2b:20', 'VSP5600_DC2_CL3A', '50:06:0e:80:08:2c:3d:20', TRUE),
    (6305, 602, 102, 'ZS_DC1_VSAN102_202612', 'SZ_ESX_PROD_DC1_VSP5600_B', 'SMART_ZONE', 'ESX01_DC1_HBA1',   '21:00:00:24:ff:11:aa:02', 'VSP5600_DC1_CL2A', '50:06:0e:80:08:1a:2b:10', TRUE),
    (6306, 603, 201, 'ZS_DC2_VSAN201_202612', 'SZ_ESX_PROD_DC2_VSP5600_A', 'SMART_ZONE', 'ESX01_DC2_HBA0',   '21:00:00:24:ff:22:aa:01', 'VSP5600_DC2_CL1A', '50:06:0e:80:08:2c:3d:00', TRUE);

-- =============================================================================
-- 5. NAS / File Storage (Hitachi NAS: Clusters, EVSs, Pools, SDs, FS, ViVols, Quotas, CIFS & NFS)
-- =============================================================================
INSERT INTO nas_cluster (cluster_id, site_id, cluster_name, vendor, model, node_count, firmware_version, smu_ip, admin_ip, backing_array_id, status) VALUES
    (701, 1, 'HNAS5300-DC1-CL01', 'Hitachi', 'HNAS 5300', 2, '14.8.7824.02', '10.10.40.10', '10.10.40.11', 101, 'ONLINE'),
    (702, 2, 'HNAS5300-DC2-CL01', 'Hitachi', 'HNAS 5300', 2, '14.8.7824.02', '10.20.40.10', '10.20.40.11', 201, 'ONLINE');

INSERT INTO nas_evs (evs_id, cluster_id, evs_number, evs_name, service_ip, vlan_id, ad_domain, protocols, status) VALUES
    (7101, 701, 1, 'EVS_CORP_SMB_DC1', '10.10.41.20', 410, 'CORP.LOCAL', 'SMB3',       'ONLINE'),
    (7102, 701, 2, 'EVS_ENG_NFS_DC1',  '10.10.42.20', 420, NULL,         'NFSv3,NFSv4','ONLINE'),
    (7103, 702, 1, 'EVS_CORP_SMB_DC2', '10.20.41.20', 410, 'CORP.LOCAL', 'SMB3',       'ONLINE'),
    (7104, 702, 2, 'EVS_ENG_NFS_DC2',  '10.20.42.20', 420, NULL,         'NFSv3,NFSv4','ONLINE');

INSERT INTO nas_storage_pool (
    pool_id, cluster_id, span_name, span_instance_id, backing_array_id, tier_class,
    stripe_sets_count, sd_count, chunk_size_mb, capacity_tb, allocated_tb, used_tb, free_tb,
    hdp_backed, auto_expand_enabled, confinement_status, status
) VALUES
    (7151, 701, 'SPAN_DC1_CORP_01', 1, 101, 'TIER0_NVME', 1, 2, 128, 128.0, 120.0, 83.1, 44.9, TRUE, TRUE, 'UNCONFINED', 'HEALTHY'),
    (7152, 701, 'SPAN_DC1_ENG_02',  2, 101, 'TIER0_NVME', 1, 2, 128, 128.0, 100.0, 71.5, 56.5, TRUE, TRUE, 'UNCONFINED', 'HEALTHY'),
    (7153, 702, 'SPAN_DC2_CORP_01', 1, 201, 'TIER0_NVME', 1, 2, 128, 128.0, 120.0, 83.0, 45.0, TRUE, TRUE, 'UNCONFINED', 'HEALTHY'),
    (7154, 702, 'SPAN_DC2_ENG_02',  2, 201, 'TIER0_NVME', 1, 2, 128, 128.0, 100.0, 71.2, 56.8, TRUE, TRUE, 'UNCONFINED', 'HEALTHY');

INSERT INTO nas_system_drive (sd_id, cluster_id, pool_id, sd_number, array_id, volume_id, stripe_set_index, capacity_gb, access_status, licensed) VALUES
    (7171, 701, 7151, 0, 101, 10006, 0, 65536.0, 'HEALTHY', TRUE),
    (7172, 701, 7151, 1, 101, 10007, 0, 65536.0, 'HEALTHY', TRUE),
    (7173, 701, 7152, 2, 101, 10010, 0, 65536.0, 'HEALTHY', TRUE),
    (7174, 701, 7152, 3, 101, 10011, 0, 65536.0, 'HEALTHY', TRUE),
    (7175, 702, 7153, 0, 201, 20006, 0, 65536.0, 'HEALTHY', TRUE),
    (7176, 702, 7153, 1, 201, 20007, 0, 65536.0, 'HEALTHY', TRUE),
    (7177, 702, 7154, 2, 201, 20010, 0, 65536.0, 'HEALTHY', TRUE),
    (7178, 702, 7154, 3, 201, 20011, 0, 65536.0, 'HEALTHY', TRUE);

INSERT INTO nas_filesystem (fs_id, cluster_id, evs_id, pool_id, fs_name, capacity_tb, used_tb, block_size_kb, dedup_enabled, worm_enabled, snapshot_reserve_pct, replication_policy_id, dr_peer_fs_name, status) VALUES
    (7201, 701, 7101, 7151, 'FS_CORP_HOME_DC1',    80.0, 54.2, 32, TRUE, FALSE, 10, 14, 'FS_CORP_HOME_DC2',   'MOUNTED'),
    (7202, 701, 7101, 7151, 'FS_FINANCE_SMB_DC1',  40.0, 28.9, 32, TRUE, TRUE,  15, 14, 'FS_FINANCE_SMB_DC2', 'MOUNTED'),
    (7203, 701, 7102, 7152, 'FS_ENG_BUILDS_DC1',  100.0, 71.5, 32, TRUE, FALSE, 10, 15, 'FS_ENG_BUILDS_DC2',  'MOUNTED'),
    (7204, 702, 7103, 7153, 'FS_CORP_HOME_DC2',    80.0, 54.1, 32, TRUE, FALSE, 10, 14, 'FS_CORP_HOME_DC1',   'MOUNTED'),
    (7205, 702, 7103, 7153, 'FS_FINANCE_SMB_DC2',  40.0, 28.9, 32, TRUE, TRUE,  15, 14, 'FS_FINANCE_SMB_DC1', 'MOUNTED'),
    (7206, 702, 7104, 7154, 'FS_ENG_BUILDS_DC2',  100.0, 71.2, 32, TRUE, FALSE, 10, 15, 'FS_ENG_BUILDS_DC1',  'MOUNTED');

INSERT INTO nas_vvol (vvol_id, cluster_id, evs_id, fs_id, vvol_name, root_path, status, created_at) VALUES
    (7301, 701, 7101, 7201, 'vv_corp_home',    '/home',         'ACTIVE', '2025-02-20T09:00:00Z'),
    (7302, 701, 7101, 7201, 'vv_hr_docs',      '/hr_docs',      'ACTIVE', '2025-02-20T09:05:00Z'),
    (7303, 701, 7101, 7202, 'vv_fin_reports',  '/fin_reports',  'ACTIVE', '2025-02-21T10:00:00Z'),
    (7304, 701, 7101, 7202, 'vv_fin_tax',      '/fin_tax',      'ACTIVE', '2025-02-21T10:10:00Z'),
    (7305, 701, 7102, 7203, 'vv_ci_artifacts', '/ci_artifacts', 'ACTIVE', '2025-03-01T12:00:00Z'),
    (7306, 701, 7102, 7203, 'vv_ml_datasets',  '/ml_datasets',  'ACTIVE', '2025-03-05T14:00:00Z'),
    (7307, 702, 7103, 7204, 'vv_corp_home',    '/home',         'ACTIVE', '2025-02-20T09:30:00Z'),
    (7308, 702, 7103, 7205, 'vv_fin_reports',  '/fin_reports',  'ACTIVE', '2025-02-21T10:30:00Z'),
    (7309, 702, 7104, 7206, 'vv_ci_artifacts', '/ci_artifacts', 'ACTIVE', '2025-03-01T12:30:00Z');

INSERT INTO nas_quota (
    quota_id, cluster_id, evs_id, fs_id, vvol_id, quota_type, target_name,
    usage_limit_gb, usage_warning_pct, usage_severe_pct, usage_reset_pct, used_gb,
    file_count_limit, file_count_warning_pct, file_count_used,
    hard_limit_enforced, log_events, status
) VALUES
    (7401, 701, 7101, 7201, 7301, 'VIRTUAL_VOLUME', 'vv_corp_home',    51200.0, 80, 90, 75, 39800.0, 20000000, 80, 14100000, TRUE, TRUE, 'OK'),
    (7402, 701, 7101, 7201, 7301, 'DEFAULT_USER',   '*',                 250.0, 80, 95, 75,   218.0,   500000, 80,   310000, TRUE, TRUE, 'WARNING'),
    (7403, 701, 7101, 7201, 7302, 'VIRTUAL_VOLUME', 'vv_hr_docs',      20480.0, 80, 90, 75, 14400.0,  5000000, 80,  2150000, TRUE, TRUE, 'OK'),
    (7404, 701, 7101, 7202, 7303, 'VIRTUAL_VOLUME', 'vv_fin_reports',  25600.0, 80, 90, 75, 23450.0, 10000000, 80,  8200000, TRUE, TRUE, 'SEVERE'),
    (7405, 701, 7101, 7202, 7304, 'GROUP',          'CORP\\TaxAudit',  12288.0, 80, 90, 75,  5450.0,  3000000, 80,   980000, TRUE, TRUE, 'OK'),
    (7406, 701, 7102, 7203, 7305, 'VIRTUAL_VOLUME', 'vv_ci_artifacts', 61440.0, 80, 90, 75, 51900.0, 50000000, 80, 42100000, TRUE, TRUE, 'WARNING'),
    (7407, 701, 7102, 7203, 7306, 'VIRTUAL_VOLUME', 'vv_ml_datasets',  35840.0, 80, 90, 75, 19600.0, 10000000, 80,  3400000, TRUE, TRUE, 'OK'),
    (7408, 702, 7103, 7204, 7307, 'VIRTUAL_VOLUME', 'vv_corp_home',    51200.0, 80, 90, 75, 39720.0, 20000000, 80, 14080000, TRUE, TRUE, 'OK'),
    (7409, 702, 7103, 7205, 7308, 'VIRTUAL_VOLUME', 'vv_fin_reports',  25600.0, 80, 90, 75, 23410.0, 10000000, 80,  8190000, TRUE, TRUE, 'SEVERE');

INSERT INTO nas_cifs_share (
    share_id, cluster_id, evs_id, fs_id, vvol_id, share_name, fs_path, comment,
    abe_enabled, smb_encryption, offline_caching, show_snapshots, follow_symlinks,
    max_users, share_permissions, status
) VALUES
    (7501, 701, 7101, 7201, 7301, 'Home$',          '\home',        'Corporate user home directories (DC1)', TRUE, 'REQUIRED', 'MANUAL', TRUE,  FALSE, 0, 'CORP\Domain Users:CHANGE;CORP\StorageAdmins:FULL', 'ACTIVE'),
    (7502, 701, 7101, 7201, 7302, 'HR_Confidential','\hr_docs',     'HR Restricted Files (ABE + SMB3 Enc)',  TRUE, 'REQUIRED', 'NONE',   FALSE, FALSE, 0, 'CORP\HR_Staff:CHANGE;CORP\StorageAdmins:FULL',     'ACTIVE'),
    (7503, 701, 7101, 7202, 7303, 'Finance_Reports','\fin_reports', 'Quarterly Financial Reporting (DC1)',   TRUE, 'REQUIRED', 'NONE',   TRUE,  FALSE, 0, 'CORP\Finance_RW:CHANGE;CORP\Audit_RO:READ',        'ACTIVE'),
    (7504, 701, 7101, 7202, 7304, 'Tax_Archive',    '\fin_tax',     'SOX Tax Audit Workpapers',              TRUE, 'REQUIRED', 'NONE',   TRUE,  FALSE, 0, 'CORP\TaxAudit:CHANGE;CORP\StorageAdmins:FULL',     'ACTIVE'),
    (7505, 702, 7103, 7204, 7307, 'Home$',          '\home',        'Corporate user home directories (DR)',  TRUE, 'REQUIRED', 'MANUAL', TRUE,  FALSE, 0, 'CORP\Domain Users:READ;CORP\StorageAdmins:FULL',   'ACTIVE'),
    (7506, 702, 7103, 7205, 7308, 'Finance_Reports','\fin_reports', 'Quarterly Financial Reporting (DR)',    TRUE, 'REQUIRED', 'NONE',   TRUE,  FALSE, 0, 'CORP\Finance_RW:READ;CORP\StorageAdmins:FULL',     'ACTIVE');

INSERT INTO nas_nfs_export (
    export_id, cluster_id, evs_id, fs_id, vvol_id, export_name, export_path,
    nfs_versions, access_config, root_squash, security_flavors, show_snapshots, read_caching, status
) VALUES
    (7601, 701, 7102, 7203, 7305, '/ci_artifacts', '/ci_artifacts', 'NFSv3,NFSv4.1', '10.10.60.0/24(rw,no_root_squash);10.10.61.0/24(ro,root_squash)', FALSE, 'sys',       TRUE, TRUE, 'ACTIVE'),
    (7602, 701, 7102, 7203, 7306, '/ml_datasets',  '/ml_datasets',  'NFSv4.1',       '10.10.70.0/24(rw,root_squash);10.20.70.0/24(ro,root_squash)',    TRUE,  'krb5:krb5i',TRUE, TRUE, 'ACTIVE'),
    (7603, 701, 7102, 7203, NULL, '/eng_shared',   '/',             'NFSv3,NFSv4.1', '10.10.60.10(rw,no_root_squash)',                                 FALSE, 'sys',       TRUE, TRUE, 'ACTIVE'),
    (7604, 702, 7104, 7206, 7309, '/ci_artifacts', '/ci_artifacts', 'NFSv3,NFSv4.1', '10.20.60.0/24(ro,root_squash)',                                  TRUE,  'sys',       TRUE, TRUE, 'ACTIVE');

-- =============================================================================
-- 6. Object Storage (Hitachi Content Platform / HCP Classic)
-- =============================================================================
INSERT INTO object_cluster (cluster_id, site_id, cluster_name, fqdn, vendor, product, software_version, node_model, node_count, protection_level, total_capacity_tb, used_capacity_tb, object_count, mgmt_ip, status) VALUES
    (801, 1, 'HCP-DC1-PROD01', 'hcp-dc1.storage.corp.local', 'Hitachi', 'HCP Classic', '9.6.1.12', 'G11/S11', 8, 'EC-6+3', 1800.0, 1142.5, 485200000, '10.10.50.10', 'HEALTHY'),
    (802, 2, 'HCP-DC2-PROD01', 'hcp-dc2.storage.corp.local', 'Hitachi', 'HCP Classic', '9.6.1.12', 'G11/S11', 8, 'EC-6+3', 1800.0, 1138.9, 484950000, '10.20.50.10', 'HEALTHY');

INSERT INTO object_tenant (tenant_id, cluster_id, tenant_name, hard_quota_tb, soft_quota_pct, used_tb, object_count, auth_type, compliance_mode, replication_policy_id, peer_cluster_id, status) VALUES
    (8101, 801, 'tenant-sec-archive', 600.0, 85, 448.2, 210500000, 'AD',    'COMPLIANCE', 16, 802, 'ACTIVE'),
    (8102, 801, 'tenant-med-imaging', 750.0, 85, 512.4, 192300000, 'AD',    'ENTERPRISE', 17, 802, 'ACTIVE'),
    (8103, 801, 'tenant-backup-s3',   450.0, 80, 181.9,  82400000, 'LOCAL', 'ENTERPRISE', 17, 802, 'ACTIVE'),
    (8104, 802, 'tenant-sec-archive', 600.0, 85, 448.0, 210480000, 'AD',    'COMPLIANCE', 16, 801, 'ACTIVE'),
    (8105, 802, 'tenant-med-imaging', 750.0, 85, 510.1, 192150000, 'AD',    'ENTERPRISE', 17, 801, 'ACTIVE'),
    (8106, 802, 'tenant-backup-s3',   450.0, 80, 180.8,  82320000, 'LOCAL', 'ENTERPRISE', 17, 801, 'ACTIVE');

INSERT INTO object_namespace (namespace_id, tenant_id, cluster_id, namespace_name, hard_quota_tb, used_tb, object_count, protocol_s3, protocol_hs3_rest, protocol_nfs, versioning_enabled, retention_default_days, shredding_enabled, mqe_search_enabled, status) VALUES
    (8201, 8101, 801, 'ns-sec-17a4-worm',   400.0, 312.6, 145000000, TRUE, TRUE, FALSE, TRUE, 2555, TRUE,  TRUE,  'ONLINE'),
    (8202, 8101, 801, 'ns-email-journal',   200.0, 135.6,  65500000, TRUE, TRUE, FALSE, TRUE, 1825, FALSE, TRUE,  'ONLINE'),
    (8203, 8102, 801, 'ns-pacs-dicom',      750.0, 512.4, 192300000, TRUE, TRUE, TRUE,  TRUE,  365, FALSE, TRUE,  'ONLINE'),
    (8204, 8103, 801, 'ns-veeam-immutable', 450.0, 181.9,  82400000, TRUE, TRUE, FALSE, TRUE,   90, FALSE, FALSE, 'ONLINE'),
    (8205, 8104, 802, 'ns-sec-17a4-worm',   400.0, 312.5, 144990000, TRUE, TRUE, FALSE, TRUE, 2555, TRUE,  TRUE,  'ONLINE'),
    (8206, 8104, 802, 'ns-email-journal',   200.0, 135.5,  65490000, TRUE, TRUE, FALSE, TRUE, 1825, FALSE, TRUE,  'ONLINE'),
    (8207, 8105, 802, 'ns-pacs-dicom',      750.0, 510.1, 192150000, TRUE, TRUE, TRUE,  TRUE,  365, FALSE, TRUE,  'ONLINE'),
    (8208, 8106, 802, 'ns-veeam-immutable', 450.0, 180.8,  82320000, TRUE, TRUE, FALSE, TRUE,   90, FALSE, FALSE, 'ONLINE');

-- =============================================================================
-- 7. Operations & Audit Log (auto-incremented change_id, site-local TIMESTAMPTZ offsets)
-- =============================================================================
INSERT INTO storage_change_log (site_id, platform, asset_name, ticket_ref, engineer, command_or_action, severity, executed_at) VALUES
    (1, 'BLOCK_RAIDCOM', 'VSP5600-DC1-01',    'CHG0048101', 'npatterson', 'raidcom add ldev -ldev_id 00:10:01 -pool 0 -capacity 16384G -IH100',     'CHANGE',  '2026-12-10 10:20:00-05:00'),
    (1, 'BLOCK_RAIDCOM', 'VSP5600-DC1-01',    'CHG0048115', 'npatterson', 'raidcom add snapshot -ldev_id 00:20:00 -pool 2 -snapshotgroup SG_ORA_ERP_HOURLY -IH100', 'CHANGE', '2026-12-14 11:00:00-05:00'),
    (1, 'SAN_FABRIC',    'MDS9710-DC1-FAB-A', 'INC0091204', 'npatterson', 'Low SFP Rx optical power (-7.8 dBm) & 19 CRC errors on fc1/11',          'WARNING', '2026-12-13 16:10:00-05:00'),
    (2, 'SAN_FABRIC',    'MDS9710-DC2-FAB-B', 'INC0091219', 'npatterson', 'Low SFP Rx optical power (-8.4 dBm) & 34 CRC errors on fc1/1',           'WARNING', '2026-12-14 01:05:00-07:00'),
    (1, 'NAS',           'HNAS5300-DC1-CL01', 'INC0091233', 'npatterson', 'Quota SEVERE (91.6%) on ViVol vv_fin_reports (FS_FINANCE_SMB_DC1)',      'WARNING', '2026-12-14 09:22:00-05:00'),
    (1, 'OBJECT_HCP',    'HCP-DC1-PROD01',    'CHG0048255', 'npatterson', 'Verified WORM retention 2555d & EC-6+3 policy POL_OBJ_COMPLIANCE_BIDIR', 'INFO',    '2026-12-14 06:00:00-05:00');

COMMIT;

ANALYZE;
CHECKPOINT;
EOF

echo "Seeding Enterprise dual-site storage data into: ${DB_PATH}"
"${SANDB_CMD[@]}" -db "${DB_PATH}" -f "${SQL_FILE}"

echo ""
echo "=== 1. Dual-Site Block / File / Object Capacity Summary ==="
"${SANDB_CMD[@]}" -db "${DB_PATH}" -c "
WITH blk_cap AS (
    SELECT site_id, COUNT(*) AS arrays, ROUND(SUM(usable_tb), 1) AS block_usable_tb
    FROM block_array GROUP BY site_id
),
nas_cap AS (
    SELECT c.site_id, ROUND(SUM(p.used_tb), 1) AS nas_used_tb
    FROM nas_storage_pool p
    JOIN nas_cluster c ON p.cluster_id = c.cluster_id
    GROUP BY c.site_id
),
obj_cap AS (
    SELECT site_id, ROUND(SUM(used_capacity_tb), 1) AS obj_used_tb
    FROM object_cluster GROUP BY site_id
)
SELECT s.site_code, s.timezone, b.arrays AS block_arrays, b.block_usable_tb, n.nas_used_tb, o.obj_used_tb
FROM site s
JOIN blk_cap b ON b.site_id = s.site_id
JOIN nas_cap n ON n.site_id = s.site_id
JOIN obj_cap o ON o.site_id = s.site_id
ORDER BY s.site_id ASC;
"

echo ""
echo "=== 2. Unified Cross-Site Replication Policies ==="
"${SANDB_CMD[@]}" -db "${DB_PATH}" -c "
SELECT p.policy_name, p.platform, src.site_code AS src_site, tgt.site_code AS tgt_site,
       p.replication_mode, p.schedule_cron_or_interval AS schedule,
       p.rpo_target_seconds AS rpo_s, p.last_run_status AS status
FROM replication_policy p
JOIN site src ON p.source_site_id = src.site_id
JOIN site tgt ON p.target_site_id = tgt.site_id
ORDER BY p.policy_id;
"

echo ""
echo "=== 3. Block V-VOLs (Thin Image HTI Snapshots & VMware vVols) ==="
"${SANDB_CMD[@]}" -db "${DB_PATH}" -c "
SELECT s.site_code, a.array_name, v.ldev_hex, v.vvol_type, v.vvol_name,
       COALESCE(v.snapshot_group_name, v.storage_container_name) AS group_or_container,
       v.capacity_gb, v.used_delta_gb, v.pair_status
FROM block_vvol v
JOIN block_array a ON v.array_id = a.array_id
JOIN site        s ON a.site_id = s.site_id
ORDER BY s.site_id, v.vvol_type, v.ldev_hex;
"

echo ""
echo "=== 4. NAS Storage Pools (Spans) & Backing Block Arrays ==="
"${SANDB_CMD[@]}" -db "${DB_PATH}" -c "
SELECT s.site_code, c.cluster_name, sp.span_name, a.array_name AS backing_array,
       sp.sd_count, sp.capacity_tb, sp.allocated_tb, sp.used_tb, sp.free_tb,
       ROUND((sp.used_tb / sp.capacity_tb) * 100.0, 1) AS used_pct, sp.status
FROM nas_storage_pool sp
JOIN nas_cluster c ON sp.cluster_id = c.cluster_id
JOIN block_array a ON sp.backing_array_id = a.array_id
JOIN site        s ON c.site_id = s.site_id
ORDER BY s.site_id, sp.span_name;
"

echo ""
echo "=== 5. NAS Quota Alerts (WARNING / SEVERE / EXCEEDED) ==="
"${SANDB_CMD[@]}" -db "${DB_PATH}" -c "
SELECT s.site_code, c.cluster_name, f.fs_name, q.quota_type, q.target_name,
       q.used_gb, q.usage_limit_gb,
       ROUND((q.used_gb / q.usage_limit_gb) * 100.0, 1) AS used_pct,
       q.status
FROM nas_quota q
JOIN nas_filesystem f ON q.fs_id = f.fs_id
JOIN nas_cluster    c ON q.cluster_id = c.cluster_id
JOIN site           s ON c.site_id = s.site_id
WHERE q.status != 'OK'
ORDER BY used_pct DESC;
"

echo ""
echo "=== 6. NAS CIFS Shares & NFS Exports Inventory ==="
"${SANDB_CMD[@]}" -db "${DB_PATH}" -c "
SELECT s.site_code, 'CIFS' AS proto, e.evs_name, f.fs_name, sh.share_name AS name, sh.fs_path AS path, sh.smb_encryption AS sec_or_enc
FROM nas_cifs_share sh
JOIN nas_evs        e ON sh.evs_id = e.evs_id
JOIN nas_filesystem f ON sh.fs_id = f.fs_id
JOIN nas_cluster    c ON sh.cluster_id = c.cluster_id
JOIN site           s ON c.site_id = s.site_id
UNION ALL
SELECT s.site_code, 'NFS' AS proto, e.evs_name, f.fs_name, x.export_name AS name, x.export_path AS path, x.security_flavors AS sec_or_enc
FROM nas_nfs_export x
JOIN nas_evs        e ON x.evs_id = e.evs_id
JOIN nas_filesystem f ON x.fs_id = f.fs_id
JOIN nas_cluster    c ON x.cluster_id = c.cluster_id
JOIN site           s ON c.site_id = s.site_id
ORDER BY site_code, proto, name;
"

echo ""
echo "=== 7. SAN FC Ports with CRC Errors or Low Rx Optical Power (< -6.0 dBm) ==="
"${SANDB_CMD[@]}" -db "${DB_PATH}" -c "
SELECT s.site_code, sw.switch_name, peer.switch_name AS isl_peer, p.interface_name, p.device_alias,
       p.rx_power_dbm, p.crc_errors, p.link_resets
FROM san_fc_port p
JOIN san_switch sw ON p.switch_id = sw.switch_id
LEFT JOIN san_switch peer ON sw.isl_peer_switch_id = peer.switch_id
JOIN site s ON sw.site_id = s.site_id
WHERE p.crc_errors > 0 OR p.rx_power_dbm < -6.0
ORDER BY p.crc_errors DESC;
"

echo ""
echo "=== 8. Block Array HORCM / CCI Instance Matrix (Mgmt, SI PVOL/SVOL, TrueCopy) ==="
"${SANDB_CMD[@]}" -db "${DB_PATH}" -c "
SELECT s.site_code, a.array_name, h.instance_number AS horcm_inst, h.horcm_type, h.instance_role,
       h.horcm_host, h.udp_port, v.ldev_hex AS cmd_dev,
       peer.instance_number AS peer_inst, pa.array_name AS peer_array, h.status
FROM block_horcm_instance h
JOIN block_array a ON h.array_id = a.array_id
JOIN site        s ON a.site_id = s.site_id
LEFT JOIN block_volume v ON h.cmd_dev_volume_id = v.volume_id
LEFT JOIN block_horcm_instance peer ON h.peer_horcm_id = peer.horcm_id
LEFT JOIN block_array pa ON peer.array_id = pa.array_id
ORDER BY a.array_id, h.instance_number;
"

echo ""
echo "=== 9. Port Blast-Radius: Servers Affected by Storage Port CL1-A (with Path Redundancy Check) ==="
"${SANDB_CMD[@]}" -db "${DB_PATH}" -c "
WITH server_port_counts AS (
    SELECT m.server_id, hg.array_id, COUNT(DISTINCT hg.port_id) AS total_array_ports
    FROM block_host_group_server m
    JOIN block_host_group hg ON m.hg_id = hg.hg_id
    GROUP BY m.server_id, hg.array_id
),
hg_lun_counts AS (
    SELECT hg_id, COUNT(*) AS mapped_luns
    FROM block_lun_mapping
    GROUP BY hg_id
)
SELECT s.site_code, a.array_name, p.port_name, p.fabric_side,
       hg.host_group_name, srv.fqdn, srv.server_role, srv.owner_team,
       COALESCE(lc.mapped_luns, 0) AS luns,
       spc.total_array_ports AS array_paths,
       CASE WHEN spc.total_array_ports <= 1 THEN 'SINGLE_PATH_RISK' ELSE 'REDUNDANT' END AS path_status
FROM block_port p
JOIN block_array a             ON p.array_id = a.array_id
JOIN site        s             ON a.site_id = s.site_id
JOIN block_host_group hg       ON hg.port_id = p.port_id
JOIN block_host_group_server m ON m.hg_id = hg.hg_id
JOIN server srv                ON srv.server_id = m.server_id
JOIN server_port_counts spc    ON spc.server_id = srv.server_id AND spc.array_id = a.array_id
LEFT JOIN hg_lun_counts lc     ON lc.hg_id = hg.hg_id
WHERE p.port_name = 'CL1-A'
ORDER BY site_code, array_name, path_status DESC, fqdn;
"

echo ""
echo "=== 10. Operations Change & Incident Log (UTC vs Each Site's Local Timezone) ==="
"${SANDB_CMD[@]}" -db "${DB_PATH}" -c "
SELECT l.change_id, s.site_code, s.timezone, l.platform, l.ticket_ref, l.severity,
       l.executed_at AS utc_time,
       l.executed_at AT TIME ZONE s.timezone AS site_local_time
FROM storage_change_log l
JOIN site s ON l.site_id = s.site_id
ORDER BY l.executed_at DESC;
"
