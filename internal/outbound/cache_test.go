// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package outbound

import (
	"net/http"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/projectcapsule/capsule-proxy/api/v1beta1"
)

func cacheSetting(name, secret string) *v1beta1.GlobalProxySettings {
	return &v1beta1.GlobalProxySettings{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Generation: 1}, Spec: v1beta1.GlobalProxySettingsSpec{Cluster: &v1beta1.ProxyCluster{Kubeconfig: v1beta1.KubeconfigSecretReference{SecretNamespace: "proxy", SecretName: secret}}, Rules: []v1beta1.GlobalSubjectSpec{{ClusterResources: []v1beta1.ClusterResource{{APIGroups: []string{"database.example"}, Resources: []string{"databases"}}}}}}}
}

func cachedEndpoint() *Endpoint {
	return &Endpoint{httpClient: &http.Client{Transport: http.DefaultTransport}, lastProbe: time.Now()}
}

func TestCacheLifecycleSharingAndInvalidation(t *testing.T) {
	c := NewCache()
	a, b := cacheSetting("a", "shared"), cacheSetting("b", "shared")
	c.Track(a)
	c.Track(b)
	ref := Reference(a)
	epoch, ok := c.Epoch(a)
	if !ok {
		t.Fatal("untracked setting")
	}
	endpoint := cachedEndpoint()
	if !c.Publish(a, epoch, "secret-uid", "1", endpoint) || !c.Publish(b, epoch, "secret-uid", "1", endpoint) {
		t.Fatal("failed publication")
	}
	if !c.MayRoute(schema.GroupVersionKind{Group: "database.example", Version: "v1", Kind: "databases"}) || c.MayRoute(schema.GroupVersionKind{Version: "v1", Kind: "nodes"}) {
		t.Fatal("incorrect route index")
	}
	if c.Connection(ref, "secret-uid", "1") != endpoint || c.Connection(ref, "other-uid", "1") != nil || c.Connection(ref, "secret-uid", "2") != nil {
		t.Fatal("connection version isolation failed")
	}
	changed := a.DeepCopy()
	changed.Generation++
	c.Track(changed)
	if _, err := c.Lookup(a); err == nil {
		t.Fatal("stale generation allowed")
	}
	if c.Connection(ref, "secret-uid", "1") != endpoint {
		t.Fatal("policy update rebuilt shared credentials")
	}
	if got, err := c.Lookup(b); err != nil || got != endpoint {
		t.Fatalf("another setting lost its connection: %v", err)
	}
	if c.Publish(a, epoch, "secret-uid", "1", endpoint) {
		t.Fatal("stale setting republished")
	}
	if !c.Publish(changed, epoch, "secret-uid", "1", endpoint) {
		t.Fatal("new generation not published")
	}
	c.InvalidateSecret(ref.ObjectKey())
	for _, setting := range []*v1beta1.GlobalProxySettings{changed, b} {
		if _, err := c.Lookup(setting); err == nil {
			t.Fatal("old credentials survived invalidation")
		}
	}
	if c.Publish(changed, epoch, "secret-uid", "1", endpoint) {
		t.Fatal("in-flight old credentials republished")
	}
	newEpoch, _ := c.Epoch(changed)
	replacement := cachedEndpoint()
	if !c.Publish(changed, newEpoch, "new-uid", "2", replacement) {
		t.Fatal("replacement rejected")
	}
	c.NotReady(changed)
	if _, err := c.Lookup(changed); err == nil {
		t.Fatal("not-ready setting allowed")
	}
	c.Remove("a")
	c.Remove("b")
	if len(c.policies)+len(c.connections)+len(c.references)+len(c.secrets)+len(c.epochs)+len(c.routes)+len(c.groupRoutes) != 0 {
		t.Fatal("cache retained deleted relationships")
	}
	c.InvalidateSecret(types.NamespacedName{Namespace: "other", Name: "unrelated"})
	if len(c.epochs) != 0 {
		t.Fatal("unreferenced Secret grew cache")
	}
}

func TestCacheConcurrentReadsAndRevocation(t *testing.T) {
	c := NewCache()
	setting := cacheSetting("a", "secret")
	c.Track(setting)
	epoch, _ := c.Epoch(setting)
	if !c.Publish(setting, epoch, "uid", "1", cachedEndpoint()) {
		t.Fatal("publication failed")
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 100 {
				_, _ = c.Lookup(setting)
				_ = c.MayRoute(schema.GroupVersionKind{Group: "database.example", Kind: "databases"})
			}
		})
	}
	c.InvalidateSecret(Reference(setting).ObjectKey())
	wg.Wait()
	if _, err := c.Lookup(setting); err == nil {
		t.Fatal("revoked credentials remained available")
	}
	if c.Publish(setting, epoch, "uid", "1", cachedEndpoint()) {
		t.Fatal("concurrent old computation repopulated cache")
	}
}

func TestCacheWildcardAndInitialization(t *testing.T) {
	c := NewCache()
	c.SetSyncCheck(func() bool { return false })
	if !c.MayRoute(schema.GroupVersionKind{Version: "v1", Kind: "nodes"}) {
		t.Fatal("initialization bypassed routing")
	}
	c.SetSyncCheck(func() bool { return true })
	s := cacheSetting("a", "secret")
	s.Spec.Rules[0].ClusterResources[0].Resources = []string{"*"}
	c.Track(s)
	if c.MayRoute(schema.GroupVersionKind{Version: "v1", Kind: "nodes"}) || !c.MayRoute(schema.GroupVersionKind{Group: "database.example", Kind: "anything"}) {
		t.Fatal("wildcard scope escaped API group")
	}
	s = s.DeepCopy()
	s.Generation++
	s.Spec.Cluster = nil
	c.Track(s)
	if c.HasDestinations() {
		t.Fatal("local setting retained outbound routes")
	}
}

func TestCacheSecretReferencesAndStaleDelete(t *testing.T) {
	c := NewCache()
	old := cacheSetting("a", "secret")
	c.Track(old)
	key := Reference(old).ObjectKey()
	if !c.ReferencesSecret(key) || c.ReferencesSecret(types.NamespacedName{Namespace: "other", Name: key.Name}) {
		t.Fatal("Secret references lost namespace isolation")
	}
	replacement := old.DeepCopy()
	replacement.UID = "replacement"
	c.Track(replacement)
	c.Forget(old.Name, old.UID)
	if _, ok := c.Epoch(replacement); !ok {
		t.Fatal("stale delete removed replacement policy")
	}
	c.Forget(replacement.Name, replacement.UID)
	if c.ReferencesSecret(key) || c.HasDestinations() {
		t.Fatal("last deletion retained policy or Secret references")
	}
	c.InvalidateSecret(key)
	if len(c.epochs) != 0 {
		t.Fatal("unreferenced Secret retained invalidation state")
	}
}
