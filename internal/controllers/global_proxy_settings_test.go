// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	capmeta "github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/projectcapsule/capsule-proxy/api/v1beta1"
	"github.com/projectcapsule/capsule-proxy/internal/indexer"
	"github.com/projectcapsule/capsule-proxy/internal/outbound"
)

type globalStatusClient struct {
	client.Client
	updates  atomic.Int64
	conflict atomic.Bool
}
type globalStatusWriter struct {
	client.SubResourceWriter
	owner *globalStatusClient
}

func (c *globalStatusClient) Status() client.SubResourceWriter {
	return globalStatusWriter{SubResourceWriter: c.Client.Status(), owner: c}
}
func (w globalStatusWriter) Update(ctx context.Context, obj client.Object, options ...client.SubResourceUpdateOption) error {
	w.owner.updates.Add(1)
	if w.owner.conflict.CompareAndSwap(true, false) {
		return apierrors.NewConflict(schema.GroupResource{Resource: "globalproxysettings"}, obj.GetName(), nil)
	}
	return w.SubResourceWriter.Update(ctx, obj, options...)
}

func controllerSetting() *v1beta1.GlobalProxySettings {
	return &v1beta1.GlobalProxySettings{ObjectMeta: metav1.ObjectMeta{Name: "remote", UID: "remote", Generation: 1}, Spec: v1beta1.GlobalProxySettingsSpec{Cluster: &v1beta1.ProxyCluster{Kubeconfig: v1beta1.KubeconfigSecretReference{SecretNamespace: "proxy", SecretName: "credentials"}}, Rules: []v1beta1.GlobalSubjectSpec{{ClusterResources: []v1beta1.ClusterResource{{APIGroups: []string{"test.example"}, Resources: []string{"databases"}, Operations: []v1beta1.ClusterResourceOperation{v1beta1.ClusterResourceOperationCreate}}}}}}}
}

func newGlobalController(t testing.TB, setting *v1beta1.GlobalProxySettings, objects ...client.Object) (*GlobalProxySettingsReconciler, *globalStatusClient) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects = append(objects, setting)
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&v1beta1.GlobalProxySettings{}).WithIndex(&v1beta1.GlobalProxySettings{}, indexer.GlobalSecretField, indexer.GlobalProxySettingSecret{}.Func()).Build()
	cl := &globalStatusClient{Client: base}
	r := &GlobalProxySettingsReconciler{Client: cl, reader: base, Outbound: outbound.NewCache(), QPS: 1000, Burst: 1000, Conditions: prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "capsule_proxy_globalproxysettings_condition", Help: "test"}, []string{"name", "condition", "status"})}
	r.observeSetting(setting)
	return r, cl
}

func TestGlobalSettingsReadinessAndMetrics(t *testing.T) {
	for _, mode := range []string{"local", "missing Secret", "missing key", "invalid config", "remote selector", "local mutation"} {
		t.Run(mode, func(t *testing.T) {
			setting := controllerSetting()
			var objects []client.Object
			want := metav1.ConditionFalse
			reason := "SecretUnavailable"
			switch mode {
			case "local":
				setting.Spec.Cluster = nil
				setting.Spec.Rules[0].ClusterResources[0].Operations = nil
				want, reason = metav1.ConditionTrue, capmeta.SucceededReason
			case "missing key":
				objects = append(objects, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "proxy"}})
				reason = "SecretKeyMissing"
			case "invalid config":
				objects = append(objects, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "proxy"}, Data: map[string][]byte{"kubeconfig": []byte("do-not-log-secret")}})
				reason = "InvalidKubeconfig"
			case "remote selector":
				setting.Spec.Rules[0].ClusterResources[0].Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"tenant": "a"}}
				reason = "InvalidRules"
			case "local mutation":
				setting.Spec.Cluster = nil
				reason = "InvalidRules"
			}
			r, cl := newGlobalController(t, setting, objects...)
			registry := prometheus.NewRegistry()
			registry.MustRegister(r.Conditions)
			result, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKey{Name: setting.Name}})
			if err != nil {
				t.Fatal(err)
			}
			current := &v1beta1.GlobalProxySettings{}
			if err = cl.Get(t.Context(), client.ObjectKeyFromObject(setting), current); err != nil {
				t.Fatal(err)
			}
			condition := current.Status.Conditions.GetConditionByType(capmeta.ReadyCondition)
			if condition == nil || condition.Status != want || condition.Reason != reason || condition.ObservedGeneration != 1 || current.Status.ObservedGeneration != 1 || strings.Contains(condition.Message, "do-not-log-secret") {
				t.Fatalf("incorrect status: %+v", current.Status)
			}
			if (result.RequeueAfter > 0) != (setting.Spec.Cluster != nil) {
				t.Fatalf("incorrect requeue: %+v", result)
			}
			before := current.DeepCopy()
			writes := cl.updates.Load()
			if _, err = r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(setting)}); err != nil {
				t.Fatal(err)
			}
			if err = cl.Get(t.Context(), client.ObjectKeyFromObject(setting), current); err != nil || cl.updates.Load() != writes || !reflect.DeepEqual(before.Status, current.Status) {
				t.Fatalf("unchanged status rewritten: %v", err)
			}
			families, err := registry.Gather()
			if err != nil {
				t.Fatal(err)
			}
			if len(families) != 1 || len(families[0].Metric) != 3 {
				t.Fatal("condition metric is not one-hot")
			}
			for _, metric := range families[0].Metric {
				var status string
				for _, label := range metric.Label {
					if label.GetName() == "status" {
						status = label.GetValue()
					}
				}
				expected := float64(0)
				if status == string(want) {
					expected = 1
				}
				if metric.Gauge.GetValue() != expected {
					t.Fatalf("incorrect metric: %v", metric)
				}
			}
		})
	}
}

func controllerSecret(t testing.TB) (*corev1.Secret, *httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/version":
			_, _ = io.WriteString(w, `{"major":"1","minor":"37","gitVersion":"v1.37.0"}`)
		case "/api":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"APIVersions","versions":["v1"]}`)
		case "/api/v1":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"v1","resources":[]}`)
		case "/apis":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"APIGroupList","groups":[{"name":"test.example","versions":[{"groupVersion":"test.example/v1","version":"v1"}],"preferredVersion":{"groupVersion":"test.example/v1","version":"v1"}}]}`)
		case "/apis/test.example/v1":
			_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"APIResourceList","groupVersion":"test.example/v1","resources":[{"name":"databases","kind":"Database","namespaced":false,"verbs":["create","get","list"]}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	config := clientcmdapi.NewConfig()
	config.Clusters["target"] = &clientcmdapi.Cluster{Server: server.URL, CertificateAuthorityData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
	config.AuthInfos["proxy"] = &clientcmdapi.AuthInfo{Token: "destination-token"}
	config.Contexts["target"] = &clientcmdapi.Context{Cluster: "target", AuthInfo: "proxy"}
	config.CurrentContext = "target"
	data, err := clientcmd.Write(*config)
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "proxy", UID: "secret"}, Data: map[string][]byte{"kubeconfig": data}}, server, &calls
}

func TestGlobalSettingsConnectionReuseAndRotation(t *testing.T) {
	setting := controllerSetting()
	secret, _, calls := controllerSecret(t)
	r, cl := newGlobalController(t, setting, secret)
	cl.conflict.Store(true)
	request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(setting)}
	if _, err := r.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	endpoint, err := r.Outbound.Lookup(setting)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(endpoint.CloseIdleConnections)
	before := calls.Load()
	if _, err = r.Reconcile(t.Context(), request); err != nil || calls.Load() != before {
		t.Fatalf("warm reconcile repeated discovery: %d -> %d, %v", before, calls.Load(), err)
	}
	got, err := r.Outbound.Lookup(setting)
	if err != nil || got != endpoint {
		t.Fatal("warm reconcile replaced connection")
	}
	current := &corev1.Secret{}
	if err = cl.Get(t.Context(), client.ObjectKeyFromObject(secret), current); err != nil {
		t.Fatal(err)
	}
	current.Data["kubeconfig"] = []byte("invalid")
	if err = cl.Update(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer queue.ShutDown()
	r.enqueueSecret(t.Context(), current, queue)
	if queue.Len() != 1 {
		t.Fatal("Secret index did not enqueue its setting")
	}
	if _, err = r.Outbound.Lookup(setting); err == nil {
		t.Fatal("invalidated credentials remained available")
	}
	if _, err = r.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	observed := &v1beta1.GlobalProxySettings{}
	if err = cl.Get(t.Context(), request.NamespacedName, observed); err != nil {
		t.Fatal(err)
	}
	if ready := observed.Status.Conditions.GetConditionByType(capmeta.ReadyCondition); ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != "InvalidKubeconfig" {
		t.Fatalf("rotation failure not reported: %+v", observed.Status)
	}
	if err = cl.Get(t.Context(), client.ObjectKeyFromObject(secret), current); err != nil {
		t.Fatal(err)
	}
	current.Data = secret.Data
	if err = cl.Update(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	r.enqueueSecret(t.Context(), current, queue)
	if _, err = r.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	replacement, err := r.Outbound.Lookup(setting)
	if err != nil || replacement == endpoint {
		t.Fatalf("restored credentials not rebuilt: %v", err)
	}
	t.Cleanup(replacement.CloseIdleConnections)
}

func TestGlobalSettingsStatusDoesNotObserveNewerGeneration(t *testing.T) {
	setting := controllerSetting()
	setting.Spec.Cluster = nil
	setting.Spec.Rules = nil
	r, cl := newGlobalController(t, setting)
	current := setting.DeepCopy()
	current.Generation = 2
	if err := cl.Update(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	condition := capmeta.NewReadyCondition(setting)
	condition.ObservedGeneration = 1
	if err := r.updateStatus(t.Context(), setting, condition); err != errSettingsChanged {
		t.Fatalf("outdated generation accepted: %v", err)
	}
	if cl.updates.Load() != 0 {
		t.Fatal("outdated status was persisted")
	}
	r.Outbound.Remove(setting.Name)
	if err := cl.Delete(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: types.NamespacedName{Name: setting.Name}}); err != nil {
		t.Fatal(err)
	}
}
