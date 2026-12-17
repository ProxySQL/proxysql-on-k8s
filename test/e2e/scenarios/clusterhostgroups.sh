#!/usr/bin/env bash
# Scenario: mysqlGaleraHostgroups and mysqlGroupReplicationHostgroups reach
# ProxySQL's runtime through the shared LOAD MYSQL SERVERS, with every column
# rendered, and are cleared on ProxySQLConfig deletion. No backend database:
# the monitor is disabled, so this proves the operator's table path, not
# Galera / Group Replication placement (that needs real clustered backends).

scenario_clusterhostgroups() {
  local ns=e2e-clusterhg
  kubectl create ns "$ns" >/dev/null
  kubectl -n "$ns" apply -f - >/dev/null <<'YAML'
apiVersion: proxysql.com/v1alpha1
kind: ProxySQLCluster
metadata: {name: pxc}
spec:
  replicas: 1
  persistence: {enabled: false}
  protocols: {mysql: {enabled: true}, pgsql: {enabled: false}}
---
apiVersion: proxysql.com/v1alpha1
kind: ProxySQLConfig
metadata: {name: pxcfg}
spec:
  clusterRef: {name: pxc}
  mysqlServers:
    - {hostgroup: 10, hostname: 10.9.9.1, port: 3306}
    - {hostgroup: 20, hostname: 10.9.9.2, port: 3306}
    - {hostgroup: 40, hostname: 10.9.9.3, port: 3306}
  mysqlGaleraHostgroups:
    - {writerHostgroup: 10, backupWriterHostgroup: 11, readerHostgroup: 20, offlineHostgroup: 30, maxWriters: 2, writerIsAlsoReader: 1, maxTransactionsBehind: 50, comment: galera}
  mysqlGroupReplicationHostgroups:
    - {writerHostgroup: 40, backupWriterHostgroup: 41, readerHostgroup: 50, offlineHostgroup: 60, active: false}
  mysqlVariables:
    mysql-monitor_enabled: "false"
YAML
  wait_pod_ready "$ns" pxc-0 || { fail "pxc-0 not Ready"; dump_ns "$ns"; return 1; }
  wait_config_synced "$ns" pxcfg 1 120 || { dump_ns "$ns"; return 1; }

  local radmin out t
  radmin="$(radmin_pw "$ns" pxc)"
  # adminq: admin_query with duplicate output lines folded. The one-shot
  # `kubectl run --rm -i` client can print its output twice (attach plus log
  # fallback) on a fresh namespace; writer_hostgroup is the primary key of
  # both tables and COUNT(*) is one row, so folding cannot hide a real row.
  adminq() { sort -u <<<"$(admin_query "$ns" pxc "$radmin" "$1")"; }

  out="$(adminq "SELECT writer_hostgroup,backup_writer_hostgroup,reader_hostgroup,offline_hostgroup,active,max_writers,writer_is_also_reader,max_transactions_behind,comment FROM runtime_mysql_galera_hostgroups")"
  [[ "$out" == $'10\t11\t20\t30\t1\t2\t1\t50\tgalera' ]] || { fail "clusterhostgroups: galera row not in runtime: '$out'"; dump_ns "$ns"; return 1; }
  out="$(adminq "SELECT writer_hostgroup,backup_writer_hostgroup,reader_hostgroup,offline_hostgroup,active,max_writers,writer_is_also_reader,max_transactions_behind FROM runtime_mysql_group_replication_hostgroups")"
  [[ "$out" == $'40\t41\t50\t60\t0\t1\t0\t0' ]] || { fail "clusterhostgroups: group replication row not in runtime: '$out'"; dump_ns "$ns"; return 1; }
  log "clusterhostgroups: both rows present in runtime with every column"

  # The CRD rejects a row ProxySQL's CHECK constraint would refuse.
  out="$(kubectl -n "$ns" patch proxysqlconfig pxcfg --type=merge \
    -p '{"spec":{"mysqlGaleraHostgroups":[{"writerHostgroup":10,"backupWriterHostgroup":11,"readerHostgroup":10,"offlineHostgroup":30}]}}' 2>&1 || true)"
  grep -q "must all be different" <<<"$out" || { fail "clusterhostgroups: invalid row was not rejected: '$out'"; dump_ns "$ns"; return 1; }
  log "clusterhostgroups: CRD rejected a row with duplicate hostgroups"

  kubectl -n "$ns" delete proxysqlconfig pxcfg --timeout=90s >/dev/null \
    || { fail "clusterhostgroups: pxcfg not gone after 90s"; dump_ns "$ns"; return 1; }
  for t in mysql_galera_hostgroups runtime_mysql_galera_hostgroups mysql_group_replication_hostgroups runtime_mysql_group_replication_hostgroups; do
    out="$(adminq "SELECT COUNT(*) FROM $t")"
    [[ "$out" == "0" ]] || { fail "clusterhostgroups: $t not cleaned up (got '$out')"; dump_ns "$ns"; return 1; }
  done
  log "clusterhostgroups: both tables cleaned up (disk + runtime) on CR deletion"

  kubectl delete ns "$ns" --wait=false >/dev/null
}
