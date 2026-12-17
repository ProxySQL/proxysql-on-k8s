/*
Copyright 2026 ProxySQL.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	proxysqlv1alpha1 "github.com/ProxySQL/kubernetes/operator/api/v1alpha1"
	"github.com/ProxySQL/kubernetes/operator/internal/controller/builders"
	"github.com/ProxySQL/kubernetes/operator/internal/proxysqlclient"
)

// ProxySQLConfigReconciler applies native configuration through Admin SQL and
// RDS-compatible configuration through the plugin API.
type ProxySQLConfigReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// ResyncInterval bounds how long out-of-band runtime drift can persist
	// before the reconciler reads runtime state back from each replica and
	// re-pushes only the ones that drifted. Zero means use the default
	// (defaultDriftResyncInterval).
	ResyncInterval time.Duration
}

// resyncInterval returns the configured interval, or the default when unset.
func (r *ProxySQLConfigReconciler) resyncInterval() time.Duration {
	if r.ResyncInterval > 0 {
		return r.ResyncInterval
	}
	return defaultDriftResyncInterval
}

// +kubebuilder:rbac:groups=proxysql.com,resources=proxysqlconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=proxysql.com,resources=proxysqlconfigs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=proxysql.com,resources=proxysqlconfigs/finalizers,verbs=update
// +kubebuilder:rbac:groups=proxysql.com,resources=proxysqlclusters,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

const (
	cfgCondReady        = "Ready"
	cfgCondProgressing  = "Progressing"
	cfgCondDegraded     = "Degraded"
	cfgCondClusterFound = "ClusterFound"

	// cfgFinalizer guards ProxySQLConfig deletion: the operator clears the
	// managed admin tables on every ready replica before letting the CR go.
	cfgFinalizer = "proxysql.com/config-cleanup"
	// skipCleanupAnnotation ("true") skips the SQL cleanup on deletion. The
	// escape hatch when the cluster is wedged or unreachable forever.
	skipCleanupAnnotation = "proxysql.com/skip-cleanup"

	// requeueAfterSuccess: after a successful sync, requeue at this cadence as
	// a safety net (catches Pod restarts that wiped runtime tables before
	// ProxySQL Cluster sync caught up).
	requeueAfterSuccess = 30 * time.Second
	// requeueAfterTransient: after a transient failure (cluster not found,
	// admin unreachable on some replicas), retry sooner.
	requeueAfterTransient = 5 * time.Second
	// driftResyncInterval bounds how long out-of-band runtime drift can persist.
	// The hash short-circuit skips the SQL push when desired config, replica
	// set, and generation are unchanged — which is cheap but means a pod whose
	// runtime tables were mutated externally (or never converged) would never
	// be corrected. To stay level-based, once this much wall-clock has elapsed
	// since the last sync we read runtime state back from every replica and
	// re-push only the ones that drifted (bypassing the short-circuit).
	defaultDriftResyncInterval = 2 * time.Minute
)

// Reconcile applies one complete ProxySQLConfig to the target cluster.
//
// Order of operations:
//  1. Fetch the CR.
//  2. Resolve .spec.clusterRef → ProxySQLCluster in the same namespace.
//  3. Read the cluster's admin Secret to obtain the admin password.
//  4. Resolve each MySQL/PostgreSQL user's password from its referenced Secret.
//  5. Discover ready ProxySQL pods via label selector.
//  6. Compute a SHA-256 over the native and RDS desired state; short-circuit if it matches
//     status.LastAppliedHash AND every ready pod was synced AND the drift
//     resync interval hasn't elapsed. When only the interval elapsed, read
//     runtime state back from each replica and narrow the push to the
//     replicas that actually drifted (read-back failure counts as drift).
//  7. For each target pod, clear RDS state through the plugin API, sync native
//     tables through Admin SQL, reapply RDS state, and verify both domains.
//  8. Update status (LastAppliedHash, LastSyncTime, SyncedReplicas,
//     DriftedReplicas, ShunnedBackends, LastRuntimeCheckTime, Conditions).
//
// Write strategy: write-to-all. ProxySQL Cluster sync also propagates
// changes, but explicitly writing to every replica makes SyncedReplicas
// accurate and surfaces unreachable pods immediately.
func (r *ProxySQLConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var cfg proxysqlv1alpha1.ProxySQLConfig
	if err := r.Get(ctx, req.NamespacedName, &cfg); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !cfg.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &cfg)
	}
	if controllerutil.AddFinalizer(&cfg, cfgFinalizer) {
		if err := r.Update(ctx, &cfg); err != nil {
			return ctrl.Result{}, err
		}
	}

	// 1) Resolve target cluster.
	var cluster proxysqlv1alpha1.ProxySQLCluster
	clusterKey := types.NamespacedName{Name: cfg.Spec.ClusterRef.Name, Namespace: cfg.Namespace}
	if err := r.Get(ctx, clusterKey, &cluster); err != nil {
		if apierrors.IsNotFound(err) {
			r.setCfgCondition(&cfg, cfgCondClusterFound, metav1.ConditionFalse, "NotFound",
				fmt.Sprintf("ProxySQLCluster %q not found in namespace %q", cfg.Spec.ClusterRef.Name, cfg.Namespace))
			r.setCfgCondition(&cfg, cfgCondReady, metav1.ConditionFalse, "ClusterMissing", "target cluster is missing")
			_ = r.Status().Update(ctx, &cfg)
			return ctrl.Result{RequeueAfter: requeueAfterTransient}, nil
		}
		return ctrl.Result{}, err
	}
	r.setCfgCondition(&cfg, cfgCondClusterFound, metav1.ConditionTrue, "Found", "ProxySQLCluster resolved")

	b := builders.New(&cluster, r.Scheme, builders.Passwords{})
	keys := b.SecretKeys()
	adminPort := b.Spec.Protocols.Admin.Port

	// pgsql tables on a cluster that isn't listening on pgsql is almost
	// certainly a user error; we still push (the admin tables exist either
	// way) but surface it loudly.
	pgsqlMismatch := pgsqlConfigured(&cfg) && !b.Spec.Protocols.PostgreSQL.IsEnabled()
	if pgsqlMismatch {
		r.setCfgCondition(&cfg, cfgCondDegraded, metav1.ConditionTrue, "PgsqlDisabled",
			"spec declares pgsql servers/users/rules but the referenced cluster has protocols.pgsql.enabled=false")
	}

	// 2) Read cluster admin Secret. We connect with the "radmin" account, not
	// "admin": ProxySQL hardcodes the "admin" user to localhost-only, so a
	// remote (pod-network) admin connection as "admin" is rejected with
	// "User 'admin' can only connect locally". radmin is the remote-capable
	// admin user the operator mints (and also uses for cluster sync).
	var adminSec corev1.Secret
	if err := r.Get(ctx, types.NamespacedName{Name: b.SecretName(), Namespace: cluster.Namespace}, &adminSec); err != nil {
		r.setCfgCondition(&cfg, cfgCondReady, metav1.ConditionFalse, "AdminSecretMissing", err.Error())
		_ = r.Status().Update(ctx, &cfg)
		return ctrl.Result{RequeueAfter: requeueAfterTransient}, nil
	}
	adminPw, pwErr := builders.PasswordsFromSecret(adminSec.Data, keys)
	if pwErr != nil {
		r.setCfgCondition(&cfg, cfgCondReady, metav1.ConditionFalse, "AdminSecretIncomplete", pwErr.Error())
		_ = r.Status().Update(ctx, &cfg)
		return ctrl.Result{RequeueAfter: requeueAfterTransient}, nil
	}
	radminPassword := adminPw.Radmin

	// 3) Assemble the desired runtime from the UNION of all ProxySQLConfigs targeting this
	// cluster (#956) — not just this one — so multiple configs compose one runtime instead of
	// each being authoritative and oscillating. Every sibling config reconciles to the same
	// union, so they converge. User passwords are resolved from Secrets here.
	desired, _, err := r.buildUnionedDesired(ctx, &cluster, b, "")
	if err != nil {
		reason := "UserSecretError"
		if errors.Is(err, errOperatorOwnedMonitorVariable) {
			reason = "InvalidVariables"
		}
		r.setCfgCondition(&cfg, cfgCondReady, metav1.ConditionFalse, reason, err.Error())
		_ = r.Status().Update(ctx, &cfg)
		return ctrl.Result{RequeueAfter: requeueAfterTransient}, nil
	}
	rdsState, err := r.buildRDSReconcileState(ctx, &cfg, &cluster)
	if err != nil {
		r.setCfgCondition(&cfg, cfgCondReady, metav1.ConditionFalse, "RDSConfigError", err.Error())
		r.setCfgCondition(&cfg, cfgCondDegraded, metav1.ConditionTrue, "RDSConfigError", err.Error())
		_ = r.Status().Update(ctx, &cfg)
		return ctrl.Result{RequeueAfter: requeueAfterTransient}, nil
	}
	if rdsState != nil {
		desired = proxysqlclient.NativeDesiredWithAWSDBProxy(desired)
	}

	// 4) Discover ready ProxySQL pods plus the TLS dial config.
	endpoints, addrs, dialTLS, done, err := r.resolveDialTargets(ctx, &cfg, &cluster, adminPort)
	if err != nil {
		return ctrl.Result{}, err
	}
	if done != nil {
		return *done, nil
	}
	return r.reconcileReadyReplicas(ctx, cfg, desired, rdsState, endpoints, addrs, dialTLS, radminPassword, pgsqlMismatch)
}

// reconcileReadyReplicas selects drifted replicas, applies the unified
// native/RDS cycle, and records one combined convergence result.
func (r *ProxySQLConfigReconciler) reconcileReadyReplicas(
	ctx context.Context,
	cfg proxysqlv1alpha1.ProxySQLConfig,
	desired *proxysqlclient.Desired,
	rdsState *rdsReconcileState,
	endpoints []podEndpoint,
	addrs []string,
	dialTLS *adminTLS,
	radminPassword string,
	pgsqlMismatch bool,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// 5) Compute a fingerprint over (desired config + the exact pod set) for
	// the short-circuit. Including the address set means a recreated pod (new
	// IP, empty runtime tables) changes the fingerprint and forces a re-push.
	//
	// We skip the SQL push only when nothing observable changed AND we asserted
	// desired state recently. The driftResyncInterval clause keeps the operator
	// level-based: without it, runtime drift that doesn't change the spec/
	// replica-set/generation (e.g. an externally-mutated admin table) would be
	// skipped forever, since the hash and replica count still match.
	hash := combinedSyncFingerprint(desired, rdsState, cfg.Spec.Version, addrs)
	unchanged := cfg.Status.LastAppliedHash == hash &&
		cfg.Status.SyncedReplicas == int32(len(addrs)) &&
		cfg.Status.ObservedGeneration == cfg.Generation &&
		cfg.Status.ObservedVersion == cfg.Spec.Version
	dueForResync := resyncDue(cfg.Status.LastSyncTime, time.Now(), r.resyncInterval())

	if unchanged && !dueForResync {
		log.V(1).Info("ProxySQLConfig unchanged; skipping SQL push", "hash", hash, "replicas", len(addrs))
		return ctrl.Result{RequeueAfter: requeueAfterSuccess}, nil
	}

	pushEndpoints := endpoints
	if unchanged && dueForResync {
		// Informed resync: observe both configuration domains and reapply only
		// replicas whose complete state cannot be proven converged.
		observations := make([]replicaObservation, 0, len(endpoints))
		pushEndpoints = nil
		for _, endpoint := range endpoints {
			observation := r.observeReplica(ctx, endpoint, radminPassword, desired, rdsState, dialTLS, cfg.Spec.Version)
			observations = append(observations, observation)
			if observation.drifted {
				pushEndpoints = append(pushEndpoints, endpoint)
			}
		}
		statuses, synced, drifted, shunned := summarizeReplicas(observations)
		now := metav1.NewTime(time.Now())
		cfg.Status.LastRuntimeCheckTime = &now
		cfg.Status.ShunnedBackends = shunned
		cfg.Status.Replicas = statuses
		cfg.Status.SyncedReplicas = synced
		cfg.Status.DriftedReplicas = drifted
		if len(pushEndpoints) == 0 {
			// Converged everywhere: verification counts as asserting desired
			// state, so advance the resync clock.
			cfg.Status.LastSyncTime = &now
			cfg.Status.ObservedVersion = cfg.Spec.Version
			if err := r.Status().Update(ctx, &cfg); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: requeueAfterSuccess}, nil
		}
	}

	// 6) Apply the one ordered native/RDS cycle to each target replica, then
	// verify the complete state before counting it as synced.
	resultsByPod := make(map[string]replicaObservation, len(endpoints))
	if len(pushEndpoints) != len(endpoints) {
		for _, endpoint := range endpoints {
			selected := false
			for _, candidate := range pushEndpoints {
				if endpoint.Pod == candidate.Pod {
					selected = true
					break
				}
			}
			if !selected {
				resultsByPod[endpoint.Pod] = r.observeReplica(ctx, endpoint, radminPassword, desired, rdsState, dialTLS, cfg.Spec.Version)
			}
		}
	}
	for _, endpoint := range pushEndpoints {
		resultsByPod[endpoint.Pod] = r.applyReplica(ctx, endpoint, radminPassword, desired, rdsState, dialTLS, cfg.Spec.Version)
	}
	observations := make([]replicaObservation, 0, len(endpoints))
	var syncErrs []error
	for _, endpoint := range endpoints {
		observation := resultsByPod[endpoint.Pod]
		observations = append(observations, observation)
		if !observation.status.Converged {
			syncErrs = append(syncErrs, fmt.Errorf("%s: %s", endpoint.Pod, observation.status.Reason))
		}
	}
	statuses, synced, drifted, shunned := summarizeReplicas(observations)
	now := metav1.NewTime(time.Now())
	cfg.Status.Replicas = statuses
	cfg.Status.SyncedReplicas = synced
	cfg.Status.DriftedReplicas = drifted
	cfg.Status.ShunnedBackends = shunned
	cfg.Status.LastRuntimeCheckTime = &now

	// 7) Status.
	cfg.Status.ObservedGeneration = cfg.Generation
	if synced == int32(len(endpoints)) && len(syncErrs) == 0 {
		cfg.Status.SyncedReplicas = int32(len(addrs))
		cfg.Status.DriftedReplicas = 0
		cfg.Status.LastAppliedHash = hash
		cfg.Status.ObservedVersion = cfg.Spec.Version
		cfg.Status.LastSyncTime = &now
		r.setCfgCondition(&cfg, cfgCondReady, metav1.ConditionTrue, "Synced",
			fmt.Sprintf("config applied to %d/%d replicas", len(addrs), len(addrs)))
		r.setCfgCondition(&cfg, cfgCondProgressing, metav1.ConditionFalse, "Steady", "")
		// The PgsqlDisabled Degraded condition was already set above when it
		// applies; only clear Degraded when it doesn't.
		if !pgsqlMismatch {
			meta.RemoveStatusCondition(&cfg.Status.Conditions, cfgCondDegraded)
		}
		if err := r.Status().Update(ctx, &cfg); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: requeueAfterSuccess}, nil
	}

	// Partial or full failure.
	r.setCfgCondition(&cfg, cfgCondReady, metav1.ConditionFalse, "PartialSync",
		fmt.Sprintf("complete config converged on %d/%d replicas", synced, len(addrs)))
	// Degraded is a single condition: when a pgsql mismatch coexists with sync
	// errors, fold the warning into the message so it isn't silently dropped.
	degradedMsg := joinErrs(syncErrs)
	if pgsqlMismatch {
		degradedMsg = "pgsql declared but protocols.pgsql.enabled=false on cluster; " + degradedMsg
	}
	r.setCfgCondition(&cfg, cfgCondDegraded, metav1.ConditionTrue, "SyncErrors", degradedMsg)
	if err := r.Status().Update(ctx, &cfg); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: requeueAfterTransient}, nil
}

// autoPopulatedPeerComment marks proxysql_servers rows the operator derived
// from the target cluster's StatefulSet pods (spec.proxysqlServers was empty).
const autoPopulatedPeerComment = "operator-populated from ProxySQLCluster pods"

var errOperatorOwnedMonitorVariable = errors.New("operator-owned monitor variable")

// configToDesired translates ONE ProxySQLConfig's spec into the resolved Desired struct the
// proxysqlclient package operates on (user passwords pulled from Secrets). It does NOT
// auto-populate proxysql_servers: peer auto-population is a cluster-wide concern applied once
// by buildUnionedDesired after merging all configs, so a second config can't wipe it (#956).
func (r *ProxySQLConfigReconciler) configToDesired(ctx context.Context, cfg *proxysqlv1alpha1.ProxySQLConfig) (*proxysqlclient.Desired, error) {
	for _, group := range []struct {
		field string
		vars  map[string]string
	}{
		{field: "adminVariables", vars: cfg.Spec.AdminVariables},
		{field: "mysqlVariables", vars: cfg.Spec.MySQLVariables},
		{field: "pgsqlVariables", vars: cfg.Spec.PostgreSQLVariables},
	} {
		for _, key := range []string{
			"mysql-monitor_username", "mysql-monitor_password",
			"pgsql-monitor_username", "pgsql-monitor_password",
		} {
			if _, exists := group.vars[key]; exists {
				return nil, fmt.Errorf("%w: spec.%s key %q; set monitor credentials in the cluster auth Secret", errOperatorOwnedMonitorVariable, group.field, key)
			}
		}
	}
	d := &proxysqlclient.Desired{
		AdminVariables:      cfg.Spec.AdminVariables,
		MySQLVariables:      cfg.Spec.MySQLVariables,
		PostgreSQLVariables: cfg.Spec.PostgreSQLVariables,
		SQLStatements:       append([]string(nil), cfg.Spec.SQLStatements...),
	}

	for _, s := range cfg.Spec.MySQLServers {
		d.MySQLServers = append(d.MySQLServers, proxysqlclient.MySQLServer{
			Hostgroup: s.Hostgroup, Hostname: s.Hostname, Port: s.Port,
			Weight: s.Weight, MaxConnections: s.MaxConnections,
			MaxReplicationLag: s.MaxReplicationLag, UseSSL: s.UseSSL, Status: s.Status,
			Comment: s.Comment,
		})
	}
	for _, h := range cfg.Spec.MySQLReplicationHostgroups {
		d.MySQLReplicationHostgroups = append(d.MySQLReplicationHostgroups, proxysqlclient.MySQLReplicationHostgroup{
			WriterHostgroup: h.WriterHostgroup, ReaderHostgroup: h.ReaderHostgroup,
			CheckType: h.CheckType, Comment: h.Comment,
		})
	}
	d.MySQLGaleraHostgroups = clusterHostgroups(cfg.Spec.MySQLGaleraHostgroups)
	d.MySQLGroupReplicationHostgroups = clusterHostgroups(cfg.Spec.MySQLGroupReplicationHostgroups)
	for _, a := range cfg.Spec.MySQLHostgroupAttributes {
		d.MySQLHostgroupAttributes = append(d.MySQLHostgroupAttributes, proxysqlclient.MySQLHostgroupAttributes{
			Hostgroup:           a.Hostgroup,
			MaxNumOnlineServers: a.MaxNumOnlineServers, Autocommit: a.Autocommit,
			FreeConnectionsPct: a.FreeConnectionsPct, InitConnect: a.InitConnect,
			Multiplex: a.Multiplex, ConnectionWarming: a.ConnectionWarming,
			ThrottleConnectionsPerSec: a.ThrottleConnectionsPerSec,
			IgnoreSessionVariables:    a.IgnoreSessionVariables,
			Comment:                   a.Comment,
		})
	}
	for _, r2 := range cfg.Spec.MySQLQueryRules {
		d.MySQLQueryRules = append(d.MySQLQueryRules, proxysqlclient.MySQLQueryRule{
			RuleID: r2.RuleID, Active: r2.Active, Username: r2.Username,
			SchemaName: r2.SchemaName, FlagIn: r2.FlagIn,
			MatchPattern: r2.MatchPattern, MatchDigest: r2.MatchDigest,
			FlagOut: r2.FlagOut, ReplacePattern: r2.ReplacePattern,
			DestinationHostgroup: r2.DestinationHostgroup,
			CacheTTL:             r2.CacheTTL, CacheEmptyResult: r2.CacheEmptyResult,
			Timeout: r2.Timeout, Delay: r2.Delay, MirrorHostgroup: r2.MirrorHostgroup,
			ErrorMessage: r2.ErrorMessage, Log: r2.Log,
			Apply: r2.Apply, Comment: r2.Comment,
		})
	}
	for _, u := range cfg.Spec.MySQLUsers {
		pw, err := r.resolveSecretKey(ctx, cfg.Namespace, u.PasswordSecretRef)
		if err != nil {
			return nil, fmt.Errorf("mysql user %q: %w", u.Username, err)
		}
		d.MySQLUsers = append(d.MySQLUsers, proxysqlclient.MySQLUser{
			Username: u.Username, Password: pw,
			DefaultHostgroup: u.DefaultHostgroup, Active: u.Active,
			MaxConnections: u.MaxConnections, UseSSL: u.UseSSL,
			DefaultSchema: u.DefaultSchema, TransactionPersistent: u.TransactionPersistent,
			Comment: u.Comment,
		})
	}
	for _, s := range cfg.Spec.PostgreSQLServers {
		d.PostgreSQLServers = append(d.PostgreSQLServers, proxysqlclient.PostgreSQLServer{
			Hostgroup: s.Hostgroup, Hostname: s.Hostname, Port: s.Port,
			Weight: s.Weight, MaxConnections: s.MaxConnections,
			UseSSL: s.UseSSL, Comment: s.Comment,
		})
	}
	for _, u := range cfg.Spec.PostgreSQLUsers {
		pw, err := r.resolveSecretKey(ctx, cfg.Namespace, u.PasswordSecretRef)
		if err != nil {
			return nil, fmt.Errorf("pgsql user %q: %w", u.Username, err)
		}
		d.PostgreSQLUsers = append(d.PostgreSQLUsers, proxysqlclient.PostgreSQLUser{
			Username: u.Username, Password: pw,
			DefaultHostgroup: u.DefaultHostgroup, Active: u.Active, Comment: u.Comment,
		})
	}
	for _, r2 := range cfg.Spec.PostgreSQLQueryRules {
		d.PostgreSQLQueryRules = append(d.PostgreSQLQueryRules, proxysqlclient.PostgreSQLQueryRule{
			RuleID: r2.RuleID, Active: r2.Active, FlagIn: r2.FlagIn,
			MatchPattern: r2.MatchPattern,
			FlagOut:      r2.FlagOut, ReplacePattern: r2.ReplacePattern,
			DestinationHostgroup: r2.DestinationHostgroup,
			CacheTTL:             r2.CacheTTL, CacheEmptyResult: r2.CacheEmptyResult,
			Timeout: r2.Timeout, Delay: r2.Delay, MirrorHostgroup: r2.MirrorHostgroup,
			ErrorMessage: r2.ErrorMessage, Log: r2.Log,
			Apply: r2.Apply, Comment: r2.Comment,
		})
	}
	for _, s := range cfg.Spec.ProxySQLServers {
		d.ProxySQLServers = append(d.ProxySQLServers, proxysqlclient.ProxySQLServer{
			Hostname: s.Hostname, Port: s.Port, Weight: s.Weight, Comment: s.Comment,
		})
	}
	return d, nil
}

// buildUnionedDesired assembles the desired runtime for a cluster from the UNION of ALL
// ProxySQLConfigs targeting it (#956). Without this, the operator treats each ProxySQLConfig
// as authoritative for the whole runtime, so two configs for one cluster oscillate — each Sync
// DELETEs the other's rows and re-LOADs its own, dropping client connections (#940). Configs
// are ordered by name so the merge is deterministic last-writer-wins, and every config for the
// cluster reconciles to the SAME desired state. excludeName drops one config from the union
// (used during that config's deletion so the REMAINING configs' state is pushed, not cleared).
// Auto-population of proxysql_servers happens once, only when no config supplied an explicit
// list. Returns the desired state and whether any config contributed to it.
func (r *ProxySQLConfigReconciler) buildUnionedDesired(ctx context.Context, cluster *proxysqlv1alpha1.ProxySQLCluster, b *builders.Builder, excludeName string) (*proxysqlclient.Desired, bool, error) {
	var list proxysqlv1alpha1.ProxySQLConfigList
	if err := r.List(ctx, &list, client.InNamespace(cluster.Namespace)); err != nil {
		return nil, false, err
	}
	var cfgs []*proxysqlv1alpha1.ProxySQLConfig
	for i := range list.Items {
		c := &list.Items[i]
		if c.Spec.ClusterRef.Name != cluster.Name || !c.DeletionTimestamp.IsZero() || c.Name == excludeName {
			continue
		}
		cfgs = append(cfgs, c)
	}
	sort.Slice(cfgs, func(i, j int) bool { return cfgs[i].Name < cfgs[j].Name })

	desireds := make([]*proxysqlclient.Desired, 0, len(cfgs))
	for _, c := range cfgs {
		d, err := r.configToDesired(ctx, c)
		if err != nil {
			return nil, false, fmt.Errorf("config %q: %w", c.Name, err)
		}
		desireds = append(desireds, d)
	}
	union := proxysqlclient.Union(desireds)
	// Auto-populate the peer table once when no config set an explicit list (documented CRD
	// behavior, #39) — the same condition buildDesired used to apply per-config.
	if len(union.ProxySQLServers) == 0 {
		union.ProxySQLServers = autoPopulatedProxySQLServers(b)
	}
	return union, len(cfgs) > 0, nil
}

// autoPopulatedProxySQLServers derives the proxysql_servers peer rows the
// operator manages on the target cluster's behalf: the stable per-pod DNS
// names for the StatefulSet (the same names the bootstrap cnf seeds), or nil
// when the defaulted replica count is <= 1 (Builder.ProxySQLServerDNS).
// Shared by buildDesired (normal sync path) and cleanupDesired (deletion
// finalizer, #42) so the derivation isn't duplicated.
func autoPopulatedProxySQLServers(b *builders.Builder) []proxysqlclient.ProxySQLServer {
	dns := b.ProxySQLServerDNS()
	if len(dns) == 0 {
		return nil // preserve nil (vs empty) so fingerprints match buildDesired's historical shape
	}
	out := make([]proxysqlclient.ProxySQLServer, 0, len(dns))
	for _, host := range dns {
		out = append(out, proxysqlclient.ProxySQLServer{
			Hostname: host,
			Port:     b.Spec.Protocols.Admin.Port,
			Weight:   0,
			Comment:  autoPopulatedPeerComment,
		})
	}
	return out
}

// cleanupDesired returns the Desired pushed when a ProxySQLConfig is deleted.
// Every managed table is cleared (DELETE via LOAD/SAVE) except
// proxysql_servers when autoPopulated is true (the deleted config had an
// empty spec.proxysqlServers, i.e. the operator owned the peer list): then
// the operator's auto-populated peers are re-pushed (same derivation as
// buildDesired's auto-populate branch) so a still-existing multi-replica
// cluster keeps syncing.
//
// Without this, deleting a ProxySQLConfig pushed a fully empty Desired,
// which DELETEd proxysql_servers even though the referenced cluster (and its
// need to peer via ProxySQL Cluster) still exists — the peer list only came
// back after a pod restart re-read the cnf, or via a peer's cluster-sync
// (#42).
//
// autoPopulated must be false when the config carried an explicit
// spec.proxysqlServers list: documented semantics are that an explicit list
// fully replaces auto-population (it exists for topologies the operator
// cannot derive, e.g. peers outside this cluster), so substituting derived
// in-cluster DNS names on deletion would overwrite a custom topology with
// fabricated peers. There, cleanup clears the table like every other one.
func cleanupDesired(b *builders.Builder, autoPopulated bool) *proxysqlclient.Desired {
	if !autoPopulated {
		return &proxysqlclient.Desired{}
	}
	return &proxysqlclient.Desired{ProxySQLServers: autoPopulatedProxySQLServers(b)}
}

// resolveSecretKey reads ns/sel.Name and returns the value at sel.Key, or
// "" with an error if missing.
func (r *ProxySQLConfigReconciler) resolveSecretKey(ctx context.Context, ns string, sel corev1.SecretKeySelector) (string, error) {
	var sec corev1.Secret
	if err := r.Get(ctx, types.NamespacedName{Name: sel.Name, Namespace: ns}, &sec); err != nil {
		return "", fmt.Errorf("get secret %q: %w", sel.Name, err)
	}
	v, ok := sec.Data[sel.Key]
	if !ok {
		return "", fmt.Errorf("secret %q has no key %q", sel.Name, sel.Key)
	}
	return string(v), nil
}

// pgsqlConfigured reports whether the spec declares any pgsql-side state.
func pgsqlConfigured(cfg *proxysqlv1alpha1.ProxySQLConfig) bool {
	return len(cfg.Spec.PostgreSQLServers)+len(cfg.Spec.PostgreSQLUsers)+len(cfg.Spec.PostgreSQLQueryRules) > 0
}

// resolveDialTargets discovers the ready replica addresses and the TLS
// dial config for the target cluster (nil unless the cluster's pods are
// TLS-wired: then the admin dials verify against the mounted Secret's CA
// with per-pod DNS ServerNames; plaintext clusters dial exactly as
// before). A non-nil done means Reconcile should return it as-is: the
// status has already been updated (no ready pods, or an unbuildable TLS
// dial config — both transient, both requeued).
func (r *ProxySQLConfigReconciler) resolveDialTargets(
	ctx context.Context,
	cfg *proxysqlv1alpha1.ProxySQLConfig,
	cluster *proxysqlv1alpha1.ProxySQLCluster,
	adminPort int32,
) (endpoints []podEndpoint, addrs []string, dialTLS *adminTLS, done *ctrl.Result, err error) {
	endpoints, err = discoverPodEndpoints(ctx, r.Client, cluster, adminPort)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	dialTLS, dialErr := adminDialTLS(ctx, r.Client, cluster, endpoints)
	if dialErr != nil {
		// Transient by nature (Secret/StatefulSet read hiccup, or a broken
		// ca.crt the cluster reconciler is already degrading on): surface
		// and retry rather than pushing over a channel we cannot
		// trust-configure.
		r.setCfgCondition(cfg, cfgCondReady, metav1.ConditionFalse, "TLSDialConfigError", dialErr.Error())
		_ = r.Status().Update(ctx, cfg)
		return nil, nil, nil, &ctrl.Result{RequeueAfter: requeueAfterTransient}, nil
	}
	addrs = make([]string, 0, len(endpoints))
	for _, ep := range endpoints {
		addrs = append(addrs, ep.Addr)
	}
	if len(addrs) == 0 {
		// A paused cluster (spec.pause) has 0 ready pods by design — its
		// StatefulSet is intentionally scaled to 0 — so surface a reason
		// that says so instead of the generic NoReadyReplicas, which would
		// read as an unexpected outage.
		reason, msg := "NoReadyReplicas", "no ready ProxySQL pods to push config to"
		if cluster.Spec.Pause {
			reason, msg = "ClusterPaused", "target ProxySQLCluster is paused (0 replicas); config push skipped"
		}
		r.setCfgCondition(cfg, cfgCondReady, metav1.ConditionFalse, reason, msg)
		_ = r.Status().Update(ctx, cfg)
		return nil, nil, nil, &ctrl.Result{RequeueAfter: requeueAfterTransient}, nil
	}
	return endpoints, addrs, dialTLS, nil, nil
}

// applyToReplicas opens a connection to each addr and runs Sync. Returns the
// count of replicas that synced successfully, plus the per-addr errors.
// Connections use the "radmin" account — ProxySQL restricts "admin" to
// localhost, so remote (pod-network) admin connections must use radmin.
func (r *ProxySQLConfigReconciler) applyToReplicas(ctx context.Context, addrs []string, password string, d *proxysqlclient.Desired, dialTLS *adminTLS) (int, []error) {
	log := logf.FromContext(ctx)
	var ok int
	var errs []error
	for _, addr := range addrs {
		pxc, err := dialTLS.dial(addr, password)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", addr, err))
			continue
		}
		if err := proxysqlclient.Sync(ctx, pxc, d); err != nil {
			log.Error(err, "sync failed", "addr", addr)
			errs = append(errs, err)
			_ = pxc.Close()
			continue
		}
		_ = pxc.Close()
		ok++
	}
	return ok, errs
}

// verifyReplicas reads runtime state back from each replica and returns the
// addresses whose state drifted from desired, plus the total SHUNNED backend
// count. A replica whose read-back fails is treated as drifted: we cannot
// prove it converged, so it goes back through the push path.
func (r *ProxySQLConfigReconciler) verifyReplicas(ctx context.Context, addrs []string, password string, d *proxysqlclient.Desired, dialTLS *adminTLS) (drifted []string, shunned int32) {
	log := logf.FromContext(ctx)
	for _, addr := range addrs {
		pxc, err := dialTLS.dial(addr, password)
		if err != nil {
			drifted = append(drifted, addr)
			continue
		}
		rs, err := proxysqlclient.ReadRuntime(ctx, pxc)
		_ = pxc.Close()
		if err != nil {
			log.V(1).Info("runtime read-back failed; treating replica as drifted", "addr", addr, "error", err.Error())
			drifted = append(drifted, addr)
			continue
		}
		shunned += rs.ShunnedCount()
		if diffs := d.Drift(rs); len(diffs) > 0 {
			log.Info("runtime drift detected", "addr", addr, "diffs", joinTrunc(diffs, 256))
			drifted = append(drifted, addr)
		}
	}
	return drifted, shunned
}

// finalize clears the managed admin tables on every ready replica, then
// releases the finalizer. Policy: never wedge deletion when the operator
// cannot possibly clean up — absent cluster, absent admin Secret, or a Secret
// matching no accepted credential schema all mean we can't authenticate, and
// holding the finalizer forever is worse than leaking config. DO hold the
// finalizer while the cluster exists with no ready pods (releasing would leak
// config onto pods that come back); the skip-cleanup annotation is the escape
// hatch for every stuck-deletion case.
func (r *ProxySQLConfigReconciler) finalize(ctx context.Context, cfg *proxysqlv1alpha1.ProxySQLConfig) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	if !controllerutil.ContainsFinalizer(cfg, cfgFinalizer) {
		return ctrl.Result{}, nil
	}
	if cfg.Annotations[skipCleanupAnnotation] == "true" {
		log.Info("skip-cleanup annotation set; releasing finalizer without cleanup")
		return r.releaseFinalizer(ctx, cfg)
	}

	var cluster proxysqlv1alpha1.ProxySQLCluster
	clusterKey := types.NamespacedName{Name: cfg.Spec.ClusterRef.Name, Namespace: cfg.Namespace}
	if err := r.Get(ctx, clusterKey, &cluster); err != nil {
		if apierrors.IsNotFound(err) {
			return r.releaseFinalizer(ctx, cfg)
		}
		return ctrl.Result{}, err
	}

	b := builders.New(&cluster, r.Scheme, builders.Passwords{})
	var adminSec corev1.Secret
	if err := r.Get(ctx, types.NamespacedName{Name: b.SecretName(), Namespace: cluster.Namespace}, &adminSec); err != nil {
		if apierrors.IsNotFound(err) {
			return r.releaseFinalizer(ctx, cfg)
		}
		return ctrl.Result{}, err
	}
	adminPw, pwErr := builders.PasswordsFromSecret(adminSec.Data, b.SecretKeys())
	if pwErr != nil {
		// Cannot authenticate ⇒ never wedge deletion: release without cleanup.
		log.Info("admin secret matches no accepted schema; releasing finalizer without cleanup",
			"secret", adminSec.Name, "error", pwErr.Error())
		return r.releaseFinalizer(ctx, cfg)
	}
	radminPassword := adminPw.Radmin

	endpoints, err := discoverPodEndpoints(ctx, r.Client, &cluster, b.Spec.Protocols.Admin.Port)
	if err != nil {
		return ctrl.Result{}, err
	}
	dialTLS, err := adminDialTLS(ctx, r.Client, &cluster, endpoints)
	if err != nil {
		log.Info("cleanup pending: TLS dial config unavailable; retrying",
			"cluster", cluster.Name, "error", err.Error(), "escapeHatch", skipCleanupAnnotation)
		return ctrl.Result{RequeueAfter: requeueAfterTransient}, nil
	}
	addrs := make([]string, 0, len(endpoints))
	for _, ep := range endpoints {
		addrs = append(addrs, ep.Addr)
	}
	if len(addrs) == 0 {
		log.Info("cleanup pending: cluster exists but has no ready pods; retrying",
			"cluster", cluster.Name, "escapeHatch", skipCleanupAnnotation)
		return ctrl.Result{RequeueAfter: requeueAfterTransient}, nil
	}
	if cfg.Spec.Plugin != nil && cfg.Spec.Plugin.AWS != nil && cfg.Spec.Plugin.AWS.DBProxy != nil {
		rdsState, err := r.buildRDSReconcileState(ctx, cfg, &cluster)
		if err != nil {
			if apierrors.IsNotFound(err) {
				log.Info("RDS credentials are absent; continuing cleanup without plugin state",
					"cluster", cluster.Name)
			} else {
				log.Info("RDS cleanup pending; retrying", "cluster", cluster.Name,
					"error", err.Error(), "escapeHatch", skipCleanupAnnotation)
				return ctrl.Result{RequeueAfter: requeueAfterTransient}, nil
			}
		}
		if rdsState != nil {
			for _, endpoint := range endpoints {
				api, err := rdsState.client(endpoint, dialTLS)
				if err != nil {
					log.Info("RDS cleanup pending: client creation failed; retrying", "pod", endpoint.Pod,
						"error", err.Error(), "escapeHatch", skipCleanupAnnotation)
					return ctrl.Result{RequeueAfter: requeueAfterTransient}, nil
				}
				observed, err := api.Describe(ctx, rdsState.desired.Proxy.Name)
				if err != nil {
					log.Info("RDS cleanup pending: describe failed; retrying", "pod", endpoint.Pod,
						"error", err.Error(), "escapeHatch", skipCleanupAnnotation)
					return ctrl.Result{RequeueAfter: requeueAfterTransient}, nil
				}
				if err := api.ClearMutable(ctx, observed); err != nil {
					log.Info("RDS cleanup incomplete; retrying", "pod", endpoint.Pod,
						"error", err.Error(), "escapeHatch", skipCleanupAnnotation)
					return ctrl.Result{RequeueAfter: requeueAfterTransient}, nil
				}
			}
		}
	}

	// Push the runtime the cluster should have WITHOUT this config: the union of the
	// remaining ProxySQLConfigs (#956). If sibling configs still target the cluster, deleting
	// one must NOT wipe their servers/users/rules — it re-pushes their combined state. Only
	// when this was the last config do we fall back to cleanupDesired, which DELETEs every
	// managed table and LOAD/SAVEs each section; there, when the config's peer list was
	// operator-populated (empty spec.proxysqlServers) the auto-derived peers are re-pushed
	// instead of cleared (#42), and an explicit list is cleared like every other table.
	// Variables are left as-is: ProxySQL has no "unset". If the remaining union can't be built
	// (e.g. a sibling's Secret is missing) we must not wedge deletion — fall back to cleanup.
	cleanupState := cleanupDesired(b, len(cfg.Spec.ProxySQLServers) == 0)
	if remaining, any, err := r.buildUnionedDesired(ctx, &cluster, b, cfg.Name); err != nil {
		log.Info("could not build remaining-configs union for cleanup; falling back to full cleanup",
			"cluster", cluster.Name, "error", err.Error())
	} else if any {
		cleanupState = remaining
	}
	cleaned, errs := r.applyToReplicas(ctx, addrs, radminPassword, cleanupState, dialTLS)
	if cleaned != len(addrs) {
		log.Info("cleanup incomplete; retrying", "cleaned", cleaned, "total", len(addrs), "errors", joinErrs(errs))
		return ctrl.Result{RequeueAfter: requeueAfterTransient}, nil
	}
	return r.releaseFinalizer(ctx, cfg)
}

func (r *ProxySQLConfigReconciler) releaseFinalizer(ctx context.Context, cfg *proxysqlv1alpha1.ProxySQLConfig) (ctrl.Result, error) {
	if controllerutil.RemoveFinalizer(cfg, cfgFinalizer) {
		if err := r.Update(ctx, cfg); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *ProxySQLConfigReconciler) setCfgCondition(cfg *proxysqlv1alpha1.ProxySQLConfig, t string, s metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&cfg.Status.Conditions, metav1.Condition{
		Type:               t,
		Status:             s,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: cfg.Generation,
	})
}

// syncFingerprint returns a stable SHA-256 over the JSON-marshaled Desired
// AND the set of pod addresses it was applied to. Used to short-circuit when
// nothing has changed since the last successful sync.
//
// The address set is part of the fingerprint on purpose: SyncedReplicas is a
// count, so it can't distinguish "same 3 pods" from "one pod was recreated
// with a new IP and empty runtime tables." Folding the (sorted, deterministic)
// addresses in means a membership change busts the short-circuit and forces a
// re-push to the fresh pod, rather than waiting for the safety requeue.
//
// On marshal failure it returns a sentinel that cannot equal a real hex SHA,
// so the short-circuit can never spuriously match an unset ("") status.
func syncFingerprint(d *proxysqlclient.Desired, addrs []string) string {
	b, err := json.Marshal(d)
	if err != nil {
		return "marshal-error"
	}
	h := sha256.New()
	h.Write(b)
	// addrs is already sorted by discoverPodAddresses; a NUL separator keeps
	// the boundaries unambiguous.
	for _, a := range addrs {
		h.Write([]byte{0})
		h.Write([]byte(a))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func combinedSyncFingerprint(d *proxysqlclient.Desired, rdsState *rdsReconcileState, version int64, addrs []string) string {
	value := struct {
		Native  *proxysqlclient.Desired
		RDS     any
		Version int64
	}{Native: d, Version: version}
	if rdsState != nil {
		value.RDS = rdsState.desired
	}
	b, err := json.Marshal(value)
	if err != nil {
		return "marshal-error"
	}
	h := sha256.New()
	h.Write(b)
	for _, addr := range addrs {
		h.Write([]byte{0})
		h.Write([]byte(addr))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// resyncDue reports whether a drift check is overdue: true if we've never
// synced (last == nil) or at least interval has elapsed since the last time
// desired state was asserted (written or verified). This forces the reconciler
// past the hash short-circuit periodically so externally-drifted runtime state
// is detected and re-pushed (level-based reconciliation) rather than skipped
// forever.
func resyncDue(last *metav1.Time, now time.Time, interval time.Duration) bool {
	return last == nil || now.Sub(last.Time) >= interval
}

func joinErrs(errs []error) string {
	if len(errs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(errs))
	for _, e := range errs {
		parts = append(parts, e.Error())
	}
	return joinTrunc(parts, 512)
}

// joinTrunc joins parts with "; " and truncates to max characters so the
// Conditions message doesn't blow past the K8s 1MiB resource size limit
// when every replica is failing.
func joinTrunc(parts []string, max int) string {
	var b strings.Builder
	for i, p := range parts {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(p)
		if b.Len() > max {
			s := b.String()
			return s[:max] + "..."
		}
	}
	return b.String()
}

// SetupWithManager wires the controller into the manager.
// Watches:
//   - ProxySQLConfig (primary).
//   - ProxySQLCluster: re-reconcile any configs targeting a cluster when it
//     changes (status flip, admin secret rotation, replica count change).
//   - Pods: re-reconcile when a ProxySQL pod becomes Ready or restarts, so
//     fresh pods get config pushed without waiting for the 30s safety requeue.
//   - Secrets: re-reconcile configs when a referenced password Secret or the
//     target cluster's admin Secret changes, so rotation converges immediately.
func (r *ProxySQLConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&proxysqlv1alpha1.ProxySQLConfig{}).
		Watches(&proxysqlv1alpha1.ProxySQLCluster{}, handler.EnqueueRequestsFromMapFunc(r.configsForCluster)).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.configsForPod)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.configsForSecret)).
		Named("proxysqlconfig").
		Complete(r)
}

func (r *ProxySQLConfigReconciler) configsForCluster(ctx context.Context, obj client.Object) []reconcile.Request {
	cluster, ok := obj.(*proxysqlv1alpha1.ProxySQLCluster)
	if !ok {
		return nil
	}
	var configs proxysqlv1alpha1.ProxySQLConfigList
	if err := r.List(ctx, &configs, client.InNamespace(cluster.Namespace)); err != nil {
		return nil
	}
	var out []reconcile.Request
	for _, c := range configs.Items {
		if c.Spec.ClusterRef.Name == cluster.Name {
			out = append(out, reconcile.Request{Name: c.Name, Namespace: c.Namespace})
		}
	}
	return out
}

func (r *ProxySQLConfigReconciler) configsForPod(ctx context.Context, obj client.Object) []reconcile.Request {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}
	clusterName := pod.Labels["proxysql.com/cluster"]
	if clusterName == "" {
		return nil
	}
	var configs proxysqlv1alpha1.ProxySQLConfigList
	if err := r.List(ctx, &configs, client.InNamespace(pod.Namespace)); err != nil {
		return nil
	}
	var out []reconcile.Request
	for _, c := range configs.Items {
		if c.Spec.ClusterRef.Name == clusterName {
			out = append(out, reconcile.Request{Name: c.Name, Namespace: c.Namespace})
		}
	}
	return out
}

// configsForSecret maps a Secret event to every ProxySQLConfig that consumes
// it — either as a user passwordSecretRef or as the admin Secret of the
// cluster the config targets. This makes password rotation converge on the
// next reconcile instead of waiting for the drift resync interval.
func (r *ProxySQLConfigReconciler) configsForSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	sec, ok := obj.(*corev1.Secret)
	if !ok {
		return nil
	}
	var configs proxysqlv1alpha1.ProxySQLConfigList
	if err := r.List(ctx, &configs, client.InNamespace(sec.Namespace)); err != nil {
		return nil
	}
	if len(configs.Items) == 0 {
		return nil
	}
	// Clusters whose derived admin-secret name matches this Secret. On list
	// failure, degrade gracefully: log and still return user-ref matches.
	adminOf := map[string]bool{}
	var clusters proxysqlv1alpha1.ProxySQLClusterList
	if err := r.List(ctx, &clusters, client.InNamespace(sec.Namespace)); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list ProxySQLClusters while mapping Secret event; admin-secret matches will be skipped",
			"secret", sec.Name, "namespace", sec.Namespace)
	} else {
		for i := range clusters.Items {
			if builders.New(&clusters.Items[i], r.Scheme, builders.Passwords{}).SecretName() == sec.Name {
				adminOf[clusters.Items[i].Name] = true
			}
		}
	}
	var out []reconcile.Request
	for _, c := range configs.Items {
		if adminOf[c.Spec.ClusterRef.Name] || configReferencesSecret(&c, sec.Name) {
			out = append(out, reconcile.Request{Name: c.Name, Namespace: c.Namespace})
		}
	}
	return out
}

func configReferencesSecret(c *proxysqlv1alpha1.ProxySQLConfig, name string) bool {
	for _, u := range c.Spec.MySQLUsers {
		if u.PasswordSecretRef.Name == name {
			return true
		}
	}
	for _, u := range c.Spec.PostgreSQLUsers {
		if u.PasswordSecretRef.Name == name {
			return true
		}
	}
	return false
}

// clusterHostgroups converts mysqlGaleraHostgroups / mysqlGroupReplicationHostgroups
// spec rows to their resolved form. It returns nil for an empty spec so the
// sync fingerprint of a config that never sets either field is unchanged.
func clusterHostgroups(rows []proxysqlv1alpha1.MySQLClusterHostgroup) []proxysqlclient.MySQLClusterHostgroup {
	if len(rows) == 0 {
		return nil
	}
	out := make([]proxysqlclient.MySQLClusterHostgroup, 0, len(rows))
	for _, h := range rows {
		out = append(out, proxysqlclient.MySQLClusterHostgroup{
			WriterHostgroup: h.WriterHostgroup, BackupWriterHostgroup: h.BackupWriterHostgroup,
			ReaderHostgroup: h.ReaderHostgroup, OfflineHostgroup: h.OfflineHostgroup,
			Active: h.Active, MaxWriters: h.MaxWriters, WriterIsAlsoReader: h.WriterIsAlsoReader,
			MaxTransactionsBehind: h.MaxTransactionsBehind, Comment: h.Comment,
		})
	}
	return out
}
