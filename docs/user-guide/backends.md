# Connecting backends

How to point ProxySQL at real databases: the ready-made cookbooks for
Kubernetes-native database operators, the pattern for external (non-K8s)
backends, and the requirements — monitor user, TLS, failover stance —
that apply to both. The mechanics of `mysqlServers` / `pgsqlServers` are
covered in [Configuration](./configuration.md); this page is about
choosing and wiring a topology.

## The cookbooks (Kubernetes-native backends)

[`examples/`](../../examples/README.md) ships six end-to-end recipes.
Each contains a `backend.yaml` (the database operator's own CR), a
`proxysql.yaml` (`ProxySQLCluster` + `ProxySQLConfig`), and a README
with install order and a smoke test. They are the fastest way to a
working stack — start from the one closest to your backend and edit the
server lists.

| Cookbook | Backend | One-liner |
| --- | --- | --- |
| [`mysql/oracle-mysql-operator/`](../../examples/mysql/oracle-mysql-operator/) | Oracle MySQL Operator (InnoDB Cluster) | ProxySQL replaces MySQL Router, targeting per-pod DNS of the instances. |
| [`mysql/percona-ps/`](../../examples/mysql/percona-ps/) | Percona Operator for MySQL Server (async replication) | Per-pod DNS + replication hostgroups; writer/reader split follows `read_only`. |
| [`mysql/percona-pxc/`](../../examples/mysql/percona-pxc/) | Percona Operator for PXC (Galera) | Multi-primary Galera behind the `<name>-pxc` Service. |
| [`mysql/mariadb-operator/`](../../examples/mysql/mariadb-operator/) | mariadb-operator (async replication) | `<name>-primary` / `<name>-secondary` Services as writer/reader hostgroups. |
| [`postgresql/cloudnativepg/`](../../examples/postgresql/cloudnativepg/) | CloudNativePG | `-rw` Service is always the primary (CNPG repoints it on failover), `-ro` the standbys. |
| [`postgresql/crunchy-pgo/`](../../examples/postgresql/crunchy-pgo/) | Crunchy PGO | `<name>-primary` / `<name>-replicas` Services. |

Plus shared load generators under
[`examples/loadgen/`](../../examples/loadgen/): a sysbench Job (MySQL,
port 6033) and a pgbench Job (PostgreSQL, port 6133).

Conventions the cookbooks share — worth keeping in your own configs:

- Hostgroup `0` = writer/primary, hostgroup `1` = reader pool.
- `mysqlUsers`/`pgsqlUsers` reference the backend operator's *own*
  credential Secret via `passwordSecretRef` — no copying passwords.
- One namespace per stack so several cookbooks can coexist.

Two distinct patterns appear in the server lists, pick deliberately:

- **Role Services** (CNPG `-rw`/`-ro`, MariaDB `-primary`): the backend
  operator already routes the Service to the current primary, so
  ProxySQL needs no failover handling at all — one hostname per
  hostgroup, done.
- **Per-pod DNS + replication hostgroups** (Percona PS, Oracle): list
  every node and let ProxySQL's monitor place each one by its
  `read_only` flag. Required when you want per-node weights, lag-based
  exclusion (`maxReplicationLag`), or there is no role Service.

## External (non-Kubernetes) backends

Managed cloud databases, VMs, bare-metal replication chains — anything
reachable only by address — work with the exact same `ProxySQLConfig`;
there is nothing Kubernetes-specific about a `hostname`:

```yaml
apiVersion: proxysql.com/v1alpha1
kind: ProxySQLConfig
metadata:
  name: external-mysql
spec:
  clusterRef: {name: proxysql}
  mysqlServers:
    # List every node in the WRITER hostgroup; the monitor demotes the
    # read_only ones to the reader hostgroup within ~1.5s.
    - {hostgroup: 0, hostname: db-1.example.internal, port: 3306, useSSL: true}
    - {hostgroup: 0, hostname: db-2.example.internal, port: 3306, useSSL: true}
    - {hostgroup: 0, hostname: db-3.example.internal, port: 3306, useSSL: true,
       maxReplicationLag: 10}
  mysqlReplicationHostgroups:
    - {writerHostgroup: 0, readerHostgroup: 1, checkType: read_only}
  mysqlUsers:
    - username: app
      defaultHostgroup: 0
      passwordSecretRef: {name: external-db-creds, key: app-password}
  mysqlVariables:
    # Tune how fast ProxySQL follows a read_only flip (milliseconds).
    mysql-monitor_read_only_interval: "1500"
    mysql-monitor_read_only_timeout: "500"
```

### The failover stance: follow, never manage

For external backends, **ProxySQL-native replication hostgroups +
`read_only` monitoring is the supported failover mechanism** — and the
operator's role ends there. Whoever is the HA authority (the cloud
provider's control plane, Orchestrator/MHA, your platform's promotion
scripts, Group Replication election) flips `read_only` or repoints an
endpoint; ProxySQL follows within the monitor interval. The operator
never probes topology and never promotes — a dead primary with nothing
promoted means the writer hostgroup drains and writes fail *correctly*,
because two promotion authorities racing each other is how split-brain
happens. If your backends have no HA authority at all, that is an
availability problem the proxy layer cannot fix: run one. Full
trade-off analysis in the
[external-failover design decision](../superpowers/specs/2026-06-10-external-failover-design.md).

`checkType` selects what the monitor polls: `read_only` (default),
`innodb_read_only`, `super_read_only`, or the `|`/`&` combinations.

### Backend requirements checklist

- **Network reachability** from the pod network to the backend
  addresses/ports (VPC peering, firewall rules for the cluster's egress).
- **The monitor user** (next section).
- **Frontend users exist on the backend** with the same username and
  password that the `passwordSecretRef` resolves to — ProxySQL
  authenticates the client itself, then opens backend connections with
  the same credentials.
- **TLS to the backend** where required: `useSSL: true` per
  `mysqlServers` / `pgsqlServers` entry.

## The monitor user

ProxySQL's monitor module logs into every backend to run connect, ping,
and `read_only` checks. The bootstrap cnf uses the auth Secret's
`monitor-password` and the optional `monitor_username`. Without the
username key, it uses `monitor`.
A single failed check does not shun a backend: ProxySQL requires
consecutive failures (`mysql-monitor_ping_max_failures` /
`pgsql-monitor_ping_max_failures`, default 3) before it marks an
otherwise-healthy server SHUNNED — brief monitor blips are absorbed.
Three ways to make it work, in order of preference:

1. **Create the user on the backends** with the operator-minted
   password:

   ```bash
   MONPW=$(kubectl get secret proxysql \
     -o jsonpath='{.data.monitor-password}' | base64 -d)
   # On the primary:
   #   CREATE USER 'monitor'@'%' IDENTIFIED BY '<MONPW>';
   #   GRANT USAGE, REPLICATION CLIENT ON *.* TO 'monitor'@'%';
   ```

2. **Point ProxySQL at an existing backend user** by setting the
   username and password in the cluster's auth Secret. Keep the Secret
   values in sync with the backend account:

   ```yaml
   stringData:
     monitor_username: monitor_ro
     monitor-password: "<the backend's monitor password>"
   ```

   The operator uses this pair for both MySQL and PostgreSQL when both
   protocols are enabled. `ProxySQLConfig` variable maps cannot set the
   monitor username or password.

3. **Disable the monitor** (`mysql-monitor_enabled: "false"`) — only
   sensible without replication hostgroups, e.g. a single backend behind
   a role Service.

A misconfigured monitor is the classic silent failure: backends get
**SHUNNED** despite being perfectly healthy, and
`ProxySQLConfig.status.shunnedBackends` climbs. Diagnosis steps in
[Operations](./operations.md#troubleshooting).

## Drift detection and replication hostgroups

The operator's drift detection enforces **membership, not placement**.
For every hostgroup covered by a `mysqlReplicationHostgroups` pair, a
listed server counts as converged when runtime holds it in *either*
hostgroup of the pair — so the monitor demoting a writer to the reader
hostgroup on a `read_only` flip, promoting a replica during failover, or
mirroring the writer into the reader hostgroup
(`mysql-monitor_writer_is_also_reader`) is ProxySQL doing its job, never
drift. The same goes for health status: a `SHUNNED` backend is present,
not drifted. (A server you take out of rotation on purpose with
`status: OFFLINE_SOFT` or `OFFLINE_HARD` is the exception: losing that
status at runtime *is* drift and is re-pushed — see
[admin-tables.md](../reference/admin-tables.md#drift-detection-coverage).) What *is* drift: a listed server missing from every
hostgroup of its pair, or an unknown server appearing in one — both
trigger a re-push. Galera and Group Replication backends work the same
way through `mysqlGaleraHostgroups` and `mysqlGroupReplicationHostgroups`:
all four hostgroups of a row (writer, backup writer, reader, offline) form
one class, so the Galera or Group Replication monitor moving a node among
them is not drift. A row with `active: false` has no monitor, so its
hostgroups are not joined. Hostgroups not covered by any pair or active row keep exact
placement enforcement (without a pair, nothing may legitimately move a
server), and `pgsqlServers` are always exact — this operator exposes no
PostgreSQL replication-hostgroup field. If you configure pgsql
replication hostgroups out-of-band via `sqlStatements`, pgsql drift
detection will fight the monitor's placement moves exactly as described
in [#34](https://github.com/ProxySQL/proxysql-on-k8s/issues/34) — don't.

One transient to know about: when a re-push *does* happen on a config
with replication hostgroups — a spec change, or healing real drift — the
full table write momentarily resets servers to the spec's static
placement. The monitor re-places them within one
`mysql-monitor_read_only_interval` (1.5 s by default). That window only
opens on actual changes, not on the periodic resync of a converged
cluster.

## What's coming: backend auto-discovery

For Kubernetes-native backends, watching the backend operator's CR
status and mapping roles to hostgroups automatically — no hand-written
server lists — is on the roadmap as
[backend auto-discovery (#22)](https://github.com/ProxySQL/proxysql-on-k8s/issues/22),
with a design sketch in
[`docs/superpowers/specs/2026-06-10-backend-autodiscovery-design.md`](../superpowers/specs/2026-06-10-backend-autodiscovery-design.md).
Roadmap, not promise: everything on this page works without it, and the
explicit `mysqlServers`/`pgsqlServers` lists remain fully supported.

## Next

- [Tutorial 01 — first cluster](../tutorials/01-first-cluster.md) and
  [Tutorial 03 — PostgreSQL](../tutorials/03-postgresql.md).
- [Configuration](./configuration.md) — query routing on top of these
  backends.
