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

package proxysqlclient

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

// The galera and group replication tables share one column set, so every
// rendering test runs against both.
var clusterHostgroupTables = []struct {
	table string
	set   func(*Desired, []MySQLClusterHostgroup)
}{
	{"mysql_galera_hostgroups", func(d *Desired, r []MySQLClusterHostgroup) { d.MySQLGaleraHostgroups = r }},
	{"mysql_group_replication_hostgroups", func(d *Desired, r []MySQLClusterHostgroup) { d.MySQLGroupReplicationHostgroups = r }},
}

func insertInto(t *testing.T, rec *recorder, table string) string {
	t.Helper()
	for _, q := range rec.queries {
		if strings.HasPrefix(q, "INSERT INTO "+table+" ") {
			return q
		}
	}
	t.Fatalf("no INSERT INTO %s; queries=%v", table, rec.queries)
	return ""
}

func TestSync_ClusterHostgroups_FullRow_RendersAllColumns(t *testing.T) {
	off, three, two, hundred := false, int32(3), int32(2), int32(100)
	for _, tc := range clusterHostgroupTables {
		t.Run(tc.table, func(t *testing.T) {
			rec := &recorder{}
			d := &Desired{}
			tc.set(d, []MySQLClusterHostgroup{{
				WriterHostgroup: 10, BackupWriterHostgroup: 11, ReaderHostgroup: 20, OfflineHostgroup: 30,
				Active: &off, MaxWriters: &three, WriterIsAlsoReader: &two, MaxTransactionsBehind: &hundred,
				Comment: "it's",
			}})
			if err := Sync(context.Background(), rec, d); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			want := "INSERT INTO " + tc.table + " (writer_hostgroup,backup_writer_hostgroup,reader_hostgroup," +
				"offline_hostgroup,active,max_writers,writer_is_also_reader,max_transactions_behind,comment) VALUES " +
				"(10,11,20,30,0,3,2,100,'it''s')"
			if got := insertInto(t, rec, tc.table); got != want {
				t.Errorf("insert mismatch:\n got: %s\nwant: %s", got, want)
			}
		})
	}
}

// Unset optional columns render ProxySQL's column defaults (active=1,
// max_writers=1, writer_is_also_reader=0, max_transactions_behind=0 on
// proxysql/proxysql:3.0 = 3.0.13), never NULL.
func TestSync_ClusterHostgroups_EmptyOptionals_RenderColumnDefaults(t *testing.T) {
	for _, tc := range clusterHostgroupTables {
		t.Run(tc.table, func(t *testing.T) {
			rec := &recorder{}
			d := &Desired{}
			tc.set(d, []MySQLClusterHostgroup{
				{WriterHostgroup: 10, BackupWriterHostgroup: 11, ReaderHostgroup: 20, OfflineHostgroup: 30},
				{WriterHostgroup: 40, BackupWriterHostgroup: 41, ReaderHostgroup: 50, OfflineHostgroup: 60},
			})
			if err := Sync(context.Background(), rec, d); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			want := "VALUES (10,11,20,30,1,1,0,0,''),(40,41,50,60,1,1,0,0,'')"
			if got := insertInto(t, rec, tc.table); !strings.HasSuffix(got, want) {
				t.Errorf("defaults mismatch:\n got: %s\nwant suffix: %s", got, want)
			}
		})
	}
}

// Both tables belong to the MYSQL SERVERS load family (verified live): they
// are always cleared, and written before the shared LOAD MYSQL SERVERS.
func TestSync_ClusterHostgroups_DeletedAndWrittenBeforeMySQLServersLoad(t *testing.T) {
	for _, tc := range clusterHostgroupTables {
		t.Run(tc.table, func(t *testing.T) {
			empty := &recorder{}
			if err := Sync(context.Background(), empty, &Desired{}); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if !empty.seen("DELETE FROM " + tc.table) {
				t.Errorf("empty Desired must still clear %s; queries=%v", tc.table, empty.queries)
			}
			if empty.seen("INSERT INTO " + tc.table) {
				t.Errorf("empty Desired must not insert into %s", tc.table)
			}

			rec := &recorder{}
			d := &Desired{}
			tc.set(d, []MySQLClusterHostgroup{{WriterHostgroup: 10, BackupWriterHostgroup: 11, ReaderHostgroup: 20, OfflineHostgroup: 30}})
			if err := Sync(context.Background(), rec, d); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			insertIdx, loadIdx := -1, -1
			for i, q := range rec.queries {
				if strings.HasPrefix(q, "INSERT INTO "+tc.table+" ") {
					insertIdx = i
				}
				if q == "LOAD MYSQL SERVERS TO RUNTIME" {
					loadIdx = i
				}
			}
			if insertIdx < 0 || loadIdx < 0 || insertIdx > loadIdx {
				t.Errorf("INSERT (idx %d) must precede LOAD MYSQL SERVERS TO RUNTIME (idx %d)", insertIdx, loadIdx)
			}
		})
	}
}

// Rows that collide across rows (here: a shared reader hostgroup, as Union can
// produce from two individually valid configs) are rejected before the DELETE,
// so the previous rows survive and the shared LOAD does not empty runtime.
func TestSync_ClusterHostgroups_CrossRowCollisionKeepsPreviousRows(t *testing.T) {
	for _, tc := range clusterHostgroupTables {
		t.Run(tc.table, func(t *testing.T) {
			rec := &recorder{}
			d := &Desired{}
			tc.set(d, []MySQLClusterHostgroup{
				{WriterHostgroup: 10, BackupWriterHostgroup: 11, ReaderHostgroup: 20, OfflineHostgroup: 30},
				{WriterHostgroup: 40, BackupWriterHostgroup: 41, ReaderHostgroup: 20, OfflineHostgroup: 60},
			})
			err := Sync(context.Background(), rec, d)
			if err == nil || !strings.Contains(err.Error(), tc.table) || !strings.Contains(err.Error(), "reader_hostgroup 20") {
				t.Fatalf("Sync err = %v, want a %s reader_hostgroup 20 collision", err, tc.table)
			}
			if rec.seen("DELETE FROM "+tc.table) || rec.seen("INSERT INTO "+tc.table) {
				t.Errorf("a rejected set must not touch %s; queries=%v", tc.table, rec.queries)
			}
		})
	}
}

func TestValidateClusterHostgroupsUnique(t *testing.T) {
	row := func(w, b, r, o int32) MySQLClusterHostgroup {
		return MySQLClusterHostgroup{WriterHostgroup: w, BackupWriterHostgroup: b, ReaderHostgroup: r, OfflineHostgroup: o}
	}
	cases := []struct {
		name string
		rows []MySQLClusterHostgroup
		want string
	}{
		{"empty", nil, ""},
		{"distinct", []MySQLClusterHostgroup{row(10, 11, 20, 30), row(40, 41, 50, 60)}, ""},
		{"backup writer", []MySQLClusterHostgroup{row(10, 11, 20, 30), row(40, 11, 50, 60)}, "backup_writer_hostgroup 11"},
		{"reader", []MySQLClusterHostgroup{row(10, 11, 20, 30), row(40, 41, 20, 60)}, "reader_hostgroup 20"},
		{"offline", []MySQLClusterHostgroup{row(10, 11, 20, 30), row(40, 41, 50, 30)}, "offline_hostgroup 30"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateClusterHostgroupsUnique(tc.rows)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to name %q", err, tc.want)
			}
		})
	}
}

// With the AWS plugin owning the MySQL server category, neither table is
// touched, and the native filter drops their intent.
func TestSync_ClusterHostgroups_AWSDBProxyOwnsThem(t *testing.T) {
	rec := &recorder{}
	if err := SyncWithAWSDBProxy(context.Background(), rec, &Desired{}, true); err != nil {
		t.Fatalf("SyncWithAWSDBProxy: %v", err)
	}
	for _, tc := range clusterHostgroupTables {
		if rec.seen(tc.table) {
			t.Errorf("AWS-owned table %s was modified: %v", tc.table, rec.queries)
		}
	}
	row := []MySQLClusterHostgroup{{WriterHostgroup: 10, BackupWriterHostgroup: 11, ReaderHostgroup: 20, OfflineHostgroup: 30}}
	f := NativeDesiredWithAWSDBProxy(&Desired{MySQLGaleraHostgroups: row, MySQLGroupReplicationHostgroups: row})
	if f.MySQLGaleraHostgroups != nil || f.MySQLGroupReplicationHostgroups != nil {
		t.Errorf("native filter kept AWS-owned intent: %+v", f)
	}
}

func TestUnion_ClusterHostgroups_KeyedByWriterHostgroup(t *testing.T) {
	a := &Desired{
		MySQLGaleraHostgroups:           []MySQLClusterHostgroup{{WriterHostgroup: 40, ReaderHostgroup: 50, Comment: "a"}, {WriterHostgroup: 10, ReaderHostgroup: 20, Comment: "a"}},
		MySQLGroupReplicationHostgroups: []MySQLClusterHostgroup{{WriterHostgroup: 100, ReaderHostgroup: 200, Comment: "a"}},
	}
	b := &Desired{
		MySQLGaleraHostgroups:           []MySQLClusterHostgroup{{WriterHostgroup: 10, ReaderHostgroup: 20, Comment: "b"}},
		MySQLGroupReplicationHostgroups: []MySQLClusterHostgroup{{WriterHostgroup: 100, ReaderHostgroup: 200, Comment: "b"}},
	}
	got := Union([]*Desired{a, b})
	wantGalera := []MySQLClusterHostgroup{{WriterHostgroup: 10, ReaderHostgroup: 20, Comment: "b"}, {WriterHostgroup: 40, ReaderHostgroup: 50, Comment: "a"}}
	if !reflect.DeepEqual(got.MySQLGaleraHostgroups, wantGalera) {
		t.Errorf("galera union = %+v, want %+v (sorted, last writer wins)", got.MySQLGaleraHostgroups, wantGalera)
	}
	if len(got.MySQLGroupReplicationHostgroups) != 1 || got.MySQLGroupReplicationHostgroups[0].Comment != "b" {
		t.Errorf("group replication union = %+v, want one row from b", got.MySQLGroupReplicationHostgroups)
	}
	if empty := Union([]*Desired{{}}); empty.MySQLGaleraHostgroups != nil || empty.MySQLGroupReplicationHostgroups != nil {
		t.Errorf("empty sections must stay nil: %+v", empty)
	}
}

func clusterDesired(set func(*Desired, []MySQLClusterHostgroup)) *Desired {
	d := &Desired{MySQLServers: []MySQLServer{
		{Hostgroup: 10, Hostname: "db-0", Port: 3306},
		{Hostgroup: 20, Hostname: "db-1", Port: 3306},
		{Hostgroup: 20, Hostname: "db-2", Port: 3306},
		{Hostgroup: 99, Hostname: "solo", Port: 3306}, // outside every row: exact placement
	}}
	set(d, []MySQLClusterHostgroup{{WriterHostgroup: 10, BackupWriterHostgroup: 11, ReaderHostgroup: 20, OfflineHostgroup: 30}})
	return d
}

// The Galera / Group Replication monitor moving members among the writer,
// backup writer, reader and offline hostgroups of one row is ProxySQL doing
// its job, not drift: the operator must not re-push and undo a failover.
func TestDrift_ClusterHostgroups_MonitorMovesAreNotDrift(t *testing.T) {
	for _, tc := range clusterHostgroupTables {
		t.Run(tc.table, func(t *testing.T) {
			d := clusterDesired(tc.set)
			rs := &RuntimeState{MySQLServers: map[string]string{
				"20:db-0:3306": "ONLINE",  // old writer demoted to reader
				"10:db-1:3306": "ONLINE",  // reader promoted to writer
				"11:db-1:3306": "ONLINE",  // and mirrored into backup writer
				"30:db-2:3306": "ONLINE",  // unhealthy node moved to offline
				"99:solo:3306": "SHUNNED", // unrelated, present
			}}
			if diffs := d.Drift(rs); len(diffs) != 0 {
				t.Errorf("Drift = %v, want none (moves within one row are monitor placement)", diffs)
			}
		})
	}
}

func TestDrift_ClusterHostgroups_MissingAndExtraAreDrift(t *testing.T) {
	for _, tc := range clusterHostgroupTables {
		t.Run(tc.table, func(t *testing.T) {
			d := clusterDesired(tc.set)
			rs := &RuntimeState{MySQLServers: map[string]string{
				"10:db-0:3306":  "ONLINE",
				"20:db-1:3306":  "ONLINE",
				"30:ghost:3306": "ONLINE", // unknown server in the offline hostgroup
				"20:solo:3306":  "ONLINE", // unrelated server moved INTO the row: wrong placement
				// db-2 gone from every hostgroup of the row
			}}
			want := []string{
				"mysql_servers: extra 20:solo:3306",
				"mysql_servers: extra 30:ghost:3306",
				"mysql_servers: missing 20:db-2:3306",
				"mysql_servers: missing 99:solo:3306",
			}
			if diffs := d.Drift(rs); !reflect.DeepEqual(diffs, want) {
				t.Errorf("Drift = %v, want %v", diffs, want)
			}
		})
	}
}

// An inactive row has no monitor, so a server moved within it is drift and
// the reconcile must restore the declared placement.
func TestDrift_ClusterHostgroups_InactiveRowKeepsExactPlacement(t *testing.T) {
	for _, tc := range clusterHostgroupTables {
		t.Run(tc.table, func(t *testing.T) {
			inactive := false
			d := clusterDesired(func(d *Desired, r []MySQLClusterHostgroup) {
				r[0].Active = &inactive
				tc.set(d, r)
			})
			rs := &RuntimeState{MySQLServers: map[string]string{
				"20:db-0:3306": "ONLINE", // writer moved to the reader hostgroup
				"20:db-1:3306": "ONLINE",
				"20:db-2:3306": "ONLINE",
				"99:solo:3306": "ONLINE",
			}}
			want := []string{
				"mysql_servers: extra 20:db-0:3306",
				"mysql_servers: missing 10:db-0:3306",
			}
			if diffs := d.Drift(rs); !reflect.DeepEqual(diffs, want) {
				t.Errorf("Drift = %v, want %v", diffs, want)
			}
		})
	}
}

// Rows sharing a hostgroup with an async replication pair chain into one
// class, as pairs do among themselves.
func TestReplicationClasses_ClusterRowsJoinAndChain(t *testing.T) {
	classes := replicationClasses(
		[]MySQLReplicationHostgroup{{WriterHostgroup: 30, ReaderHostgroup: 31}},
		[]MySQLClusterHostgroup{{WriterHostgroup: 10, BackupWriterHostgroup: 11, ReaderHostgroup: 20, OfflineHostgroup: 30}},
		[]MySQLClusterHostgroup{{WriterHostgroup: 40, BackupWriterHostgroup: 41, ReaderHostgroup: 50, OfflineHostgroup: 60}},
	)
	want := map[int32]int32{10: 10, 11: 10, 20: 10, 30: 10, 31: 10, 40: 40, 41: 40, 50: 40, 60: 40}
	if !reflect.DeepEqual(classes, want) {
		t.Errorf("classes = %v, want %v", classes, want)
	}
	if replicationClasses(nil, nil, nil) != nil {
		t.Error("no rows must keep comparison exact (nil classes)")
	}
}
