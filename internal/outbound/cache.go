// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

// Package outbound owns reusable connections to GlobalProxySettings destinations.
package outbound

import (
	"errors"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/projectcapsule/capsule-proxy/api/v1beta1"
)

type SecretReference struct{ Namespace, Name, Key string }

func Reference(setting *v1beta1.GlobalProxySettings) SecretReference {
	if setting.Spec.Cluster == nil {
		return SecretReference{}
	}

	r := setting.Spec.Cluster.Kubeconfig
	if r.SecretKey == "" {
		r.SecretKey = "kubeconfig"
	}

	return SecretReference{r.SecretNamespace, r.SecretName, r.SecretKey}
}

func (r SecretReference) ObjectKey() types.NamespacedName {
	return types.NamespacedName{Namespace: r.Namespace, Name: r.Name}
}

type policy struct {
	uid        types.UID
	generation int64
	ref        SecretReference
	keys       []schema.GroupVersionResource
	groups     []schema.GroupVersion
	wildcard   bool
	ready      bool
}

type connection struct {
	endpoint *Endpoint
	epoch    uint64
	uid      types.UID
	version  string
}

// Cache publishes immutable endpoints. Locks never cover network or Kubernetes I/O.
// Each destination Secret/key shares one transport across its referring settings.
type Cache struct {
	mu          sync.RWMutex
	policies    map[string]policy
	connections map[SecretReference]connection
	references  map[SecretReference]int
	secrets     map[types.NamespacedName]map[SecretReference]struct{}
	epochs      map[types.NamespacedName]uint64
	routes      map[schema.GroupVersionResource]int
	groupRoutes map[schema.GroupVersion]int
	wildcards   int
	synced      func() bool
}

func NewCache() *Cache {
	return &Cache{policies: map[string]policy{}, connections: map[SecretReference]connection{}, references: map[SecretReference]int{}, secrets: map[types.NamespacedName]map[SecretReference]struct{}{}, epochs: map[types.NamespacedName]uint64{}, routes: map[schema.GroupVersionResource]int{}, groupRoutes: map[schema.GroupVersion]int{}}
}

func (c *Cache) SetSyncCheck(check func() bool) { c.mu.Lock(); defer c.mu.Unlock(); c.synced = check }

func (c *Cache) Synced() bool {
	c.mu.RLock()
	check := c.synced
	c.mu.RUnlock()

	return check == nil || check()
}

// Track is called by the settings informer before requests can use a changed policy.
func (c *Cache) Track(setting *v1beta1.GlobalProxySettings) {
	c.mu.Lock()

	var retired *Endpoint

	defer func() {
		c.mu.Unlock()

		if retired != nil {
			retired.CloseIdleConnections()
		}
	}()

	old, found := c.policies[setting.Name]
	if found && old.uid == setting.UID && old.generation > setting.Generation {
		return
	}

	if found && old.uid == setting.UID && old.generation == setting.Generation {
		return
	}

	keep := found && setting.Spec.Cluster != nil && old.ref == Reference(setting)
	if found {
		retired = c.removeLocked(setting.Name, old, keep)
	}

	if setting.Spec.Cluster == nil {
		return
	}

	p := policy{uid: setting.UID, generation: setting.Generation, ref: Reference(setting)}
	keys := map[schema.GroupVersionResource]struct{}{}
	groupKeys := map[schema.GroupVersion]struct{}{}

	for _, rule := range setting.Spec.Rules {
		for _, resource := range rule.ClusterResources {
			for _, group := range resource.APIGroups {
				for _, name := range resource.Resources {
					if strings.Contains(group, "*") {
						p.wildcard = true

						continue
					}

					groupName, version, _ := strings.Cut(group, "/")
					if name == "*" {
						groupKeys[schema.GroupVersion{Group: groupName, Version: version}] = struct{}{}

						continue
					}

					resource, _, _ := strings.Cut(name, "/")
					key := schema.GroupVersionResource{Group: groupName, Version: version, Resource: resource}
					keys[key] = struct{}{}
				}
			}
		}
	}

	for key := range keys {
		p.keys = append(p.keys, key)
		c.routes[key]++
	}

	for key := range groupKeys {
		p.groups = append(p.groups, key)
		c.groupRoutes[key]++
	}

	if p.wildcard {
		c.wildcards++
	}

	if !keep {
		c.references[p.ref]++
	}

	if c.secrets[p.ref.ObjectKey()] == nil {
		c.secrets[p.ref.ObjectKey()] = map[SecretReference]struct{}{}
	}

	c.secrets[p.ref.ObjectKey()][p.ref] = struct{}{}
	c.policies[setting.Name] = p
}

func (c *Cache) Remove(name string) {
	c.mu.Lock()

	var retired *Endpoint

	defer func() {
		c.mu.Unlock()

		if retired != nil {
			retired.CloseIdleConnections()
		}
	}()

	if p, ok := c.policies[name]; ok {
		retired = c.removeLocked(name, p, false)
	}
}

// Forget ignores a delayed delete event for an older object with the same name.
func (c *Cache) Forget(name string, uid types.UID) {
	c.mu.Lock()

	var retired *Endpoint

	defer func() {
		c.mu.Unlock()

		if retired != nil {
			retired.CloseIdleConnections()
		}
	}()

	if p, ok := c.policies[name]; ok && p.uid == uid {
		retired = c.removeLocked(name, p, false)
	}
}

// MayRoute makes the unaffected local request path independent of settings count.
func (c *Cache) MayRoute(gvk schema.GroupVersionKind) bool {
	if !c.Synced() {
		return true
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	resource, _, _ := strings.Cut(gvk.Kind, "/")

	return c.wildcards > 0 || c.routes[schema.GroupVersionResource{Group: gvk.Group, Resource: resource}] > 0 || c.routes[schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version, Resource: resource}] > 0 || c.groupRoutes[schema.GroupVersion{Group: gvk.Group}] > 0 || c.groupRoutes[schema.GroupVersion{Group: gvk.Group, Version: gvk.Version}] > 0
}

func (c *Cache) HasDestinations() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return len(c.policies) > 0
}

func (c *Cache) ReferencesSecret(key types.NamespacedName) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return len(c.secrets[key]) > 0
}

// InvalidateSecret prevents work started before a Secret event from republishing
// an obsolete endpoint. Unreferenced Secret events retain no cache entries.
func (c *Cache) InvalidateSecret(key types.NamespacedName) {
	c.mu.Lock()

	var retired []*Endpoint

	defer func() {
		c.mu.Unlock()

		for _, endpoint := range retired {
			endpoint.CloseIdleConnections()
		}
	}()

	for ref := range c.secrets[key] {
		if entry, ok := c.connections[ref]; ok {
			retired = append(retired, entry.endpoint)

			delete(c.connections, ref)
		}
	}

	if len(c.secrets[key]) > 0 {
		c.epochs[key]++
	}
}

func (c *Cache) Epoch(setting *v1beta1.GlobalProxySettings) (uint64, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	p, ok := c.policies[setting.Name]

	return c.epochs[Reference(setting).ObjectKey()], ok && p.uid == setting.UID && p.generation == setting.Generation
}

func (c *Cache) Connection(ref SecretReference, uid types.UID, version string) *Endpoint {
	c.mu.RLock()
	defer c.mu.RUnlock()

	e, ok := c.connections[ref]
	if !ok || e.epoch != c.epochs[ref.ObjectKey()] || e.uid != uid || e.version != version {
		return nil
	}

	return e.endpoint
}

func (c *Cache) Publish(setting *v1beta1.GlobalProxySettings, epoch uint64, uid types.UID, version string, endpoint *Endpoint) bool {
	c.mu.Lock()

	var retired *Endpoint

	defer func() {
		c.mu.Unlock()

		if retired != nil {
			retired.CloseIdleConnections()
		}
	}()

	p, ok := c.policies[setting.Name]
	if !ok || p.uid != setting.UID || p.generation != setting.Generation || c.epochs[p.ref.ObjectKey()] != epoch {
		return false
	}

	if old, ok := c.connections[p.ref]; ok && old.endpoint != endpoint {
		retired = old.endpoint
	}

	c.connections[p.ref] = connection{endpoint: endpoint, epoch: epoch, uid: uid, version: version}
	p.ready = true
	c.policies[setting.Name] = p

	return true
}

func (c *Cache) NotReady(setting *v1beta1.GlobalProxySettings) {
	c.mu.Lock()
	defer c.mu.Unlock()

	p, ok := c.policies[setting.Name]
	if ok && p.uid == setting.UID && p.generation == setting.Generation {
		p.ready = false
		c.policies[setting.Name] = p
	}
}

func (c *Cache) Lookup(setting *v1beta1.GlobalProxySettings) (*Endpoint, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	p, ok := c.policies[setting.Name]
	if !ok || p.uid != setting.UID || p.generation != setting.Generation || !p.ready {
		return nil, errors.New("outbound cluster is not ready")
	}

	e, ok := c.connections[p.ref]
	if !ok || e.epoch != c.epochs[p.ref.ObjectKey()] {
		return nil, errors.New("outbound cluster credentials are being reconciled")
	}

	if !e.endpoint.Ready() {
		return nil, errors.New("outbound cluster connection is not ready")
	}

	return e.endpoint, nil
}

func (c *Cache) removeLocked(name string, p policy, keep bool) *Endpoint {
	delete(c.policies, name)

	for _, key := range p.keys {
		c.routes[key]--
		if c.routes[key] == 0 {
			delete(c.routes, key)
		}
	}

	for _, key := range p.groups {
		c.groupRoutes[key]--
		if c.groupRoutes[key] == 0 {
			delete(c.groupRoutes, key)
		}
	}

	if p.wildcard {
		c.wildcards--
	}

	if keep {
		return nil
	}

	var retired *Endpoint

	c.references[p.ref]--
	if c.references[p.ref] == 0 {
		delete(c.references, p.ref)

		if entry, ok := c.connections[p.ref]; ok {
			retired = entry.endpoint

			delete(c.connections, p.ref)
		}

		delete(c.secrets[p.ref.ObjectKey()], p.ref)

		if len(c.secrets[p.ref.ObjectKey()]) == 0 {
			delete(c.secrets, p.ref.ObjectKey())
			delete(c.epochs, p.ref.ObjectKey())
		}
	}

	return retired
}
