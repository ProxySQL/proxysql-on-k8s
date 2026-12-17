# ProxySQLConfig API reference

Complete field-by-field reference for the `ProxySQLConfig` custom resource
(`proxysql.com/v1alpha1`): the declarative ProxySQL configuration the
operator pushes to a target `ProxySQLCluster` over its admin port. Fields map
1:1 to ProxySQL admin tables; the exact column mapping and the SQL defaults
emitted for unset fields are in the [admin tables reference](admin-tables.md).
For task-oriented guidance see the
[configuration user guide](../user-guide/configuration.md) and the
[backends guide](../user-guide/backends.md).

| | |
|---|---|
| API group/version | `proxysql.com/v1alpha1` |
| Kind | `ProxySQLConfig` |
| Short name | `pxcfg` (`kubectl get pxcfg`) |
| Scope | Namespaced |
| Subresources | `status` |
| Printer columns | `Cluster`, `Synced`, `Drifted`, `Last-Sync`, `Age` |

A `ProxySQLConfig` normally owns no Kubernetes objects; reconciling it produces
SQL writes (DELETE/INSERT/LOAD/SAVE per table, UPDATE for variables) on every
ready replica of the referenced cluster, connecting as `radmin` (ProxySQL
restricts the `admin` account to localhost). When
`spec.plugin.aws.dbProxy` is present, the same reconciler also uses the AWS
plugin's signed RDS API. A finalizer
(`proxysql.com/config-cleanup`) clears the managed tables on deletion — see
the [annotations & finalizers reference](annotations.md).

## List uniqueness keys

Every list field is `listType=map`, so the API server rejects duplicates at
admission (and server-side apply merges per-key):

| Field | Map keys |
|---|---|
| `mysqlServers` | `hostgroup`, `hostname`, `port` |
| `mysqlUsers` | `username` |
| `mysqlQueryRules` | `ruleId` |
| `mysqlReplicationHostgroups` | `writerHostgroup` |
| `mysqlGaleraHostgroups` | `writerHostgroup` |
| `mysqlGroupReplicationHostgroups` | `writerHostgroup` |
| `mysqlHostgroupAttributes` | `hostgroup` |
| `pgsqlServers` | `hostgroup`, `hostname`, `port` |
| `pgsqlUsers` | `username` |
| `pgsqlQueryRules` | `ruleId` |
| `proxysqlServers` | `hostname`, `port` |

Note: because `port` participates in the server keys and is defaulted at
admission (3306/5432/6032), two entries differing only in an
explicit-vs-defaulted port are still distinct rows.

## Spec

### clusterRef

| Field | Type | Default | Validation | Description |
|---|---|---|---|---|
| `clusterRef.name` | `string` | — | required; **immutable** (CEL `self == oldSelf` on `clusterRef`) | Name of the target `ProxySQLCluster` in the **same namespace**. A missing cluster sets `ClusterFound=False` and retries every 5s. |

`clusterRef` cannot change after creation. An update that changes it is
rejected at admission with `clusterRef is immutable; delete and recreate the
ProxySQLConfig to target another cluster`; updates to any other field are
accepted. To point a config at another cluster, delete it and create a new
one. Deletion runs the `proxysql.com/config-cleanup` finalizer against the
**old** cluster, so the managed tables there are cleared first.

### version and RDS-compatible config

| Field | Type | Default | Validation | Description |
|---|---|---|---|---|
| `version` | `int64` | `0` | min 0 | Product configuration version shared by native and RDS-compatible state. |
| `plugin.aws.dbProxy` | `*AWSDBProxySpec` | none | typed RDS request fields | RDS-compatible proxy settings, one default target group, request-shaped target identifiers, and tags. The proxy name is derived from the referenced cluster name. |

The operator generates one internal SigV4 credential per cluster and preserves
it in `<cluster>-rds-api`. The agent-provided bootstrap ConfigMap remains
opaque to the operator. Neither credential value appears in status.

The same controller reconciles native and RDS-compatible state as one config.
It uses Admin SQL for native tables and the plugin's signed HTTPS RDS API for
the RDS section. Status advances `observedVersion` only after both domains are
verified on every ready replica. `status.replicas` reports a safe per-pod reason
without credentials, passwords, signed requests, or fetched secret values.

When `dbProxy` is present, the AWS plugin owns MySQL servers, users,
replication hostgroups, hostgroup attributes, Aurora hostgroups, and RDS
blue-green hostgroups. Native reconciliation leaves those categories untouched
and continues to manage query rules, variables, ProxySQL peers, PostgreSQL
state, and explicit SQL statements.

### mysqlServers

Maps to `mysql_servers`. CRD-level defaults below; unset optional fields are
emitted as the ProxySQL column default — see
[admin-tables.md](admin-tables.md#mysql_servers).

| Field | Type | Default | Validation | Description |
|---|---|---|---|---|
| `hostgroup` | `int32` | — | required (map key) | `hostgroup_id`. |
| `hostname` | `string` | — | required (map key) | Backend MySQL host. |
| `port` | `int32` | `3306` (CRD; sync also falls back to 3306) | map key | Backend port. |
| `weight` | `*int32` | unset → SQL `1` | — | Load-balancing weight. |
| `maxConnections` | `*int32` | unset → SQL `1000` | — | Per-server connection cap. |
| `maxReplicationLag` | `*int32` | unset → SQL `0` (disabled) | — | Shun the server when seconds-behind-master exceeds this. |
| `useSSL` | `*bool` | unset → SQL `0` | — | TLS to the backend. |
| `status` | `string` | unset → SQL `'ONLINE'` | enum `ONLINE`, `OFFLINE_SOFT`, `OFFLINE_HARD` | Administrative `mysql_servers.status`. `OFFLINE_SOFT` drains the server (no new connections; existing ones finish), `OFFLINE_HARD` takes it out of routing at once. `SHUNNED` is not accepted — it is ProxySQL's monitor verdict, not configuration. An explicit `OFFLINE_*` value is drift-tracked: see [admin-tables.md](admin-tables.md#drift-detection-coverage). |
| `comment` | `string` | `''` | — | Free text. |

### mysqlUsers

Maps to `mysql_users`. Passwords are **never inline** — each entry references
a Secret key; the resolved password is pushed to ProxySQL and never written
back to the CR or status.

| Field | Type | Default | Validation | Description |
|---|---|---|---|---|
| `username` | `string` | — | required (map key) | Frontend/backend username. |
| `passwordSecretRef` | `corev1.SecretKeySelector` | — | required | Secret (same namespace) + key holding the password. A missing Secret/key sets `Ready=False`/`UserSecretError`. Changes to the referenced Secret trigger an immediate re-reconcile (Secret watch). |
| `defaultHostgroup` | `int32` | `0` (CRD) | — | Hostgroup for queries matching no rule. |
| `active` | `*bool` | unset → SQL `1` | — | Row active flag. |
| `maxConnections` | `*int32` | unset → SQL `10000` | — | Per-user frontend connection cap. |
| `useSSL` | `*bool` | unset → SQL `0` | — | Require TLS for this user. |
| `defaultSchema` | `string` | `''` | — | Default schema. |
| `transactionPersistent` | `*bool` | unset → SQL `1` | — | Pin a transaction to one hostgroup. |
| `comment` | `string` | `''` | — | Free text. |

### mysqlQueryRules

Maps to `mysql_query_rules`. Rules are inserted in ascending `ruleId` order.
For unset optional fields ProxySQL semantics depend on NULL vs `''` /
defaults — exact SQL in [admin-tables.md](admin-tables.md#mysql_query_rules).

| Field | Type | Default | Validation | Description |
|---|---|---|---|---|
| `ruleId` | `int32` | — | required (map key) | `rule_id`; also evaluation order. |
| `active` | `*bool` | unset → SQL `1` | — | A declared rule defaults to active (note: this differs from ProxySQL's own column default of 0). |
| `username` | `string` | unset → `''` | — | Match only this user's queries. |
| `schemaName` | `string` | unset → `''` | — | Match only this schema. |
| `matchPattern` | `string` | unset → `''` | — | Regex against the raw query text. |
| `matchDigest` | `string` | unset → `''` | — | Regex against the query digest. |
| `destinationHostgroup` | `*int32` | unset → SQL `NULL` (no routing override) | — | Route matching queries here. |
| `replacePattern` | `string` | unset → SQL `NULL` (no rewrite) | — | Replacement text for `matchPattern` matches (query rewriting; RE2/PCRE backreferences like `\1`). An empty string cannot be expressed: `""` renders as `NULL` because `replace_pattern=''` would rewrite queries to the empty string. |
| `mirrorHostgroup` | `*int32` | unset → SQL `NULL` (no mirroring) | min 0 | Also send a copy of matching queries here. |
| `timeout` | `*int32` | unset → SQL `NULL` (`mysql-default_query_timeout`) | min 0 | Kill matching queries running longer than this (ms). |
| `delay` | `*int32` | unset → SQL `NULL` (no delay) | min 0 | Throttle matching queries by this many ms. |
| `errorMessage` | `string` | unset → SQL `NULL` (not blocked) | — | Block matching queries and return this message (query firewalling). Any non-NULL value blocks — an empty-string message cannot be expressed (renders as `NULL`). |
| `flagIn` | `*int32` | unset → SQL `0` (chain entry point) | min 0 | Rule evaluated only when the query's current flag equals this. |
| `flagOut` | `*int32` | unset → SQL `NULL` (keep current flag) | min 0 | Flag used for subsequent rule evaluation on match (chaining). |
| `log` | `*bool` | unset → SQL `NULL` (inherit default) | — | Log matching queries. |
| `cacheTTL` | `*int32` | unset → SQL `NULL` (no caching) | min 0 | Cache matching resultsets for this many ms. |
| `cacheEmptyResult` | `*bool` | unset → SQL `NULL` | — | Cache empty resultsets too; only meaningful with `cacheTTL`. |
| `apply` | `*bool` | unset → SQL `0` | — | Stop evaluating further rules on match. |
| `comment` | `string` | `''` | — | Free text. |

### mysqlReplicationHostgroups

Maps to `mysql_replication_hostgroups` — automatic writer/reader placement
based on the backend's read-only state.

| Field | Type | Default | Validation | Description |
|---|---|---|---|---|
| `writerHostgroup` | `int32` | — | required (map key) | Hostgroup for writable servers. |
| `readerHostgroup` | `int32` | — | required | Hostgroup for read-only servers. |
| `checkType` | `string` | `read_only` (CRD; sync also falls back to `read_only`) | enum: `read_only`, `innodb_read_only`, `super_read_only`, `read_only\|innodb_read_only`, `read_only&innodb_read_only` | Which backend variable(s) the monitor checks. |
| `comment` | `string` | `''` | — | Free text. |

### mysqlGaleraHostgroups and mysqlGroupReplicationHostgroups

Map to `mysql_galera_hostgroups` and `mysql_group_replication_hostgroups` —
automatic placement driven by ProxySQL's Galera (wsrep state) and Group
Replication monitors. ProxySQL 3.x gives both tables the same columns, so
both fields take the same row type. Unset optional fields emit the ProxySQL
column default (shown in the Default column). Both tables are loaded with
`mysql_servers` (see [admin-tables.md](admin-tables.md)).

| Field | Type | Default | Validation | Description |
|---|---|---|---|---|
| `writerHostgroup` | `int32` | — | required (map key), min 0 | Hostgroup for the active writer(s). |
| `backupWriterHostgroup` | `int32` | — | required, min 0 | Writers beyond `maxWriters`. |
| `readerHostgroup` | `int32` | — | required, min 1 | Hostgroup for readers. |
| `offlineHostgroup` | `int32` | — | required, min 0 | Nodes the monitor finds unhealthy. |
| `active` | `*bool` | unset → SQL `1` | — | Enables the row. |
| `maxWriters` | `*int32` | unset → SQL `1` | min 0 | Servers kept in the writer hostgroup. |
| `writerIsAlsoReader` | `*int32` | unset → SQL `0` | enum: 0, 1, 2 | 0 writers are not readers, 1 writers and backup writers are also readers, 2 only backup writers are also readers. |
| `maxTransactionsBehind` | `*int32` | unset → SQL `0` | min 0 | Lag threshold in transactions; 0 does not turn the check off. Galera: a read-only node whose `wsrep_local_recv_queue` exceeds it moves to the offline hostgroup. Group Replication: a node behind by more than it for `mysql-monitor_groupreplication_max_transactions_behind_count` checks is SHUNNED and stays in its hostgroup. |
| `comment` | `string` | `''` | — | Free text. |

Row-level validation (CEL) mirrors ProxySQL's CHECK constraints: the four
hostgroups of a row must all differ. Across rows of one table ProxySQL also
requires `readerHostgroup`, `offlineHostgroup` and `backupWriterHostgroup` to
be unique; that is not checked at admission, and a violating spec fails the
table's INSERT on sync (surfaced in the `Degraded` condition).

### mysqlHostgroupAttributes

Maps to `mysql_hostgroup_attributes` — per-hostgroup connection handling.
Every column is NOT NULL with a ProxySQL default; unset fields emit the
column default (shown in the Default column).

| Field | Type | Default | Validation | Description |
|---|---|---|---|---|
| `hostgroup` | `int32` | — | required (map key), min 0 | `hostgroup_id`. |
| `maxNumOnlineServers` | `*int32` | unset → SQL `1000000` | 0–1000000 | Cap on servers treated as ONLINE. |
| `autocommit` | `*int32` | unset → SQL `-1` | enum: -1, 0, 1 | Enforce autocommit on backend connections: -1 don't enforce, 0 force off, 1 force on. |
| `freeConnectionsPct` | `*int32` | unset → SQL `10` | 0–100 | % of `mysql-max_connections` kept as warm free connections. |
| `initConnect` | `string` | unset → SQL `''` | — | SQL run on every new backend connection (overrides `mysql-init_connect`). |
| `multiplex` | `*bool` | unset → SQL `1` | — | Connection multiplexing for the hostgroup. |
| `connectionWarming` | `*bool` | unset → SQL `0` | — | Pre-open free connections up to `freeConnectionsPct`. |
| `throttleConnectionsPerSec` | `*int32` | unset → SQL `1000000` | 1–1000000 | Cap new backend connections/sec. |
| `ignoreSessionVariables` | `string` | unset → SQL `''` | must be valid JSON or unset | JSON array of session variables ProxySQL must not track, e.g. `["sql_log_bin"]`. |
| `comment` | `string` | `''` | — | Free text. |

### pgsqlServers

Maps to `pgsql_servers` (ProxySQL 3.x).

| Field | Type | Default | Validation | Description |
|---|---|---|---|---|
| `hostgroup` | `int32` | — | required (map key) | `hostgroup_id`. |
| `hostname` | `string` | — | required (map key) | Backend PostgreSQL host. |
| `port` | `int32` | `5432` (CRD; sync also falls back to 5432) | map key | Backend port. |
| `weight` | `*int32` | unset → SQL `1` | — | Load-balancing weight. |
| `maxConnections` | `*int32` | unset → SQL `1000` | — | Per-server connection cap. |
| `useSSL` | `*bool` | unset → SQL `0` | — | TLS to the backend. |
| `comment` | `string` | `''` | — | Free text. |

Declaring any `pgsqlServers`/`pgsqlUsers`/`pgsqlQueryRules` against a cluster
whose `protocols.pgsql` is disabled still pushes the rows (the admin tables
exist either way) but raises `Degraded=True`/`PgsqlDisabled` on the config.

### pgsqlUsers

Maps to `pgsql_users`.

| Field | Type | Default | Validation | Description |
|---|---|---|---|---|
| `username` | `string` | — | required (map key) | Username. |
| `passwordSecretRef` | `corev1.SecretKeySelector` | — | required | Secret + key holding the password (same semantics as `mysqlUsers`). |
| `defaultHostgroup` | `int32` | `0` | — | Default hostgroup. |
| `active` | `*bool` | unset → SQL `1` | — | Row active flag. |
| `comment` | `string` | `''` | — | Free text. |

### pgsqlQueryRules

Maps to `pgsql_query_rules`. ProxySQL 3.x carries the same
rewriting/mirroring/caching/chaining columns as `mysql_query_rules`, so the
fields mirror [mysqlQueryRules](#mysqlqueryrules) minus `username`,
`schemaName`, and `matchDigest`:

| Field | Type | Default | Validation | Description |
|---|---|---|---|---|
| `ruleId` | `int32` | — | required (map key) | `rule_id`. |
| `active` | `*bool` | unset → SQL `1` | — | Declared rules default to active. |
| `matchPattern` | `string` | unset → `''` | — | Regex against the query text. |
| `destinationHostgroup` | `*int32` | unset → SQL `NULL` | — | Routing target. |
| `replacePattern` | `string` | unset → SQL `NULL` | — | Query rewriting (same NULL-vs-`''` semantics as MySQL rules). |
| `mirrorHostgroup` | `*int32` | unset → SQL `NULL` | min 0 | Query mirroring. |
| `timeout` | `*int32` | unset → SQL `NULL` | min 0 | Kill timeout (ms). |
| `delay` | `*int32` | unset → SQL `NULL` | min 0 | Throttle delay (ms). |
| `errorMessage` | `string` | unset → SQL `NULL` | — | Query firewalling. |
| `flagIn` | `*int32` | unset → SQL `0` | min 0 | Chaining entry flag. |
| `flagOut` | `*int32` | unset → SQL `NULL` | min 0 | Chaining exit flag. |
| `log` | `*bool` | unset → SQL `NULL` | — | Query logging. |
| `cacheTTL` | `*int32` | unset → SQL `NULL` | min 0 | Query cache TTL (ms). |
| `cacheEmptyResult` | `*bool` | unset → SQL `NULL` | — | Cache empty resultsets. |
| `apply` | `*bool` | unset → SQL `0` | — | Stop rule evaluation on match. |
| `comment` | `string` | `''` | — | Free text. |

### proxysqlServers

Maps to `proxysql_servers` — the peer list for ProxySQL Cluster sync.

| Field | Type | Default | Validation | Description |
|---|---|---|---|---|
| `hostname` | `string` | — | required (map key) | Peer hostname. |
| `port` | `int32` | `6032` (CRD; sync also falls back to 6032) | map key | Peer admin port. |
| `weight` | `int32` | `0` | — | Peer weight. |
| `comment` | `string` | `''` | — | Free text. |

In normal operation **leave this list empty** — two mechanisms keep the
peer table correct without it:

- When `replicas > 1`, the cluster's bootstrap `proxysql.cnf` seeds
  `proxysql_servers` with the stable per-pod DNS names
  (`<name>-<i>.<name>-headless.<ns>.svc:<adminPort>`) and the matching
  `cluster_*` admin variables (`cluster_username="radmin"`, check interval
  200ms, save-to-disk and diffs-before-sync settings for query rules /
  servers / users / proxysql_servers).
- On every config sync, an empty `proxysqlServers` is **auto-populated**
  from the same per-pod DNS names (admin port, `weight: 0`, comment
  `operator-populated from ProxySQLCluster pods`) before the table is
  re-asserted (`DELETE` + `INSERT` + `LOAD PROXYSQL SERVERS TO RUNTIME` +
  `SAVE ... TO DISK`) — so a sync never wipes the cnf-seeded peers and
  ProxySQL Cluster sync keeps operating alongside the operator's
  write-to-all pushes. When the defaulted replica count is ≤ 1 the table is
  left empty: there are no peers.

An explicitly non-empty list is passed through unchanged and fully replaces
the auto-populated peers — use it only for topologies the operator cannot
derive (e.g. peers outside this cluster).

On *deletion*, the cleanup finalizer clears every managed table, with one
exception: when `proxysqlServers` was empty (operator-owned peer list), the
auto-populated peers are re-pushed instead of cleared — the referenced
cluster still exists and, with `replicas > 1`, still needs its peer table
for ProxySQL Cluster sync
([#42](https://github.com/ProxySQL/proxysql-on-k8s/issues/42)). An
explicitly set `proxysqlServers` list is cleared like every other table
(the operator cannot know whether those external peers should outlive the
config). The operator's direct write-to-all distribution is unaffected
either way.

### Variables maps

| Field | Type | Default | Description |
|---|---|---|---|
| `adminVariables` | `map[string]string` | none | `UPDATE global_variables SET variable_value=<v> WHERE variable_name=<k>` per entry, then `LOAD ADMIN VARIABLES TO RUNTIME; SAVE ADMIN VARIABLES TO DISK`. |
| `mysqlVariables` | `map[string]string` | none | Same, with `LOAD/SAVE MYSQL VARIABLES`. |
| `pgsqlVariables` | `map[string]string` | none | Same, with `LOAD/SAVE PGSQL VARIABLES`. |

The monitor username and password are owned by the `ProxySQLCluster` auth
Secret. The operator rejects `mysql-monitor_username`,
`mysql-monitor_password`, `pgsql-monitor_username`, and
`pgsql-monitor_password` in any `ProxySQLConfig` variable map, including
`adminVariables`.
Set the optional `monitor_username` and the `monitor-password` in the auth
Secret instead. See [Auth](./proxysqlcluster.md#auth).

Variable semantics:

- Keys use ProxySQL's full variable names **including the prefix**
  (e.g. `mysql-max_connections`, `admin-refresh_interval`).
- An empty/absent map is a complete no-op: no UPDATE, no LOAD/SAVE —
  variables keep whatever ProxySQL was last told.
- There is no "unset": removing a key from the map stops asserting it but
  does **not** restore the ProxySQL default (this is also why deletion
  cleanup leaves variables untouched).
- Keys are applied in sorted order (deterministic logs/retries).

### sqlStatements

| Field | Type | Default | Validation | Description |
|---|---|---|---|---|
| `sqlStatements` | `[]string` | none (omitted) | each entry min length 1 | Raw admin SQL, executed verbatim in list order. Each entry must be exactly one SQL statement — the admin connection does not enable multi-statements, so an entry like `"stmt1; stmt2"` fails at execution. |

An escape hatch for anything the structured fields above don't model
(cache flushes, admin commands, settings not yet exposed as CRD fields).
Statements run on every ready replica **after** all structured config in
this spec (servers, users, query rules, hostgroup attributes, variables,
`proxysqlServers`) has been pushed for that sync pass.

- **Verbatim, no implicit LOAD/SAVE.** The operator does not parse,
  rewrite, or append anything — if a statement's effect needs
  `LOAD ... TO RUNTIME` / `SAVE ... TO DISK` / `PROXYSQL FLUSH ...`,
  include those statements explicitly.
- **Desired-state, not one-shot.** Statements are re-executed on **every**
  sync pass — full pushes, new/restarted replicas, and drift-triggered
  resyncs — not just once when added. Write them so re-execution is a
  no-op (see the
  [user guide](../user-guide/configuration.md#raw-sql-statements-escape-hatch)).
- **First failure aborts the remainder.** If a statement errors, the
  replica's sync pass stops there; later statements in the list are not
  run on that replica. This surfaces through the existing `PartialSync`
  (`Ready=False`) / `Degraded=True/SyncErrors` conditions, same as any
  other sync failure — no new status fields.
- **Runs regardless of earlier section outcomes.** Each sync section is
  independent, so `sqlStatements` is still attempted on a replica even if
  an earlier structured section (servers, users, query rules, variables,
  ...) failed on that same replica in the same pass. A statement must not
  assume every structured section applied successfully in the same pass.
- **Hash participation.** Statement text is part of `status.lastAppliedHash`
  (via `spec.sqlStatements`), so editing the list re-triggers a sync like
  any other field.
- **Not drift-tracked.** Runtime read-back only covers the structured
  tables; statement effects are invisible to `status.driftedReplicas` and
  the informed-resync drift check.
- **Not reversed on deletion.** The `proxysql.com/config-cleanup`
  finalizer clears the structured tables it manages; it does not attempt
  to undo `sqlStatements` effects, since they're opaque to the operator.

## Status

| Field | Type | Description |
|---|---|---|
| `observedGeneration` | `int64` | Last `.metadata.generation` the reconciler processed to completion of a push. |
| `lastAppliedHash` | `string` | SHA-256 fingerprint over the resolved desired state (passwords substituted) **and** the sorted set of ready pod addresses it was applied to. A pod recreated with a new IP changes the hash and forces a re-push. |
| `lastSyncTime` | `*metav1.Time` | When desired state was last **asserted** on the cluster — either written to all replicas, or verified converged via runtime read-back (an informed resync that finds zero drift also advances this). Drives the drift-resync clock. |
| `syncedReplicas` | `int32` | Number of ProxySQL pods carrying the latest config (all ready pods after a fully successful push; partial counts after `PartialSync`). |
| `driftedReplicas` | `int32` | Ready replicas whose runtime tables diverged from desired at the last runtime check (a failed read-back counts as drifted). 0 when converged. |
| `shunnedBackends` | `int32` | Total backend rows (MySQL + PostgreSQL) in `SHUNNED` runtime status across all replicas at the last runtime check. Shunned is ProxySQL's health reaction, **not** config drift. |
| `lastRuntimeCheckTime` | `*metav1.Time` | When runtime state was last read back from the replicas (only set by the informed-resync path). |
| `conditions` | `[]metav1.Condition` | `Ready`, `Progressing`, `Degraded`, `ClusterFound` — full reason inventory and requeue cadences in the [status reference](status.md). |
