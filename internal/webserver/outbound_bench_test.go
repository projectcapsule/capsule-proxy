// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package webserver

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/projectcapsule/capsule-proxy/api/v1beta1"
	"github.com/projectcapsule/capsule-proxy/internal/outbound"
)

func BenchmarkOutboundLocalPassThrough(b *testing.B) {
	for _, count := range []int{-1, 0, 1, 1000} {
		b.Run(fmt.Sprintf("settings=%d", count), func(b *testing.B) {
			f := newGlobalAccessFixture(b, true, true, true)
			if count >= 0 {
				f.filter.outbound = outbound.NewCache()
			}
			for i := 0; i < count; i++ {
				setting := &v1beta1.GlobalProxySettings{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("setting-%d", i), UID: types.UID(fmt.Sprintf("uid-%d", i)), Generation: 1}, Spec: v1beta1.GlobalProxySettingsSpec{Cluster: &v1beta1.ProxyCluster{Kubeconfig: v1beta1.KubeconfigSecretReference{SecretNamespace: "proxy", SecretName: "credentials"}}, Rules: []v1beta1.GlobalSubjectSpec{{ClusterResources: []v1beta1.ClusterResource{{APIGroups: []string{fmt.Sprintf("unrelated-%d.example", i)}, Resources: []string{"databases"}}}}}}}
				f.filter.outbound.Track(setting)
			}
			var requests int
			handler := f.filter.outboundMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests++; w.WriteHeader(http.StatusNoContent) }))
			original := httptest.NewRequest(http.MethodGet, "/api/v1/nodes/example", nil)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, original.Clone(b.Context()))
				if w.Code != http.StatusNoContent {
					b.Fatalf("unexpected interception: %d", w.Code)
				}
			}
			b.StopTimer()
			if requests != b.N || f.reader.globalLists.Load() != 0 || f.writer.tokens.Load() != 0 || f.writer.reviews.Load() != 0 {
				b.Fatal("unrelated request performed policy/authentication work")
			}
		})
	}
}

func BenchmarkOutboundRouteRejection(b *testing.B) {
	for _, mode := range []string{"unavailable", "conflict", "unmatched"} {
		b.Run(mode, func(b *testing.B) {
			f := newOutboundFixture(b)
			user := "external"
			switch mode {
			case "unavailable":
				f.base.filter.outbound.NotReady(f.setting)
			case "conflict":
				other := f.setting.DeepCopy()
				other.Name, other.UID, other.ResourceVersion = "conflicting", "conflicting", ""
				other.Spec.Cluster.Kubeconfig.SecretName = "different"
				f.publish(b, other)
			case "unmatched":
				user = "other-user"
			}
			gvk := schema.GroupVersionKind{Group: "database.example", Version: "v1", Kind: "databases"}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				endpoint, err := f.base.filter.selectOutbound(b.Context(), user, nil, gvk, v1beta1.ClusterResourceOperationGet)
				if endpoint != nil || (mode == "unavailable" && !apierrors.IsServiceUnavailable(err)) || (mode == "conflict" && !apierrors.IsConflict(err)) || (mode == "unmatched" && err != nil) {
					b.Fatalf("unexpected routing result: %v %v", endpoint, err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(f.base.reader.globalLists.Load())/float64(b.N), "indexed-LIST/op")
		})
	}
}

func BenchmarkOutboundRouteSelection(b *testing.B) {
	for _, count := range []int{1, 32} {
		for _, groupCount := range []int{0, 16} {
			b.Run(fmt.Sprintf("settings=%d/groups=%d", count, groupCount), func(b *testing.B) {
				f := newOutboundFixture(b)
				for i := 1; i < count; i++ {
					setting := f.setting.DeepCopy()
					setting.Name = fmt.Sprintf("setting-%d", i)
					setting.UID = types.UID(setting.Name)
					setting.ResourceVersion = ""
					f.publish(b, setting)
				}
				groups := make([]string, groupCount)
				for i := range groups {
					groups[i] = fmt.Sprintf("unrelated-group-%d", i)
				}
				gvk := schema.GroupVersionKind{Group: "database.example", Version: "v1", Kind: "databases"}
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					endpoint, err := f.base.filter.selectOutbound(b.Context(), "external", groups, gvk, v1beta1.ClusterResourceOperationCreate)
					if err != nil || endpoint != f.endpoint {
						b.Fatalf("route selection failed: %v", err)
					}
				}
				b.StopTimer()
				b.ReportMetric(float64(f.base.reader.globalLists.Load())/float64(b.N), "indexed-LIST/op")
			})
		}
	}
}
