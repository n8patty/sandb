#!/usr/bin/env bash
# 02_seed_hitachi_data.sh
# Seeds the Hitachi Enterprise Storage Operations schema in a sandb database
# with realistic dual-datacenter inventory across Hitachi VSP (RAIDCOM/HORCM),
# Cisco MDS SAN Fabrics, Hitachi NAS (HNAS), and Hitachi Content Platform (HCP) Classic,
# then prints cross-datacenter verification reports.
#
# Usage:
#   ./scripts/02_seed_hitachi_data.sh [db_path]
# Example:
#   ./scripts/02_seed_hitachi_data.sh hitachi_storage.sdb

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
DB_PATH="${1:-${REPO_ROOT}/hitachi_storage.sdb}"

if [[ -x "${REPO_ROOT}/sandb" ]]; then
    SANDB_CMD=("${REPO_ROOT}/sandb")
else
    SANDB_CMD=(go run "${REPO_ROOT}/cmd/sandb")
fi

SQL_FILE="$(mktemp "${TMPDIR:-/tmp}/sandb_hitachi_seed.XXXXXX.sql")"
trap 'rm -f "${SQL_FILE}"' EXIT

cat <<'EOF' > "${SQL_FILE}"
BEGIN TRANSACTION;

-- =============================================================================
-- 1. Data Centers (2 Active/DR Peer Sites)
-- =============================================================================
INSERT INTO datacenters (dc_id, dc_code, name, city, state, tier_level, replication_role, ntp_server, created_at) VALUES
    (1, 'DC1-EAST', 'Ashburn Primary Data Center', 'Ashburn', 'VA', 'TIER-4', 'PRIMARY', '10.10.0.10', '2024-01-15T00:00:00Z'),
    (2, 'DC2-WEST', 'Phoenix DR & Active Peer Center', 'Phoenix', 'AZ', 'TIER-4', 'DR_PEER', '10.20.0.10', '2024-01-15T00:00:00Z');

-- =============================================================================
-- 2. Hitachi VSP Arrays, HDP Pools, LDEVs, FC Ports, Host Groups, LUNs & Replication
-- =============================================================================
INSERT INTO vsp_arrays (array_id, dc_id, array_name, model, serial_number, microcode_version, horcm_inst, cmd_dev_ldev, mgmt_ip, total_raw_tb, usable_tb, status) VALUES
    (101, 1, 'VSP5600-DC1-01',  'VSP 5600H', 531201, '90-09-21-00/00', 100, '00:00:FF', '10.10.20.11', 1200.0, 860.0, 'ONLINE'),
    (102, 1, 'VSPE1090-DC1-02', 'VSP E1090', 714501, '93-07-23-80/00', 101, '00:00:FE', '10.10.20.12',  480.0, 340.0, 'ONLINE'),
    (201, 2, 'VSP5600-DC2-01',  'VSP 5600H', 531202, '90-09-21-00/00', 200, '00:00:FF', '10.20.20.11', 1200.0, 860.0, 'ONLINE'),
    (202, 2, 'VSPE1090-DC2-02', 'VSP E1090', 714502, '93-07-23-80/00', 201, '00:00:FE', '10.20.20.12',  480.0, 340.0, 'ONLINE');

INSERT INTO vsp_pools (pool_id, array_id, raidcom_pool_id, pool_name, pool_type, raid_level, drive_type, total_gb, used_gb, subscribed_gb, dedup_comp_ratio, warning_pct, depletion_pct, status) VALUES
    (1001, 101, 0, 'DC1_NVME_TIER0_HDP', 'HDP', 'RAID6-6D+2P',  'NVMe-SSD-15.3TB', 409600.0, 238400.0, 520000.0, 2.45, 70, 80, 'NORMAL'),
    (1002, 101, 1, 'DC1_HNAS_SD_HDP',    'HDP', 'RAID6-14D+2P', 'NVMe-SSD-15.3TB', 327680.0, 212992.0, 310000.0, 1.85, 75, 85, 'NORMAL'),
    (1003, 102, 0, 'DC1_E1090_APP_HDP',  'HDP', 'RAID6-6D+2P',  'NVMe-SSD-7.6TB',  245760.0, 151200.0, 290000.0, 2.10, 70, 80, 'NORMAL'),
    (2001, 201, 0, 'DC2_NVME_TIER0_HDP', 'HDP', 'RAID6-6D+2P',  'NVMe-SSD-15.3TB', 409600.0, 241100.0, 520000.0, 2.42, 70, 80, 'NORMAL'),
    (2002, 201, 1, 'DC2_HNAS_SD_HDP',    'HDP', 'RAID6-14D+2P', 'NVMe-SSD-15.3TB', 327680.0, 208500.0, 310000.0, 1.82, 75, 85, 'NORMAL'),
    (2003, 202, 0, 'DC2_E1090_DR_HDP',   'HDP', 'RAID6-6D+2P',  'NVMe-SSD-7.6TB',  245760.0, 148800.0, 290000.0, 2.08, 70, 80, 'NORMAL');

INSERT INTO vsp_ldevs (ldev_id, array_id, pool_id, ldev_hex, ldev_dec, ldev_label, capacity_gb, used_gb, emulation, provisioning_type, dedup_compression, vsm_serial, vsm_ldev_hex, status) VALUES
    -- DC1 VSP5600-DC1-01 LDEVs
    (10001, 101, 1001, '00:10:00', 4096, 'VMW_PROD_DS01_GAD',   16384.0, 11420.0, 'OPEN-V', 'DP-VOL',  'DEDUP_AND_COMP', 539999, '00:10:00', 'NORMAL'),
    (10002, 101, 1001, '00:10:01', 4097, 'VMW_PROD_DS02_GAD',   16384.0, 10890.0, 'OPEN-V', 'DP-VOL',  'DEDUP_AND_COMP', 539999, '00:10:01', 'NORMAL'),
    (10003, 101, 1001, '00:20:00', 8192, 'ORA_ERP_DATA01_HUR',  32768.0, 24500.0, 'OPEN-V', 'DP-VOL',  'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (10004, 101, 1001, '00:20:01', 8193, 'ORA_ERP_FRA01_HUR',   16384.0,  9800.0, 'OPEN-V', 'DP-VOL',  'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (10005, 101, 1001, '00:30:00', 12288,'HUR_JNL_01_DC1',       8192.0,  1450.0, 'OPEN-V', 'JOURNAL', 'DISABLED',       NULL,   NULL,       'NORMAL'),
    (10006, 101, 1002, '00:40:00', 16384,'HNAS_DC1_SPAN01_SD0', 65536.0, 48200.0, 'OPEN-V', 'HNAS-SD', 'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (10007, 101, 1002, '00:40:01', 16385,'HNAS_DC1_SPAN01_SD1', 65536.0, 47900.0, 'OPEN-V', 'HNAS-SD', 'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (10008, 101, NULL, '00:00:FF',  255, 'RAIDCOM_CMD_DEV_DC1',     0.05,    0.05,'OPEN-V', 'CMD-DEV', 'DISABLED',       NULL,   NULL,       'NORMAL'),
    -- DC1 VSPE1090-DC1-02 LDEVs (includes GAD Quorum disk + App volumes)
    (10101, 102, 1003, '00:50:00', 20480,'GAD_QUORUM_DISK_00',     12.0,    12.0, 'OPEN-V', 'QUORUM',  'DISABLED',       NULL,   NULL,       'NORMAL'),
    (10102, 102, 1003, '00:51:00', 20736,'K8S_PROD_CSI_01',      8192.0,  4900.0, 'OPEN-V', 'DP-VOL',  'DEDUP_AND_COMP', NULL,   NULL,       'NORMAL'),
    -- DC2 VSP5600-DC2-01 LDEVs (GAD S-VOLs, HUR S-VOLs, HNAS SDs)
    (20001, 201, 2001, '00:10:00', 4096, 'VMW_PROD_DS01_GAD',   16384.0, 11420.0, 'OPEN-V', 'DP-VOL',  'DEDUP_AND_COMP', 539999, '00:10:00', 'NORMAL'),
    (20002, 201, 2001, '00:10:01', 4097, 'VMW_PROD_DS02_GAD',   16384.0, 10890.0, 'OPEN-V', 'DP-VOL',  'DEDUP_AND_COMP', 539999, '00:10:01', 'NORMAL'),
    (20003, 201, 2001, '00:20:00', 8192, 'ORA_ERP_DATA01_DR',   32768.0, 24500.0, 'OPEN-V', 'DP-VOL',  'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (20004, 201, 2001, '00:20:01', 8193, 'ORA_ERP_FRA01_DR',    16384.0,  9800.0, 'OPEN-V', 'DP-VOL',  'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (20005, 201, 2001, '00:30:00', 12288,'HUR_JNL_01_DC2',       8192.0,  1410.0, 'OPEN-V', 'JOURNAL', 'DISABLED',       NULL,   NULL,       'NORMAL'),
    (20006, 201, 2002, '00:40:00', 16384,'HNAS_DC2_SPAN01_SD0', 65536.0, 47100.0, 'OPEN-V', 'HNAS-SD', 'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (20007, 201, 2002, '00:40:01', 16385,'HNAS_DC2_SPAN01_SD1', 65536.0, 46950.0, 'OPEN-V', 'HNAS-SD', 'COMPRESSION',    NULL,   NULL,       'NORMAL'),
    (20008, 201, NULL, '00:00:FF',  255, 'RAIDCOM_CMD_DEV_DC2',     0.05,    0.05,'OPEN-V', 'CMD-DEV', 'DISABLED',       NULL,   NULL,       'NORMAL'),
    -- DC2 VSPE1090-DC2-02 LDEVs
    (20101, 202, 2003, '00:51:00', 20736,'K8S_DR_CSI_01',        8192.0,  4900.0, 'OPEN-V', 'DP-VOL',  'DEDUP_AND_COMP', NULL,   NULL,       'NORMAL');

INSERT INTO vsp_ports (port_id, array_id, port_name, wwpn, port_attribute, speed_gbps, fabric_side, security_enabled, status) VALUES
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

INSERT INTO vsp_host_groups (hg_id, array_id, port_id, gid, host_group_name, host_mode, host_mode_options, cluster_or_app) VALUES
    (3001, 101, 1101, 10, 'ESX_PROD_CL01_DC1', 'VMWARE_EX',  '54,63,114', 'VMware vSphere Metro Cluster'),
    (3002, 101, 1102, 10, 'ESX_PROD_CL01_DC1', 'VMWARE_EX',  '54,63,114', 'VMware vSphere Metro Cluster'),
    (3003, 101, 1101, 20, 'ORA_ERP_RAC_DC1',   'LINUX/IRIX', '2,13,22',   'Oracle 19c ERP RAC'),
    (3004, 101, 1103, 30, 'HNAS5300_DC1_CL01', 'LINUX/IRIX', '2,54',      'Hitachi NAS DC1 Backend'),
    (3005, 201, 2101, 10, 'ESX_PROD_CL01_DC2', 'VMWARE_EX',  '54,63,114', 'VMware vSphere Metro Cluster'),
    (3006, 201, 2102, 10, 'ESX_PROD_CL01_DC2', 'VMWARE_EX',  '54,63,114', 'VMware vSphere Metro Cluster'),
    (3007, 201, 2101, 20, 'ORA_ERP_RAC_DC2',   'LINUX/IRIX', '2,13,22',   'Oracle 19c ERP DR Standby'),
    (3008, 201, 2103, 30, 'HNAS5300_DC2_CL01', 'LINUX/IRIX', '2,54',      'Hitachi NAS DC2 Backend');

INSERT INTO vsp_lun_mappings (mapping_id, array_id, hg_id, ldev_id, lun_id, mapped_at) VALUES
    (4001, 101, 3001, 10001, 0, '2025-03-10T14:00:00Z'),
    (4002, 101, 3001, 10002, 1, '2025-03-10T14:02:00Z'),
    (4003, 101, 3002, 10001, 0, '2025-03-10T14:05:00Z'),
    (4004, 101, 3002, 10002, 1, '2025-03-10T14:06:00Z'),
    (4005, 101, 3003, 10003, 0, '2025-04-02T09:15:00Z'),
    (4006, 101, 3003, 10004, 1, '2025-04-02T09:16:00Z'),
    (4007, 101, 3004, 10006, 0, '2025-02-18T11:30:00Z'),
    (4008, 101, 3004, 10007, 1, '2025-02-18T11:32:00Z'),
    (4009, 201, 3005, 20001, 0, '2025-03-10T14:10:00Z'),
    (4010, 201, 3005, 20002, 1, '2025-03-10T14:12:00Z'),
    (4011, 201, 3006, 20001, 0, '2025-03-10T14:15:00Z'),
    (4012, 201, 3006, 20002, 1, '2025-03-10T14:16:00Z'),
    (4013, 201, 3007, 20003, 0, '2025-04-02T09:20:00Z'),
    (4014, 201, 3007, 20004, 1, '2025-04-02T09:22:00Z'),
    (4015, 201, 3008, 20006, 0, '2025-02-18T11:45:00Z'),
    (4016, 201, 3008, 20007, 1, '2025-02-18T11:47:00Z');

INSERT INTO vsp_replication_pairs (pair_id, pair_type, copy_group_name, pair_name, pvol_array_id, pvol_ldev_id, svol_array_id, svol_ldev_id, quorum_id, journal_id, fence_level, pair_status, rpo_seconds, last_sync_at) VALUES
    (5001, 'GAD', 'CG_VMW_PROD_GAD', 'vmw_ds01', 101, 10001, 201, 20001, 0,    NULL, 'NEVER', 'PAIR', 0,  '2026-12-14T16:15:00Z'),
    (5002, 'GAD', 'CG_VMW_PROD_GAD', 'vmw_ds02', 101, 10002, 201, 20002, 0,    NULL, 'NEVER', 'PAIR', 0,  '2026-12-14T16:15:00Z'),
    (5003, 'HUR', 'CG_ORA_ERP_HUR',  'ora_dat1', 101, 10003, 201, 20003, NULL, 1,    'ASYNC', 'PAIR', 12, '2026-12-14T16:14:48Z'),
    (5004, 'HUR', 'CG_ORA_ERP_HUR',  'ora_fra1', 101, 10004, 201, 20004, NULL, 1,    'ASYNC', 'PAIR', 14, '2026-12-14T16:14:46Z'),
    (5005, 'HUR', 'CG_K8S_DR_HUR',   'k8s_vol1', 102, 10102, 202, 20101, NULL, 2,    'ASYNC', 'COPY', 45, '2026-12-14T16:14:15Z');

-- =============================================================================
-- 3. Cisco MDS SAN Switches, VSANs, FC Interfaces/Optics & Smart Zones
-- =============================================================================
INSERT INTO mds_switches (switch_id, dc_id, switch_name, model, serial_number, nxos_version, fabric_side, mgmt_ip, domain_id, principal_switch, isl_peer_switch, status) VALUES
    (601, 1, 'MDS9710-DC1-FAB-A', 'MDS 9710', 'JAE24120A01', '9.4(2a)', 'FABRIC-A', '10.10.30.11', 11, TRUE,  'MDS9710-DC2-FAB-A', 'ONLINE'),
    (602, 1, 'MDS9710-DC1-FAB-B', 'MDS 9710', 'JAE24120B02', '9.4(2a)', 'FABRIC-B', '10.10.30.12', 12, TRUE,  'MDS9710-DC2-FAB-B', 'ONLINE'),
    (603, 2, 'MDS9710-DC2-FAB-A', 'MDS 9710', 'JAE24180A01', '9.4(2a)', 'FABRIC-A', '10.20.30.11', 21, FALSE, 'MDS9710-DC1-FAB-A', 'ONLINE'),
    (604, 2, 'MDS9710-DC2-FAB-B', 'MDS 9710', 'JAE24180B02', '9.4(2a)', 'FABRIC-B', '10.20.30.12', 22, FALSE, 'MDS9710-DC1-FAB-B', 'ONLINE');

INSERT INTO mds_vsans (vsan_db_id, switch_id, vsan_id, vsan_name, purpose, active_zoneset, smart_zoning_enabled, interop_mode) VALUES
    (6101, 601, 101, 'VSAN101_DC1_PROD_A', 'PROD_BLOCK',        'ZS_DC1_VSAN101_202612', TRUE, 'DEFAULT'),
    (6102, 601, 111, 'VSAN111_DC1_HNAS_A', 'HNAS_BACKEND',      'ZS_DC1_VSAN111_202611', TRUE, 'DEFAULT'),
    (6103, 601, 301, 'VSAN301_REPL_FAB_A', 'ARRAY_REPLICATION', 'ZS_REPL_VSAN301_202612',TRUE, 'DEFAULT'),
    (6104, 602, 102, 'VSAN102_DC1_PROD_B', 'PROD_BLOCK',        'ZS_DC1_VSAN102_202612', TRUE, 'DEFAULT'),
    (6105, 602, 302, 'VSAN302_REPL_FAB_B', 'ARRAY_REPLICATION', 'ZS_REPL_VSAN302_202612',TRUE, 'DEFAULT'),
    (6106, 603, 201, 'VSAN201_DC2_PROD_A', 'PROD_BLOCK',        'ZS_DC2_VSAN201_202612', TRUE, 'DEFAULT'),
    (6107, 603, 211, 'VSAN211_DC2_HNAS_A', 'HNAS_BACKEND',      'ZS_DC2_VSAN211_202611', TRUE, 'DEFAULT'),
    (6108, 603, 301, 'VSAN301_REPL_FAB_A', 'ARRAY_REPLICATION', 'ZS_REPL_VSAN301_202612',TRUE, 'DEFAULT'),
    (6109, 604, 202, 'VSAN202_DC2_PROD_B', 'PROD_BLOCK',        'ZS_DC2_VSAN202_202612', TRUE, 'DEFAULT'),
    (6110, 604, 302, 'VSAN302_REPL_FAB_B', 'ARRAY_REPLICATION', 'ZS_REPL_VSAN302_202612',TRUE, 'DEFAULT');

INSERT INTO mds_fc_ports (fc_port_id, switch_id, vsan_id, interface_name, port_mode, admin_speed_gbps, oper_speed_gbps, connected_wwpn, device_alias, device_type, tx_power_dbm, rx_power_dbm, crc_errors, link_resets, oper_status) VALUES
    (6201, 601, 101, 'fc1/1',  'F',  32, 32, '50:06:0e:80:08:1a:2b:00', 'VSP5600_DC1_CL1A', 'VSP_TARGET', -1.8, -2.1,  0, 0, 'UP'),
    (6202, 601, 101, 'fc1/10', 'F',  32, 32, '21:00:00:24:ff:11:aa:01', 'ESX01_DC1_HBA0',   'HOST_HBA',   -2.1, -2.6,  0, 0, 'UP'),
    (6203, 601, 101, 'fc1/11', 'F',  32, 32, '21:00:00:24:ff:11:bb:01', 'ORA01_DC1_HBA0',   'HOST_HBA',   -2.4, -7.8, 19, 2, 'UP'),
    (6204, 601, 111, 'fc2/1',  'F',  32, 32, '50:06:0e:80:08:1a:2b:01', 'VSP5600_DC1_CL1B', 'VSP_TARGET', -1.7, -2.0,  0, 0, 'UP'),
    (6205, 601, 111, 'fc2/2',  'F',  32, 32, '50:01:43:80:09:cc:01:00', 'HNAS5300_DC1_FC0', 'HNAS_PORT',  -1.9, -2.3,  0, 0, 'UP'),
    (6206, 601, 301, 'fc3/1',  'F',  32, 32, '50:06:0e:80:08:1a:2b:20', 'VSP5600_DC1_CL3A', 'VSP_RCU',    -1.6, -2.2,  0, 0, 'UP'),
    (6207, 601, 301, 'fc8/1',  'TE', 32, 32, '20:01:8c:60:4f:aa:01:00', 'ISL_DC1_TO_DC2_A', 'ISL_PEER',   -0.9, -3.4,  0, 0, 'UP'),
    (6208, 602, 102, 'fc1/1',  'F',  32, 32, '50:06:0e:80:08:1a:2b:10', 'VSP5600_DC1_CL2A', 'VSP_TARGET', -1.8, -2.2,  0, 0, 'UP'),
    (6209, 602, 102, 'fc1/10', 'F',  32, 32, '21:00:00:24:ff:11:aa:02', 'ESX01_DC1_HBA1',   'HOST_HBA',   -2.0, -2.5,  0, 0, 'UP'),
    (6210, 603, 201, 'fc1/1',  'F',  32, 32, '50:06:0e:80:08:2c:3d:00', 'VSP5600_DC2_CL1A', 'VSP_TARGET', -1.9, -2.3,  0, 0, 'UP'),
    (6211, 603, 201, 'fc1/10', 'F',  32, 32, '21:00:00:24:ff:22:aa:01', 'ESX01_DC2_HBA0',   'HOST_HBA',   -2.2, -2.7,  0, 0, 'UP'),
    (6212, 603, 301, 'fc3/1',  'F',  32, 32, '50:06:0e:80:08:2c:3d:20', 'VSP5600_DC2_CL3A', 'VSP_RCU',    -1.7, -2.4,  0, 0, 'UP'),
    (6213, 603, 301, 'fc8/1',  'TE', 32, 32, '20:01:8c:60:4f:bb:01:00', 'ISL_DC2_TO_DC1_A', 'ISL_PEER',   -1.0, -3.5,  0, 0, 'UP'),
    (6214, 604, 202, 'fc1/1',  'F',  32, 32, '50:06:0e:80:08:2c:3d:10', 'VSP5600_DC2_CL2A', 'VSP_TARGET', -2.0, -8.4, 34, 4, 'UP');

INSERT INTO mds_zones (zone_id, switch_id, vsan_id, zoneset_name, zone_name, zone_type, initiator_alias, initiator_wwpn, target_alias, target_wwpn, active_flag) VALUES
    (6301, 601, 101, 'ZS_DC1_VSAN101_202612', 'SZ_ESX_PROD_DC1_VSP5600_A', 'SMART_ZONE', 'ESX01_DC1_HBA0',   '21:00:00:24:ff:11:aa:01', 'VSP5600_DC1_CL1A', '50:06:0e:80:08:1a:2b:00', TRUE),
    (6302, 601, 101, 'ZS_DC1_VSAN101_202612', 'SZ_ORA_ERP_DC1_VSP5600_A',  'SMART_ZONE', 'ORA01_DC1_HBA0',   '21:00:00:24:ff:11:bb:01', 'VSP5600_DC1_CL1A', '50:06:0e:80:08:1a:2b:00', TRUE),
    (6303, 601, 111, 'ZS_DC1_VSAN111_202611', 'SZ_HNAS_DC1_VSP5600_A',     'SMART_ZONE', 'HNAS5300_DC1_FC0', '50:01:43:80:09:cc:01:00', 'VSP5600_DC1_CL1B', '50:06:0e:80:08:1a:2b:01', TRUE),
    (6304, 601, 301, 'ZS_REPL_VSAN301_202612','Z_REPL_VSP5600_DC1_DC2_A',  'ARRAY_REPL', 'VSP5600_DC1_CL3A', '50:06:0e:80:08:1a:2b:20', 'VSP5600_DC2_CL3A', '50:06:0e:80:08:2c:3d:20', TRUE),
    (6305, 602, 102, 'ZS_DC1_VSAN102_202612', 'SZ_ESX_PROD_DC1_VSP5600_B', 'SMART_ZONE', 'ESX01_DC1_HBA1',   '21:00:00:24:ff:11:aa:02', 'VSP5600_DC1_CL2A', '50:06:0e:80:08:1a:2b:10', TRUE),
    (6306, 603, 201, 'ZS_DC2_VSAN201_202612', 'SZ_ESX_PROD_DC2_VSP5600_A', 'SMART_ZONE', 'ESX01_DC2_HBA0',   '21:00:00:24:ff:22:aa:01', 'VSP5600_DC2_CL1A', '50:06:0e:80:08:2c:3d:00', TRUE);

-- =============================================================================
-- 4. Hitachi NAS (HNAS Clusters, EVSs, Spans & Filesystems)
-- =============================================================================
INSERT INTO hnas_clusters (cluster_id, dc_id, cluster_name, model, node_count, firmware_version, smu_ip, admin_ip, backing_vsp_array_id, status) VALUES
    (701, 1, 'HNAS5300-DC1-CL01', 'HNAS 5300', 2, '14.8.7824.02', '10.10.40.10', '10.10.40.11', 101, 'ONLINE'),
    (702, 2, 'HNAS5300-DC2-CL01', 'HNAS 5300', 2, '14.8.7824.02', '10.20.40.10', '10.20.40.11', 201, 'ONLINE');

INSERT INTO hnas_evs (evs_id, cluster_id, evs_number, evs_name, service_ip, vlan_id, ad_domain, protocols, status) VALUES
    (7101, 701, 1, 'EVS_CORP_SMB_DC1',  '10.10.41.20', 410, 'CORP.LOCAL', 'SMB3',       'ONLINE'),
    (7102, 701, 2, 'EVS_ENG_NFS_DC1',   '10.10.42.20', 420, NULL,         'NFSv3,NFSv4','ONLINE'),
    (7103, 702, 1, 'EVS_CORP_SMB_DC2',  '10.20.41.20', 410, 'CORP.LOCAL', 'SMB3',       'ONLINE'),
    (7104, 702, 2, 'EVS_ENG_NFS_DC2',   '10.20.42.20', 420, NULL,         'NFSv3,NFSv4','ONLINE');

INSERT INTO hnas_spans_filesystems (fs_id, cluster_id, evs_id, span_name, fs_name, capacity_tb, used_tb, dedup_enabled, snapshot_reserve_pct, replication_policy, dr_peer_fs_name, nfs_export_count, smb_share_count, status) VALUES
    (7201, 701, 7101, 'SPAN_DC1_01', 'FS_CORP_HOME_DC1',    80.0, 54.2, TRUE,  10, 'HNAS_FILE_REPL_ASYNC', 'FS_CORP_HOME_DC2',   0, 24, 'MOUNTED'),
    (7202, 701, 7101, 'SPAN_DC1_01', 'FS_FINANCE_SMB_DC1',  40.0, 28.9, TRUE,  15, 'HNAS_FILE_REPL_ASYNC', 'FS_FINANCE_SMB_DC2', 0, 12, 'MOUNTED'),
    (7203, 701, 7102, 'SPAN_DC1_01', 'FS_ENG_BUILDS_DC1',  100.0, 71.5, TRUE,  10, 'HNAS_FILE_REPL_ASYNC', 'FS_ENG_BUILDS_DC2', 18,  0, 'MOUNTED'),
    (7204, 702, 7103, 'SPAN_DC2_01', 'FS_CORP_HOME_DC2',    80.0, 54.1, TRUE,  10, 'HNAS_FILE_REPL_ASYNC', 'FS_CORP_HOME_DC1',   0, 24, 'MOUNTED'),
    (7205, 702, 7103, 'SPAN_DC2_01', 'FS_FINANCE_SMB_DC2',  40.0, 28.9, TRUE,  15, 'HNAS_FILE_REPL_ASYNC', 'FS_FINANCE_SMB_DC1', 0, 12, 'MOUNTED'),
    (7206, 702, 7104, 'SPAN_DC2_01', 'FS_ENG_BUILDS_DC2',  100.0, 71.2, TRUE,  10, 'HNAS_FILE_REPL_ASYNC', 'FS_ENG_BUILDS_DC1', 18,  0, 'MOUNTED');

-- =============================================================================
-- 5. Hitachi Content Platform (HCP) Classic (Clusters, Tenants, Namespaces)
-- =============================================================================
INSERT INTO hcp_clusters (hcp_id, dc_id, cluster_name, fqdn, hcp_version, node_model, node_count, protection_level, total_capacity_tb, used_capacity_tb, object_count, mgmt_ip, status) VALUES
    (801, 1, 'HCP-DC1-PROD01', 'hcp-dc1.storage.corp.local', '9.6.1.12', 'G11/S11', 8, 'EC-6+3', 1800.0, 1142.5, 485200000, '10.10.50.10', 'HEALTHY'),
    (802, 2, 'HCP-DC2-PROD01', 'hcp-dc2.storage.corp.local', '9.6.1.12', 'G11/S11', 8, 'EC-6+3', 1800.0, 1138.9, 484950000, '10.20.50.10', 'HEALTHY');

INSERT INTO hcp_tenants (tenant_id, hcp_id, tenant_name, hard_quota_tb, soft_quota_pct, used_tb, object_count, auth_type, compliance_mode, replication_link_name, peer_hcp_id, status) VALUES
    (8101, 801, 'tenant-sec-archive', 600.0, 85, 448.2, 210500000, 'AD',    'COMPLIANCE', 'REPL_HCP_DC1_DC2_COMP', 802, 'ACTIVE'),
    (8102, 801, 'tenant-med-imaging', 750.0, 85, 512.4, 192300000, 'AD',    'ENTERPRISE', 'REPL_HCP_DC1_DC2_ENT',  802, 'ACTIVE'),
    (8103, 801, 'tenant-backup-s3',   450.0, 80, 181.9,  82400000, 'LOCAL', 'ENTERPRISE', 'REPL_HCP_DC1_DC2_ENT',  802, 'ACTIVE'),
    (8104, 802, 'tenant-sec-archive', 600.0, 85, 448.0, 210480000, 'AD',    'COMPLIANCE', 'REPL_HCP_DC1_DC2_COMP', 801, 'ACTIVE'),
    (8105, 802, 'tenant-med-imaging', 750.0, 85, 510.1, 192150000, 'AD',    'ENTERPRISE', 'REPL_HCP_DC1_DC2_ENT',  801, 'ACTIVE'),
    (8106, 802, 'tenant-backup-s3',   450.0, 80, 180.8,  82320000, 'LOCAL', 'ENTERPRISE', 'REPL_HCP_DC1_DC2_ENT',  801, 'ACTIVE');

INSERT INTO hcp_namespaces (namespace_id, tenant_id, hcp_id, namespace_name, hard_quota_tb, used_tb, object_count, protocol_s3, protocol_hs3_rest, protocol_nfs, versioning_enabled, retention_default_days, shredding_enabled, mqe_search_enabled, status) VALUES
    (8201, 8101, 801, 'ns-sec-17a4-worm',   400.0, 312.6, 145000000, TRUE,  TRUE, FALSE, TRUE, 2555, TRUE,  TRUE,  'ONLINE'),
    (8202, 8101, 801, 'ns-email-journal',   200.0, 135.6,  65500000, TRUE,  TRUE, FALSE, TRUE, 1825, FALSE, TRUE,  'ONLINE'),
    (8203, 8102, 801, 'ns-pacs-dicom',      750.0, 512.4, 192300000, TRUE,  TRUE, TRUE,  TRUE,  365, FALSE, TRUE,  'ONLINE'),
    (8204, 8103, 801, 'ns-veeam-immutable', 450.0, 181.9,  82400000, TRUE,  TRUE, FALSE, TRUE,   90, FALSE, FALSE, 'ONLINE'),
    (8205, 8104, 802, 'ns-sec-17a4-worm',   400.0, 312.5, 144990000, TRUE,  TRUE, FALSE, TRUE, 2555, TRUE,  TRUE,  'ONLINE'),
    (8206, 8104, 802, 'ns-email-journal',   200.0, 135.5,  65490000, TRUE,  TRUE, FALSE, TRUE, 1825, FALSE, TRUE,  'ONLINE'),
    (8207, 8105, 802, 'ns-pacs-dicom',      750.0, 510.1, 192150000, TRUE,  TRUE, TRUE,  TRUE,  365, FALSE, TRUE,  'ONLINE'),
    (8208, 8106, 802, 'ns-veeam-immutable', 450.0, 180.8,  82320000, TRUE,  TRUE, FALSE, TRUE,   90, FALSE, FALSE, 'ONLINE');

-- =============================================================================
-- 6. Operations & Audit Log
-- =============================================================================
INSERT INTO storage_change_log (dc_id, platform, asset_name, ticket_ref, engineer, command_or_action, severity, executed_at) VALUES
    (1, 'RAIDCOM',     'VSP5600-DC1-01',    'CHG0048101', 'npatterson', 'raidcom add ldev -ldev_id 00:10:01 -pool 0 -capacity 16384G -IH100', 'CHANGE',  '2026-12-10T15:20:00Z'),
    (1, 'RAIDCOM',     'VSP5600-DC1-01',    'CHG0048101', 'npatterson', 'paircreate -g CG_VMW_PROD_GAD -d vmw_ds02 -vl -f never -IH100',     'CHANGE',  '2026-12-10T15:45:00Z'),
    (1, 'CISCO_MDS',   'MDS9710-DC1-FAB-A', 'INC0091204', 'npatterson', 'Low SFP Rx optical power (-7.8 dBm) & 19 CRC errors on fc1/11',     'WARNING', '2026-12-13T21:10:00Z'),
    (2, 'CISCO_MDS',   'MDS9710-DC2-FAB-B', 'INC0091219', 'npatterson', 'Low SFP Rx optical power (-8.4 dBm) & 34 CRC errors on fc1/1',      'WARNING', '2026-12-14T08:05:00Z'),
    (1, 'HNAS',        'HNAS5300-DC1-CL01', 'CHG0048220', 'npatterson', 'ssc filesystem-expand FS_ENG_BUILDS_DC1 20T && verify repl sync',   'CHANGE',  '2026-12-12T18:30:00Z'),
    (1, 'HCP_CLASSIC', 'HCP-DC1-PROD01',    'CHG0048255', 'npatterson', 'Verified WORM retention 2555d & EC-6+3 link REPL_HCP_DC1_DC2_COMP', 'INFO',    '2026-12-14T11:00:00Z');

COMMIT;

ANALYZE;
CHECKPOINT;
EOF

echo "Seeding Hitachi dual-DC storage data into: ${DB_PATH}"
"${SANDB_CMD[@]}" -db "${DB_PATH}" -f "${SQL_FILE}"

echo ""
echo "=== 1. Dual-DC Block / File / Object Capacity Summary ==="
"${SANDB_CMD[@]}" -db "${DB_PATH}" -c "
WITH vsp_cap AS (
    SELECT dc_id, COUNT(*) AS vsp_arrays, ROUND(SUM(usable_tb), 1) AS vsp_usable_tb
    FROM vsp_arrays GROUP BY dc_id
),
hnas_cap AS (
    SELECT c.dc_id, ROUND(SUM(f.used_tb), 1) AS hnas_used_tb
    FROM hnas_spans_filesystems f
    JOIN hnas_clusters c ON f.cluster_id = c.cluster_id
    GROUP BY c.dc_id
),
hcp_cap AS (
    SELECT dc_id, ROUND(SUM(used_capacity_tb), 1) AS hcp_used_tb
    FROM hcp_clusters GROUP BY dc_id
)
SELECT d.dc_code, v.vsp_arrays, v.vsp_usable_tb, n.hnas_used_tb, h.hcp_used_tb
FROM datacenters d
JOIN vsp_cap  v ON v.dc_id = d.dc_id
JOIN hnas_cap n ON n.dc_id = d.dc_id
JOIN hcp_cap  h ON h.dc_id = d.dc_id
ORDER BY d.dc_id ASC;
"

echo ""
echo "=== 2. Cross-DC VSP Replication Pairs (GAD / HUR) ==="
"${SANDB_CMD[@]}" -db "${DB_PATH}" -c "
SELECT r.pair_type, r.copy_group_name, r.pair_name,
       pa.array_name AS pvol_array, pl.ldev_hex AS pvol_ldev,
       sa.array_name AS svol_array, sl.ldev_hex AS svol_ldev,
       r.pair_status, r.rpo_seconds
FROM vsp_replication_pairs r
JOIN vsp_arrays pa ON r.pvol_array_id = pa.array_id
JOIN vsp_ldevs  pl ON r.pvol_ldev_id  = pl.ldev_id
JOIN vsp_arrays sa ON r.svol_array_id = sa.array_id
JOIN vsp_ldevs  sl ON r.svol_ldev_id  = sl.ldev_id
ORDER BY r.pair_type, r.copy_group_name, r.pair_name;
"

echo ""
echo "=== 3. Cisco MDS Ports with CRC Errors or Low Rx Optical Power (< -6.0 dBm) ==="
"${SANDB_CMD[@]}" -db "${DB_PATH}" -c "
SELECT d.dc_code, s.switch_name, p.interface_name, p.device_alias,
       p.rx_power_dbm, p.crc_errors, p.link_resets
FROM mds_fc_ports p
JOIN mds_switches s ON p.switch_id = s.switch_id
JOIN datacenters  d ON s.dc_id = d.dc_id
WHERE p.crc_errors > 0 OR p.rx_power_dbm < -6.0
ORDER BY p.crc_errors DESC;
"

echo ""
echo "=== 4. HCP Classic Tenant Utilization Across Data Centers ==="
"${SANDB_CMD[@]}" -db "${DB_PATH}" -c "
SELECT d.dc_code, c.cluster_name, t.tenant_name, t.compliance_mode,
       t.used_tb, t.hard_quota_tb, ROUND((t.used_tb / t.hard_quota_tb) * 100.0, 1) AS used_pct
FROM hcp_tenants t
JOIN hcp_clusters c ON t.hcp_id = c.hcp_id
JOIN datacenters  d ON c.dc_id = d.dc_id
ORDER BY used_pct DESC, d.dc_code ASC;
"
