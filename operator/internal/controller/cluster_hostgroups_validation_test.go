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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	proxysqlv1alpha1 "github.com/ProxySQL/kubernetes/operator/api/v1alpha1"
)

// The CRD (not the operator) rejects rows ProxySQL's CHECK constraints would
// refuse, so a bad spec fails at kubectl apply instead of on every sync.
var _ = Describe("ProxySQLConfig galera / group replication hostgroup validation", func() {
	ctx := context.Background()
	row := func(w, bw, r, o int32) proxysqlv1alpha1.MySQLClusterHostgroup {
		return proxysqlv1alpha1.MySQLClusterHostgroup{WriterHostgroup: w, BackupWriterHostgroup: bw, ReaderHostgroup: r, OfflineHostgroup: o}
	}
	cfg := func(name string, galera, gr []proxysqlv1alpha1.MySQLClusterHostgroup) *proxysqlv1alpha1.ProxySQLConfig {
		return &proxysqlv1alpha1.ProxySQLConfig{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: proxysqlv1alpha1.ProxySQLConfigSpec{
				ClusterRef:                      corev1.LocalObjectReference{Name: "nonexistent"},
				MySQLGaleraHostgroups:           galera,
				MySQLGroupReplicationHostgroups: gr,
			},
		}
	}

	It("accepts valid rows in both tables", func() {
		c := cfg("hg-valid", []proxysqlv1alpha1.MySQLClusterHostgroup{row(10, 11, 20, 30)}, []proxysqlv1alpha1.MySQLClusterHostgroup{row(0, 1, 2, 3)})
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		Expect(k8sClient.Delete(ctx, c)).To(Succeed())
	})

	DescribeTable("rejects invalid rows",
		func(galera, gr []proxysqlv1alpha1.MySQLClusterHostgroup, wantMsg string) {
			err := k8sClient.Create(ctx, cfg("hg-invalid", galera, gr))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(wantMsg))
		},
		Entry("galera: reader equals writer", []proxysqlv1alpha1.MySQLClusterHostgroup{row(10, 11, 10, 30)}, nil, "must all be different"),
		Entry("galera: offline equals backup writer", []proxysqlv1alpha1.MySQLClusterHostgroup{row(10, 11, 20, 11)}, nil, "must all be different"),
		Entry("group replication: backup writer equals reader", nil, []proxysqlv1alpha1.MySQLClusterHostgroup{row(10, 20, 20, 30)}, "must all be different"),
		Entry("galera: reader hostgroup 0", []proxysqlv1alpha1.MySQLClusterHostgroup{row(10, 11, 0, 30)}, nil, "readerHostgroup"),
		Entry("group replication: writerIsAlsoReader out of range", nil, func() []proxysqlv1alpha1.MySQLClusterHostgroup {
			r := row(10, 11, 20, 30)
			three := int32(3)
			r.WriterIsAlsoReader = &three
			return []proxysqlv1alpha1.MySQLClusterHostgroup{r}
		}(), "writerIsAlsoReader"),
		Entry("galera: duplicate writerHostgroup key", []proxysqlv1alpha1.MySQLClusterHostgroup{row(10, 11, 20, 30), row(10, 12, 21, 31)}, nil, "Duplicate value"),
	)
})
