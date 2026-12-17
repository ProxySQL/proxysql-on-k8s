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
	"reflect"
	"testing"

	proxysqlv1alpha1 "github.com/ProxySQL/kubernetes/operator/api/v1alpha1"
	"github.com/ProxySQL/kubernetes/operator/internal/proxysqlclient"
)

func TestConfigToDesired_MapsClusterHostgroups(t *testing.T) {
	on, two, one, fifty := true, int32(2), int32(1), int32(50)
	cfg := &proxysqlv1alpha1.ProxySQLConfig{}
	cfg.Spec.MySQLGaleraHostgroups = []proxysqlv1alpha1.MySQLClusterHostgroup{{
		WriterHostgroup: 10, BackupWriterHostgroup: 11, ReaderHostgroup: 20, OfflineHostgroup: 30,
		Active: &on, MaxWriters: &two, WriterIsAlsoReader: &one, MaxTransactionsBehind: &fifty, Comment: "pxc",
	}}
	cfg.Spec.MySQLGroupReplicationHostgroups = []proxysqlv1alpha1.MySQLClusterHostgroup{{
		WriterHostgroup: 40, BackupWriterHostgroup: 41, ReaderHostgroup: 50, OfflineHostgroup: 60,
	}}
	d, err := (&ProxySQLConfigReconciler{}).configToDesired(context.Background(), cfg)
	if err != nil {
		t.Fatalf("configToDesired: %v", err)
	}
	wantGalera := []proxysqlclient.MySQLClusterHostgroup{{
		WriterHostgroup: 10, BackupWriterHostgroup: 11, ReaderHostgroup: 20, OfflineHostgroup: 30,
		Active: &on, MaxWriters: &two, WriterIsAlsoReader: &one, MaxTransactionsBehind: &fifty, Comment: "pxc",
	}}
	if !reflect.DeepEqual(d.MySQLGaleraHostgroups, wantGalera) {
		t.Errorf("galera = %+v, want %+v", d.MySQLGaleraHostgroups, wantGalera)
	}
	wantGR := []proxysqlclient.MySQLClusterHostgroup{{WriterHostgroup: 40, BackupWriterHostgroup: 41, ReaderHostgroup: 50, OfflineHostgroup: 60}}
	if !reflect.DeepEqual(d.MySQLGroupReplicationHostgroups, wantGR) {
		t.Errorf("group replication = %+v, want %+v", d.MySQLGroupReplicationHostgroups, wantGR)
	}

	empty, err := (&ProxySQLConfigReconciler{}).configToDesired(context.Background(), &proxysqlv1alpha1.ProxySQLConfig{})
	if err != nil {
		t.Fatalf("configToDesired(empty): %v", err)
	}
	if empty.MySQLGaleraHostgroups != nil || empty.MySQLGroupReplicationHostgroups != nil {
		t.Error("unset fields must stay nil so the sync fingerprint is upgrade-stable")
	}
}

// Setting either table is a spec change and must bust the hash short-circuit.
func TestSyncFingerprint_ChangesWithClusterHostgroups(t *testing.T) {
	addrs := []string{"10.0.0.1:6032"}
	base := syncFingerprint(upgradeStableDesired(), addrs)
	row := []proxysqlclient.MySQLClusterHostgroup{{WriterHostgroup: 10, BackupWriterHostgroup: 11, ReaderHostgroup: 20, OfflineHostgroup: 30}}
	g := upgradeStableDesired()
	g.MySQLGaleraHostgroups = row
	gr := upgradeStableDesired()
	gr.MySQLGroupReplicationHostgroups = row
	fg, fgr := syncFingerprint(g, addrs), syncFingerprint(gr, addrs)
	if base == fg || base == fgr || fg == fgr {
		t.Fatalf("tables must change the fingerprint distinctly: base=%s galera=%s gr=%s", base, fg, fgr)
	}
}
