//go:build e2e

// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e_test

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	capsulerbac "github.com/projectcapsule/capsule/pkg/api/rbac"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule-proxy/api/v1beta1"
)

var _ = Describe("Legacy node operation authorization", Ordered, ContinueOnFailure, Label("legacy-nodes"), func() {
	ctx := context.Background()
	var f *accessFixture
	var selected, excluded string
	var setting *v1beta1.ProxySetting
	resources := []schema.GroupVersionResource{
		{Version: "v1", Resource: "nodes"},
		{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "nodes"},
	}
	listNames := func(subject string, resource schema.GroupVersionResource, opts metav1.ListOptions) ([]string, error) {
		list, err := f.subjects[subject].client.Resource(resource).List(ctx, opts)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(list.Items))
		for _, item := range list.Items {
			names = append(names, item.GetName())
		}
		return names, nil
	}
	BeforeAll(func() {
		f = newAccessFixture()
		f.addTenant("a", capsulerbac.OwnerListSpec{
			f.owner(capsulerbac.UserOwner, f.subjects["owner"].username, "admin"),
			f.owner(capsulerbac.UserOwner, f.subjects["coowner"].username, "admin"),
		}, "a")
		// The shared owner has no node operation on B. Its unrestricted node
		// selector must not expand the selection granted through tenant A.
		f.addTenant("b", capsulerbac.OwnerListSpec{
			f.owner(capsulerbac.UserOwner, f.subjects["owner"].username, "admin"),
			f.owner(capsulerbac.UserOwner, f.subjects["other"].username, "admin"),
		}, "b")
		nodes := &corev1.NodeList{}
		Expect(k8sClient.List(ctx, nodes)).To(Succeed())
		Expect(len(nodes.Items)).To(BeNumerically(">=", 2), "legacy node isolation requires two real nodes with metrics")
		selected, excluded = nodes.Items[0].Name, nodes.Items[1].Name
		Expect(nodes.Items[0].Labels[corev1.LabelHostname]).To(Equal(selected))
		Expect(nodes.Items[1].Labels[corev1.LabelHostname]).To(Equal(excluded))
		current := &capsulev1beta2.Tenant{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(f.tenants["a"]), current)).To(Succeed())
		current.Spec.NodeSelector = map[string]string{corev1.LabelHostname: selected}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		setting = &v1beta1.ProxySetting{ObjectMeta: metav1.ObjectMeta{Name: "node-access", Namespace: f.namespaces["a"]}}
		for _, subject := range []struct {
			kind capsulerbac.OwnerKind
			name string
		}{
			{capsulerbac.UserOwner, f.subjects["owner"].username},
			{capsulerbac.GroupOwner, f.id + "-team"},
			{capsulerbac.ServiceAccountOwner, f.subjects["serviceaccount"].username},
		} {
			setting.Spec.Subjects = append(setting.Spec.Subjects, v1beta1.OwnerSpec{Kind: subject.kind, Name: subject.name,
				ProxyOperations: []capsulerbac.ProxySettings{{Kind: capsulerbac.NodesProxy, Operations: []capsulerbac.ProxyOperation{capsulerbac.ListOperation}}},
			})
		}
		f.create(setting)
		f.proxyConfig = globalAccessProxy(f, false, "--feature-gates=ProxyClusterScoped=false")
		for key, identity := range f.subjects {
			f.addSubject(key, identity.username, identity.groups...)
		}
		admin, err := dynamic.NewForConfig(cfg)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			list, err := admin.Resource(resources[1]).List(ctx, metav1.ListOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			names := []string{}
			for _, item := range list.Items {
				names = append(names, item.GetName())
			}
			g.Expect(names).To(ContainElements(selected, excluded))
		}, accessTimeout, defaultPollInterval).Should(Succeed(), "metrics must be ready before proxy assertions")
	})

	It("limits node and metric LIST/GET to grants for the matching tenant and subject", func() {
		for _, resource := range resources {
			for _, subject := range []string{"owner", "group", "serviceaccount"} {
				Eventually(func() ([]string, error) { return listNames(subject, resource, metav1.ListOptions{}) }, accessTimeout, defaultPollInterval).Should(ConsistOf(selected))
				obj, err := f.subjects[subject].client.Resource(resource).Get(ctx, selected, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(obj.GetName()).To(Equal(selected))
				_, err = f.subjects[subject].client.Resource(resource).Get(ctx, excluded, metav1.GetOptions{})
				Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%s/%s leaked excluded node: %v", subject, resource, err)
			}
			// An authorized empty result must remain a native, successful list.
			names, err := listNames("owner", resource, metav1.ListOptions{LabelSelector: corev1.LabelHostname + "=" + excluded})
			Expect(err).NotTo(HaveOccurred())
			Expect(names).To(BeEmpty())
			for _, subject := range []string{"coowner", "other", "outsider", "group-name-user", "wrong-serviceaccount"} {
				_, err := listNames(subject, resource, metav1.ListOptions{})
				Expect(apierrors.IsBadRequest(err)).To(BeTrue(), "%s/%s must require node LIST permission: %v", subject, resource, err)
				Expect(err.Error()).To(ContainSubstring("not allowed"))
				_, err = f.subjects[subject].client.Resource(resource).Get(ctx, selected, metav1.GetOptions{})
				Expect(apierrors.IsNotFound(err)).To(BeTrue(), "%s/%s must hide named nodes: %v", subject, resource, err)
			}
		}
	})

	It("does not turn a LIST grant into permission to mutate nodes", func() {
		key := "e2e.proxy.projectcapsule.dev/" + f.id
		patch := []byte(fmt.Sprintf(`{"metadata":{"labels":{%q:"denied"}}}`, key))
		_, err := f.subjects["owner"].client.Resource(resources[0]).Patch(ctx, selected, types.MergePatchType, patch, metav1.PatchOptions{})
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "mutation must use native RBAC without an Update grant: %v", err)
		node := &corev1.Node{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: selected}, node)).To(Succeed())
		Expect(node.Labels).NotTo(HaveKey(key))
	})

	It("records direct and proxied named-read latency for equivalent access", func() {
		identity := f.subjects["owner"]
		role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: f.id + "-node-reader"}, Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{"", "metrics.k8s.io"}, Resources: []string{"nodes"}, ResourceNames: []string{selected}, Verbs: []string{"get"},
		}}}
		f.create(role)
		f.create(&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role.Name},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
			Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: identity.username}},
		})
		directConfig, proxyConfig := rest.CopyConfig(cfg), rest.CopyConfig(f.proxyConfig)
		for _, config := range []*rest.Config{directConfig, proxyConfig} {
			config.Impersonate = rest.ImpersonationConfig{UserName: identity.username, Groups: identity.groups}
			config.QPS, config.Burst, config.Timeout = 100, 200, 10*time.Second
		}
		direct, err := dynamic.NewForConfig(directConfig)
		Expect(err).NotTo(HaveOccurred())
		proxied, err := dynamic.NewForConfig(proxyConfig)
		Expect(err).NotTo(HaveOccurred())
		for _, resource := range resources {
			Eventually(func() error { _, err := direct.Resource(resource).Get(ctx, selected, metav1.GetOptions{}); return err }, accessTimeout, defaultPollInterval).Should(Succeed())
			// Warm both transports; the proxy includes authentication, tenant
			// lookup, node selection, and pod port-forward transport overhead.
			_, err := proxied.Resource(resource).Get(ctx, selected, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			const samples = 20
			var directTime, proxyTime time.Duration
			for range samples {
				for _, target := range []struct {
					client  dynamic.Interface
					elapsed *time.Duration
				}{{direct, &directTime}, {proxied, &proxyTime}} {
					start := time.Now()
					obj, err := target.client.Resource(resource).Get(ctx, selected, metav1.GetOptions{})
					*target.elapsed += time.Since(start)
					Expect(err).NotTo(HaveOccurred())
					Expect(obj.GetName()).To(Equal(selected))
				}
			}
			fmt.Fprintf(GinkgoWriter, "legacy node GET %s: samples=%d tenants=2 direct=%s (%.1f req/s) proxy=%s (%.1f req/s); proxy includes pod port-forward\n", resource, samples, directTime/samples, samples/directTime.Seconds(), proxyTime/samples, samples/proxyTime.Seconds())
		}
	})

	It("revokes node and metric access when the configured operation is removed", func() {
		current := &v1beta1.ProxySetting{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(setting), current)).To(Succeed())
		for i := range current.Spec.Subjects {
			current.Spec.Subjects[i].ProxyOperations = nil
		}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		for _, resource := range resources {
			Eventually(func(g Gomega) {
				_, err := listNames("owner", resource, metav1.ListOptions{})
				g.Expect(apierrors.IsBadRequest(err)).To(BeTrue(), "revoked LIST: %v", err)
				_, err = f.subjects["owner"].client.Resource(resource).Get(ctx, selected, metav1.GetOptions{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "revoked GET: %v", err)
			}, accessTimeout, defaultPollInterval).Should(Succeed())
		}
	})
})
