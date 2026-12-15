// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package webserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	capsulerbac "github.com/projectcapsule/capsule/pkg/api/rbac"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule-proxy/api/v1beta1"
	"github.com/projectcapsule/capsule-proxy/internal/modules"
	"github.com/projectcapsule/capsule-proxy/internal/modules/metric"
	"github.com/projectcapsule/capsule-proxy/internal/modules/node"
)

type legacyNodeReader struct {
	client.Reader
	lists int
	fail  bool
}

func (r *legacyNodeReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.NodeList); ok {
		r.lists++
		if r.fail {
			return errors.New("node lookup failed")
		}
	}
	return r.Reader.List(ctx, list, opts...)
}

func TestLegacyNodeOperationBoundary(t *testing.T) {
	isolateCapsuleIdentities(t)
	for _, resource := range []struct {
		path string
		list func(client.Reader) modules.Module
		get  func(client.Reader) modules.Module
	}{
		{"/api/v1/nodes", node.List, node.Get},
		{"/apis/metrics.k8s.io/v1beta1/nodes", metric.List, metric.Get},
	} {
		for _, named := range []bool{false, true} {
			for _, mode := range []string{"default", "list", "unrelated-kind", "unmatched-subject", "empty-selection", "lookup-error", "patch-denied", "patch-native-allowed", "patch-allowed", "delete-denied", "delete-allowed", "create-denied"} {
				t.Run(fmt.Sprintf("%s/named=%t/%s", resource.path, named, mode), func(t *testing.T) {
					f := newGlobalAccessFixture(t, true, true, false)
					// Both tenants belong to this caller. Only tenant A may grant
					// node access; B's empty selector must never broaden that grant.
					for _, name := range []string{"tenant-a", "tenant-b"} {
						obj := &capsulev1beta2.Tenant{}
						if err := f.client.Get(t.Context(), client.ObjectKey{Name: name}, obj); err != nil {
							t.Fatal(err)
						}
						obj.Status.Owners = capsulerbac.OwnerStatusListSpec{{UserSpec: capsulerbac.UserSpec{Kind: capsulerbac.ServiceAccountOwner, Name: promotedUsername}}}
						if name == "tenant-a" {
							obj.Spec.NodeSelector = map[string]string{"tenant": "a"}
							if mode == "empty-selection" {
								obj.Spec.NodeSelector["tenant"] = "missing"
							}
						}
						if err := f.client.Update(t.Context(), obj); err != nil {
							t.Fatal(err)
						}
					}
					for _, name := range []string{"a", "b"} {
						if err := f.client.Create(t.Context(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-" + name, Labels: map[string]string{"kubernetes.io/hostname": "node-" + name, "tenant": name}}}); err != nil {
							t.Fatal(err)
						}
					}
					setting := &v1beta1.ProxySetting{}
					if err := f.client.Get(t.Context(), client.ObjectKey{Name: "self-grant", Namespace: "tenant-a-ns"}, setting); err != nil {
						t.Fatal(err)
					}
					kind := capsulerbac.NodesProxy
					ops := []capsulerbac.ProxyOperation{capsulerbac.ListOperation}
					method, target := http.MethodGet, "node-a"
					wantStatus, wantLists, wantForward, wantNative := 200, 1, int64(1), int64(0)
					switch mode {
					case "default":
						ops = nil
					case "unrelated-kind":
						kind = capsulerbac.StorageClassesProxy
					case "unmatched-subject":
						setting.Spec.Subjects[0].Name = "somebody-else"
					case "empty-selection":
						target = "node-b"
					case "patch-denied", "patch-native-allowed", "patch-allowed":
						method = http.MethodPatch
					case "delete-denied", "delete-allowed":
						method = http.MethodDelete
					case "create-denied":
						method = http.MethodPost
					}
					if mode == "patch-allowed" {
						ops = append(ops, capsulerbac.UpdateOperation)
					}
					if mode == "delete-allowed" {
						ops = append(ops, capsulerbac.DeleteOperation)
					}
					denied := mode == "default" || mode == "unrelated-kind" || mode == "unmatched-subject" || mode == "patch-denied" || mode == "patch-native-allowed" || mode == "delete-denied" || mode == "create-denied"
					if denied {
						wantStatus, wantLists, wantForward = 400, 0, 0
						if named {
							wantStatus = 404
							if method != http.MethodGet {
								wantStatus, wantNative = 403, 1
							}
						}
					}
					if mode == "patch-native-allowed" && named {
						f.nativeStatus, wantStatus = http.StatusOK, http.StatusOK
					}
					if mode == "empty-selection" && named {
						wantStatus, wantForward = 404, 0
					}
					if mode == "lookup-error" {
						wantStatus, wantForward = 400, 0
					}
					setting.Spec.Subjects[0].ProxyOperations = []capsulerbac.ProxySettings{{Kind: kind, Operations: ops}}
					if err := f.client.Update(t.Context(), setting); err != nil {
						t.Fatal(err)
					}
					reader := &legacyNodeReader{Reader: f.client, fail: mode == "lookup-error"}
					router := mux.NewRouter()
					router.Use(f.filter.reverseProxyMiddleware)
					f.filter.registerModule(router, resource.list(reader))
					f.filter.registerModule(router, resource.get(reader))
					path := resource.path
					if named {
						path += "/" + target
					}
					r := promotionRequest(t.Context(), promotedUsername)
					r.Method, r.URL.Path = method, path
					r.URL.RawQuery = "labelSelector=tenant%3Da&fieldSelector=metadata.name%3Dnode-a&resourceVersion=123&limit=5&watch=true"
					response := httptest.NewRecorder()
					router.ServeHTTP(response, r)
					if response.Code != wantStatus || reader.lists != wantLists || f.forwarded.Load() != wantForward || f.native.Load() != wantNative {
						t.Fatalf("status=%d lists=%d forwarded=%d native=%d; want %d/%d/%d/%d: %s", response.Code, reader.lists, f.forwarded.Load(), f.native.Load(), wantStatus, wantLists, wantForward, wantNative, response.Body.String())
					}
					if wantForward > 0 {
						upstream := f.last.Load()
						selector, err := labels.Parse(upstream.URL.Query().Get("labelSelector"))
						if err != nil || selector.Matches(labels.Set{"kubernetes.io/hostname": "node-a", "tenant": "a"}) != (mode != "empty-selection") || selector.Matches(labels.Set{"kubernetes.io/hostname": "node-b", "tenant": "a"}) {
							t.Fatalf("lost tenant boundary: %v, %v", selector, err)
						}
						if upstream.URL.Query().Get("resourceVersion") != "123" || upstream.URL.Query().Get("fieldSelector") != "metadata.name=node-a" || upstream.URL.Query().Get("limit") != "5" || upstream.URL.Query().Get("watch") != "true" {
							t.Fatal("lost caller query parameters")
						}
						// Revoke the operation and verify the very next request does
						// not reuse the previous grant or perform another node read.
						setting.Spec.Subjects[0].ProxyOperations = nil
						if err := f.client.Update(t.Context(), setting); err != nil {
							t.Fatal(err)
						}
						next := promotionRequest(t.Context(), promotedUsername)
						next.URL.Path = path
						revoked := httptest.NewRecorder()
						router.ServeHTTP(revoked, next)
						if revoked.Code != 400 && revoked.Code != 404 || f.forwarded.Load() != wantForward || reader.lists != wantLists {
							t.Fatalf("revocation failed: %d %s", revoked.Code, revoked.Body.String())
						}
					}
					if wantStatus == 400 || wantStatus == 404 {
						var status metav1.Status
						if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil || status.Code != int32(wantStatus) || status.Details.Kind != "nodes" {
							t.Fatalf("invalid Kubernetes error: %s", response.Body.String())
						}
					}
				})
			}
		}
	}
}
