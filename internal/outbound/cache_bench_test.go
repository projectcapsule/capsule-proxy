// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package outbound

import (
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
)

func BenchmarkOutboundCache(b *testing.B) {
	for _, count := range []int{1, 1000} {
		for _, parallel := range []bool{false, true} {
			b.Run(fmt.Sprintf("settings=%d/parallel=%t", count, parallel), func(b *testing.B) {
				c := NewCache()
				setting := cacheSetting("selected", "credentials")
				c.Track(setting)
				epoch, _ := c.Epoch(setting)
				endpoint := cachedEndpoint()
				if !c.Publish(setting, epoch, "uid", "1", endpoint) {
					b.Fatal("publication failed")
				}
				for i := 1; i < count; i++ {
					other := cacheSetting(fmt.Sprintf("other-%d", i), "credentials")
					other.Spec.Rules[0].ClusterResources[0].APIGroups = []string{fmt.Sprintf("unrelated-%d.example", i)}
					c.Track(other)
				}
				query := schema.GroupVersionKind{Group: "database.example", Version: "v1", Kind: "databases"}
				run := func() {
					if !c.MayRoute(query) {
						b.Fatal("route missing")
					}
					got, err := c.Lookup(setting)
					if err != nil || got != endpoint {
						b.Fatalf("invalid lookup: %v", err)
					}
				}
				b.ReportAllocs()
				b.ResetTimer()
				if parallel {
					b.RunParallel(func(pb *testing.PB) {
						for pb.Next() {
							run()
						}
					})
				} else {
					for range b.N {
						run()
					}
				}
			})
		}
	}
	b.Run("cold", func(b *testing.B) {
		setting := cacheSetting("selected", "credentials")
		endpoint := cachedEndpoint()
		b.ReportAllocs()
		for range b.N {
			c := NewCache()
			c.Track(setting)
			epoch, _ := c.Epoch(setting)
			if c.Connection(Reference(setting), "uid", "1") != nil || !c.Publish(setting, epoch, "uid", "1", endpoint) {
				b.Fatal("cold publication failed")
			}
		}
	})
	b.Run("invalidated", func(b *testing.B) {
		c := NewCache()
		setting := cacheSetting("selected", "credentials")
		c.Track(setting)
		endpoint := cachedEndpoint()
		ref := Reference(setting)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			epoch, _ := c.Epoch(setting)
			if !c.Publish(setting, epoch, "uid", "1", endpoint) {
				b.Fatal("publication failed")
			}
			c.InvalidateSecret(ref.ObjectKey())
			if _, err := c.Lookup(setting); err == nil {
				b.Fatal("revocation failed")
			}
		}
	})
}
