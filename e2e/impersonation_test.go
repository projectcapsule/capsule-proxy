//go:build e2e

// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e_test

import (
	"context"
	"fmt"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	capsulev1beta2 "github.com/projectcapsule/capsule/api/v1beta2"
	capsulerbac "github.com/projectcapsule/capsule/pkg/api/rbac"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type impersonationHeaderTransport struct {
	http.RoundTripper
	headers http.Header
}

func (t impersonationHeaderTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for key, values := range t.headers {
		for _, value := range values {
			r.Header.Add(key, value)
		}
	}
	return t.RoundTripper.RoundTrip(r)
}

var _ = Describe("Impersonation header forwarding", Serial, Label("impersonation"), func() {
	DescribeTable("forwards only the resolved caller across tenant boundaries", func(mode string) {
		ctx := context.Background()
		f := newAccessFixture()
		f.addTenant("a", capsulerbac.OwnerListSpec{f.owner(capsulerbac.UserOwner, f.subjects["owner"].username, "admin")}, "a")
		f.addTenant("b", capsulerbac.OwnerListSpec{f.owner(capsulerbac.UserOwner, f.subjects["other"].username, "admin")}, "b")
		const account = "header-reader"
		username := "system:serviceaccount:" + f.namespaces["a"] + ":" + account
		f.create(&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: account, Namespace: f.namespaces["a"]}})
		Eventually(func() error {
			current := &capsulev1beta2.Tenant{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(f.tenants["a"]), current); err != nil {
				return err
			}
			current.Spec.Owners = append(current.Spec.Owners, f.owner(capsulerbac.ServiceAccountOwner, username, "admin"))
			return k8sClient.Update(ctx, current)
		}, accessTimeout, defaultPollInterval).Should(Succeed())
		for _, key := range []string{"a", "b"} {
			f.create(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "tenant-data", Namespace: f.namespaces[key], Labels: map[string]string{accessRunLabel: f.id}}, StringData: map[string]string{"tenant": key}})
		}
		group := f.id + "-allowed"
		role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: f.id + "-impersonation"}, Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"groups"}, ResourceNames: []string{group}, Verbs: []string{"impersonate"}},
			{APIGroups: []string{authenticationv1.GroupName}, Resources: []string{"selfsubjectreviews"}, Verbs: []string{"create"}},
		}}
		f.create(role)
		f.create(&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role.Name}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name}, Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: f.namespaces["a"], Name: account}}})
		admin, err := kubernetes.NewForConfig(cfg)
		Expect(err).NotTo(HaveOccurred())
		token, err := admin.CoreV1().ServiceAccounts(f.namespaces["a"]).CreateToken(ctx, account, &authenticationv1.TokenRequest{}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		endpoint := f.proxyConfig
		if mode != "default" {
			args := []string{"--require-capsule-user=true"}
			if mode == "ignored" {
				args = append(args, "--ignored-impersonation-group=^system:masters$")
			} else {
				args = append(args, "--impersonation-group-regexp=^"+group+"$")
			}
			if mode == "skip-review" {
				args = append(args, "--feature-gates=ProxyClusterScoped=true,SkipImpersonationReview=true")
			}
			endpoint = globalAccessProxy(f, false, args...)
		}
		tokenClient := func(base *rest.Config, headers http.Header) *kubernetes.Clientset {
			// Authenticate as the real caller: no administrator certificates or
			// administrator impersonation credentials accompany this token.
			c := &rest.Config{Host: base.Host, BearerToken: token.Status.Token, QPS: -1, Timeout: 10 * time.Second, TLSClientConfig: rest.TLSClientConfig{CAFile: base.CAFile, CAData: base.CAData, ServerName: base.ServerName}}
			c.WrapTransport = func(rt http.RoundTripper) http.RoundTripper {
				return impersonationHeaderTransport{RoundTripper: rt, headers: headers}
			}
			cl, err := kubernetes.NewForConfig(c)
			Expect(err).NotTo(HaveOccurred())
			return cl
		}
		direct, proxy := tokenClient(cfg, nil), tokenClient(endpoint, nil)
		for _, cl := range []*kubernetes.Clientset{direct, proxy} {
			Eventually(func(g Gomega) {
				secret, err := cl.CoreV1().Secrets(f.namespaces["a"]).Get(ctx, "tenant-data", metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(secret.Data["tenant"]).To(Equal([]byte("a")))
			}, accessTimeout, defaultPollInterval).Should(Succeed())
			_, err := cl.CoreV1().Secrets(f.namespaces["b"]).Get(ctx, "tenant-data", metav1.GetOptions{})
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "the real caller must not read tenant B: %v", err)
		}
		filtered := tokenClient(endpoint, http.Header{"Impersonate-Group": {group, "system:masters"}})
		if mode == "default" {
			_, err := filtered.CoreV1().Secrets(f.namespaces["a"]).Get(ctx, "tenant-data", metav1.GetOptions{})
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "unfiltered impersonation must still require a review: %v", err)
		} else {
			secret, err := filtered.CoreV1().Secrets(f.namespaces["a"]).Get(ctx, "tenant-data", metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(secret.Data["tenant"]).To(Equal([]byte("a")))
			_, err = filtered.CoreV1().Secrets(f.namespaces["b"]).Get(ctx, "tenant-data", metav1.GetOptions{})
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "excluded groups must not grant tenant B access: %v", err)
			identity, err := filtered.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(identity.Status.UserInfo.Username).To(Equal(username))
			Expect(identity.Status.UserInfo.Groups).To(ContainElement(group))
			Expect(identity.Status.UserInfo.Groups).NotTo(ContainElement("system:masters"))
		}
		attributes := tokenClient(endpoint, http.Header{"Impersonate-Uid": {"forged-uid"}, "Impersonate-Extra-Scopes": {"tenant-b-admin"}})
		identity, err := attributes.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(identity.Status.UserInfo.Username).To(Equal(username))
		Expect(identity.Status.UserInfo.UID).To(BeEmpty())
		Expect(identity.Status.UserInfo.Extra).NotTo(HaveKey("scopes"))
		_, err = attributes.CoreV1().Secrets(f.namespaces["b"]).Get(ctx, "tenant-data", metav1.GetOptions{})
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "unresolved attributes must not change tenant access: %v", err)
		list, err := attributes.CoreV1().Secrets("").List(ctx, f.listOptions())
		Expect(err).NotTo(HaveOccurred())
		Expect(list.Items).To(HaveLen(1), "filtered forwarding must retain tenant isolation")
		Expect(list.Items[0].Namespace).To(Equal(f.namespaces["a"]))
		for i, cl := range []*kubernetes.Clientset{direct, proxy} {
			const requests = 10
			start := time.Now()
			for range requests {
				_, err := cl.CoreV1().Secrets(f.namespaces["a"]).Get(ctx, "tenant-data", metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
			}
			elapsed := time.Since(start)
			fmt.Fprintf(GinkgoWriter, "impersonation forwarding mode=%s proxy=%t requests=%d mean=%s throughput=%.1f/s (clone transport includes port-forwarding)\n", mode, i == 1, requests, elapsed/requests, float64(requests)/elapsed.Seconds())
		}
	},
		Entry("default review checks", "default"),
		Entry("group regexp", "regexp"),
		Entry("ignored group", "ignored"),
		Entry("skipped reviews still apply group filters", "skip-review"),
	)
})
