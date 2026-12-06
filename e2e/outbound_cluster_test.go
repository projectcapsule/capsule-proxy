//go:build e2e

// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package e2e_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	capmeta "github.com/projectcapsule/capsule/pkg/api/meta"
	capsulerbac "github.com/projectcapsule/capsule/pkg/api/rbac"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule-proxy/api/v1beta1"
)

var _ = Describe("Outbound cluster routing", Ordered, ContinueOnFailure, Serial, Label("outbound"), func() {
	ctx := context.Background()
	var f *accessFixture
	var destinationConfig *rest.Config
	var source, destination dynamic.Interface
	var nativeDestination *kubernetes.Clientset
	var setting, bobSetting *v1beta1.GlobalProxySettings
	var secret *corev1.Secret
	var originalKubeconfig []byte
	var databases, reports schema.GroupVersionResource
	var alice, bob, outsider dynamic.Interface
	var sharedName, bobName string

	actorConfig := func(base *rest.Config, subject string, extraGroups ...string) *rest.Config {
		c := rest.CopyConfig(base)
		identity := f.subjects[subject]
		c.Impersonate = rest.ImpersonationConfig{UserName: identity.username, Groups: append(append([]string{}, identity.groups...), extraGroups...)}
		c.QPS = -1
		c.Timeout = 15 * time.Second
		return c
	}
	newDatabase := func(name, origin string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": databases.Group + "/v1", "kind": "Database", "metadata": map[string]any{"name": name}, "spec": map[string]any{"origin": origin, "size": int64(1)}}}
	}
	waitReady := func(name string, status metav1.ConditionStatus, reason string) {
		Eventually(func(g Gomega) {
			current := &v1beta1.GlobalProxySettings{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, current)).To(Succeed())
			condition := current.Status.Conditions.GetConditionByType(capmeta.ReadyCondition)
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(status))
			g.Expect(condition.ObservedGeneration).To(Equal(current.Generation))
			g.Expect(current.Status.ObservedGeneration).To(Equal(current.Generation))
			if reason != "" {
				g.Expect(condition.Reason).To(Equal(reason))
			}
		}, 90*time.Second, defaultPollInterval).Should(Succeed())
	}
	metricsText := func() (string, error) {
		pods := &corev1.PodList{}
		if err := k8sClient.List(ctx, pods, client.MatchingLabels{"app.kubernetes.io/name": "capsule-proxy"}); err != nil {
			return "", err
		}
		admin, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			return "", err
		}
		var result strings.Builder
		for _, pod := range pods.Items {
			if pod.DeletionTimestamp != nil {
				continue
			}
			body, err := admin.CoreV1().Pods(pod.Namespace).ProxyGet("http", pod.Name, "8080", "/metrics", nil).DoRaw(ctx)
			if err != nil {
				return "", err
			}
			result.Write(body)
		}
		return result.String(), nil
	}
	metricLine := func(name string, status metav1.ConditionStatus) string {
		return fmt.Sprintf("capsule_proxy_globalproxysettings_condition{condition=\"Ready\",name=\"%s\",status=\"%s\"} 1", name, status)
	}
	restoreSecret := func() {
		Eventually(func() error {
			current := &corev1.Secret{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), current); err != nil {
				if apierrors.IsNotFound(err) {
					replacement := secret.DeepCopy()
					replacement.ResourceVersion = ""
					replacement.UID = ""
					replacement.Data = map[string][]byte{"kubeconfig": originalKubeconfig}
					return k8sClient.Create(ctx, replacement)
				}
				return err
			}
			current.Data["kubeconfig"] = originalKubeconfig
			return k8sClient.Update(ctx, current)
		}, accessTimeout, defaultPollInterval).Should(Succeed())
		waitReady(setting.Name, metav1.ConditionTrue, "")
	}

	BeforeAll(func() {
		Expect(os.Getenv("E2E_OUTBOUND_KUBECONFIG")).NotTo(BeEmpty(), "run task e2e with an outbound spec/label filter, or provide both outbound kubeconfigs")
		Expect(os.Getenv("E2E_OUTBOUND_PROXY_KUBECONFIG")).NotTo(BeEmpty())
		var err error
		destinationConfig, err = clientcmd.BuildConfigFromFlags("", os.Getenv("E2E_OUTBOUND_KUBECONFIG"))
		Expect(err).NotTo(HaveOccurred())
		destination, err = dynamic.NewForConfig(destinationConfig)
		Expect(err).NotTo(HaveOccurred())
		source, err = dynamic.NewForConfig(cfg)
		Expect(err).NotTo(HaveOccurred())
		nativeDestination, err = kubernetes.NewForConfig(destinationConfig)
		Expect(err).NotTo(HaveOccurred())
		f = newAccessFixture()
		f.addTenant("a", capsulerbac.OwnerListSpec{f.owner(capsulerbac.UserOwner, f.subjects["owner"].username, "admin")}, "a")
		f.addTenant("b", capsulerbac.OwnerListSpec{f.owner(capsulerbac.UserOwner, f.subjects["other"].username, "admin")}, "b")
		for _, key := range []string{"a", "b"} {
			f.create(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "local-access", Namespace: f.namespaces[key]}, Data: map[string]string{"tenant": key}})
		}
		databases = schema.GroupVersionResource{Group: f.id + ".example", Version: "v1", Resource: "databases"}
		reports = schema.GroupVersionResource{Group: f.id + ".remote.example", Version: "v1", Resource: "reports"}
		sharedName = f.id + "-shared"
		bobName = f.id + "-bob"
		installCRD := func(config *rest.Config, gvr schema.GroupVersionResource, kind, singular string) {
			ext, err := apiextensionsclient.NewForConfig(config)
			Expect(err).NotTo(HaveOccurred())
			crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: gvr.Resource + "." + gvr.Group}, Spec: apiextensionsv1.CustomResourceDefinitionSpec{Group: gvr.Group, Scope: apiextensionsv1.ClusterScoped, Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: gvr.Resource, Singular: singular, Kind: kind, ListKind: kind + "List"}, Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true, Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{"spec": {Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{"origin": {Type: "string"}, "size": {Type: "integer", Format: "int64"}}}}}}}}}}
			_, err = ext.ApiextensionsV1().CustomResourceDefinitions().Create(ctx, crd, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(ext.ApiextensionsV1().CustomResourceDefinitions().Delete(ctx, crd.Name, metav1.DeleteOptions{}))).To(Succeed())
			})
			Eventually(func(g Gomega) {
				current, err := ext.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, crd.Name, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred())
				established := false
				for _, condition := range current.Status.Conditions {
					if condition.Type == apiextensionsv1.Established && condition.Status == apiextensionsv1.ConditionTrue {
						established = true
					}
				}
				g.Expect(established).To(BeTrue())
			}, accessTimeout, defaultPollInterval).Should(Succeed())
		}
		installCRD(cfg, databases, "Database", "database")
		installCRD(destinationConfig, databases, "Database", "database")
		installCRD(destinationConfig, reports, "Report", "report")
		localRole := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: f.id + "-local"}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{databases.Group}, Resources: []string{"databases"}, Verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"}}}}
		f.create(localRole)
		f.create(&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: localRole.Name}, RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", APIGroup: rbacv1.GroupName, Name: localRole.Name}, Subjects: []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: f.subjects["owner"].username}, {Kind: "User", APIGroup: rbacv1.GroupName, Name: f.subjects["other"].username}, {Kind: "User", APIGroup: rbacv1.GroupName, Name: f.subjects["outsider"].username}}})
		remoteRole := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: f.id + "-alice"}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{databases.Group, reports.Group}, Resources: []string{"databases", "reports"}, Verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"}}}}
		_, err = nativeDestination.RbacV1().ClusterRoles().Create(ctx, remoteRole, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(nativeDestination.RbacV1().ClusterRoles().Delete(ctx, remoteRole.Name, metav1.DeleteOptions{}))).To(Succeed())
		})
		remoteBinding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: remoteRole.Name}, RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", APIGroup: rbacv1.GroupName, Name: remoteRole.Name}, Subjects: []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: f.subjects["owner"].username}}}
		_, err = nativeDestination.RbacV1().ClusterRoleBindings().Create(ctx, remoteBinding, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(nativeDestination.RbacV1().ClusterRoleBindings().Delete(ctx, remoteBinding.Name, metav1.DeleteOptions{}))).To(Succeed())
		})
		bobRole := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: f.id + "-bob"}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{databases.Group}, Resources: []string{"databases"}, ResourceNames: []string{bobName}, Verbs: []string{"get", "list"}}}}
		_, err = nativeDestination.RbacV1().ClusterRoles().Create(ctx, bobRole, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(nativeDestination.RbacV1().ClusterRoles().Delete(ctx, bobRole.Name, metav1.DeleteOptions{}))).To(Succeed())
		})
		_, err = nativeDestination.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: bobRole.Name}, RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", APIGroup: rbacv1.GroupName, Name: bobRole.Name}, Subjects: []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: f.subjects["other"].username}}}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(nativeDestination.RbacV1().ClusterRoleBindings().Delete(ctx, bobRole.Name, metav1.DeleteOptions{}))).To(Succeed())
		})
		_, err = source.Resource(databases).Create(ctx, newDatabase(sharedName, "local"), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = destination.Resource(databases).Create(ctx, newDatabase(sharedName, "remote"), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = destination.Resource(databases).Create(ctx, newDatabase(bobName, "remote-bob"), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		originalKubeconfig, err = os.ReadFile(os.Getenv("E2E_OUTBOUND_PROXY_KUBECONFIG"))
		Expect(err).NotTo(HaveOccurred())
		secret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "outbound", Namespace: f.namespaces["identities"]}, Data: map[string][]byte{"kubeconfig": originalKubeconfig}}
		f.create(secret)
		setting = &v1beta1.GlobalProxySettings{ObjectMeta: metav1.ObjectMeta{Name: f.id + "-outbound"}, Spec: v1beta1.GlobalProxySettingsSpec{Cluster: &v1beta1.ProxyCluster{Kubeconfig: v1beta1.KubeconfigSecretReference{SecretNamespace: secret.Namespace, SecretName: secret.Name, SecretKey: "kubeconfig"}}, Rules: []v1beta1.GlobalSubjectSpec{{Subjects: []v1beta1.GlobalSubject{{Kind: capsulerbac.UserOwner, Name: f.subjects["owner"].username}}, ClusterResources: []v1beta1.ClusterResource{{APIGroups: []string{databases.Group, reports.Group}, Resources: []string{"*"}, Operations: []v1beta1.ClusterResourceOperation{v1beta1.ClusterResourceOperationGet, v1beta1.ClusterResourceOperationList, v1beta1.ClusterResourceOperationWatch, v1beta1.ClusterResourceOperationCreate, v1beta1.ClusterResourceOperationUpdate, v1beta1.ClusterResourceOperationPatch, v1beta1.ClusterResourceOperationDelete, v1beta1.ClusterResourceOperationDeleteCollection}}}}}}}
		f.create(setting)
		bobSetting = setting.DeepCopy()
		bobSetting.Name = f.id + "-bob-outbound"
		bobSetting.ResourceVersion = ""
		bobSetting.UID = ""
		bobSetting.Spec.Rules[0].Subjects = []v1beta1.GlobalSubject{{Kind: capsulerbac.UserOwner, Name: f.subjects["other"].username}}
		bobSetting.Spec.Rules[0].ClusterResources = []v1beta1.ClusterResource{{APIGroups: []string{databases.Group}, Resources: []string{"databases"}}}
		f.create(bobSetting)
		alice, err = dynamic.NewForConfig(actorConfig(f.proxyConfig, "owner"))
		Expect(err).NotTo(HaveOccurred())
		bob, err = dynamic.NewForConfig(actorConfig(f.proxyConfig, "other"))
		Expect(err).NotTo(HaveOccurred())
		outsider, err = dynamic.NewForConfig(actorConfig(f.proxyConfig, "outsider"))
		Expect(err).NotTo(HaveOccurred())
		waitReady(setting.Name, metav1.ConditionTrue, "")
		waitReady(bobSetting.Name, metav1.ConditionTrue, "")
	})
	BeforeEach(func() {
		Eventually(func(g Gomega) {
			object, err := alice.Resource(databases).Get(ctx, sharedName, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			origin, _, err := unstructured.NestedString(object.Object, "spec", "origin")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(origin).To(Equal("remote"))
		}, accessTimeout, defaultPollInterval).Should(Succeed())
	})

	It("routes CRUD to the destination and preserves local state", func() {
		name := f.id + "-crud"
		object, err := alice.Resource(databases).Create(ctx, newDatabase(name, "created-remote"), metav1.CreateOptions{FieldManager: "outbound-e2e"})
		Expect(err).NotTo(HaveOccurred())
		_, err = source.Resource(databases).Get(ctx, name, metav1.GetOptions{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "remote create must not persist locally: %v", err)
		Expect(unstructured.SetNestedField(object.Object, int64(2), "spec", "size")).To(Succeed())
		_, err = alice.Resource(databases).Update(ctx, object, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = alice.Resource(databases).Patch(ctx, name, types.MergePatchType, []byte(`{"spec":{"size":3}}`), metav1.PatchOptions{})
		Expect(err).NotTo(HaveOccurred())
		stored, err := destination.Resource(databases).Get(ctx, name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		size, _, err := unstructured.NestedInt64(stored.Object, "spec", "size")
		Expect(err).NotTo(HaveOccurred())
		Expect(size).To(Equal(int64(3)))
		Expect(alice.Resource(databases).Delete(ctx, name, metav1.DeleteOptions{})).To(Succeed())
		_, err = destination.Resource(databases).Get(ctx, name, metav1.GetOptions{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		local, err := source.Resource(databases).Get(ctx, sharedName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		origin, _, _ := unstructured.NestedString(local.Object, "spec", "origin")
		Expect(origin).To(Equal("local"))
		localOnly := f.id + "-local-only"
		_, err = source.Resource(databases).Create(ctx, newDatabase(localOnly, "local"), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = alice.Resource(databases).Get(ctx, localOnly, metav1.GetOptions{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "named GET must use destination existence: %v", err)
	})

	It("requires destination RBAC for both LIST and named GET", func() {
		object, err := bob.Resource(databases).Get(ctx, bobName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(object.GetName()).To(Equal(bobName))
		list, err := bob.Resource(databases).List(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + bobName})
		Expect(err).NotTo(HaveOccurred())
		Expect(list.Items).To(HaveLen(1))
		Expect(list.Items[0].GetName()).To(Equal(bobName))
		_, err = bob.Resource(databases).List(ctx, metav1.ListOptions{})
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "a routing rule must not bypass destination LIST RBAC: %v", err)
		_, err = bob.Resource(databases).Get(ctx, sharedName, metav1.GetOptions{})
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "destination resourceNames must remain effective: %v", err)
		object, err = outsider.Resource(databases).Get(ctx, sharedName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		origin, _, _ := unstructured.NestedString(object.Object, "spec", "origin")
		Expect(origin).To(Equal("local"), "unmatched subjects keep native local access")
	})

	It("discovers remote-only APIs and answers resource reviews at the destination", func() {
		dc, err := discovery.NewDiscoveryClientForConfig(actorConfig(f.proxyConfig, "owner"))
		Expect(err).NotTo(HaveOccurred())
		resources, err := dc.ServerResourcesForGroupVersion(reports.Group + "/v1")
		Expect(err).NotTo(HaveOccurred())
		found := false
		for _, resource := range resources.APIResources {
			if resource.Name == "reports" {
				Expect(resource.Namespaced).To(BeFalse())
				found = true
			}
		}
		Expect(found).To(BeTrue())
		groups, err := dc.ServerGroups()
		Expect(err).NotTo(HaveOccurred())
		names := []string{}
		for _, group := range groups.Groups {
			names = append(names, group.Name)
		}
		Expect(names).To(ContainElement(reports.Group))
		attributes := &authorizationv1.ResourceAttributes{Group: reports.Group, Version: "v1", Resource: "reports", Verb: "create"}
		for _, base := range []*rest.Config{cfg, f.proxyConfig} {
			cl, err := kubernetes.NewForConfig(actorConfig(base, "owner"))
			Expect(err).NotTo(HaveOccurred())
			review, err := cl.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: attributes}}, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(review.Status.Allowed).To(Equal(base == f.proxyConfig))
		}
	})

	It("performs caller impersonation reviews on the selected cluster", func() {
		username := f.subjects["serviceaccount"].username
		role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: f.id + "-impersonator"}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"users"}, ResourceNames: []string{f.subjects["owner"].username}, Verbs: []string{"impersonate"}}, {APIGroups: []string{""}, Resources: []string{"groups"}, ResourceNames: f.subjects["owner"].groups, Verbs: []string{"impersonate"}}}}
		_, err := nativeDestination.RbacV1().ClusterRoles().Create(ctx, role, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(nativeDestination.RbacV1().ClusterRoles().Delete(ctx, role.Name, metav1.DeleteOptions{}))).To(Succeed())
		})
		binding := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: role.Name}, RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", APIGroup: rbacv1.GroupName, Name: role.Name}, Subjects: []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: username}}}
		_, err = nativeDestination.RbacV1().ClusterRoleBindings().Create(ctx, binding, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(nativeDestination.RbacV1().ClusterRoleBindings().Delete(ctx, binding.Name, metav1.DeleteOptions{}))).To(Succeed())
		})
		review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: username, Groups: []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + f.namespaces["identities"]}, ResourceAttributes: &authorizationv1.ResourceAttributes{Verb: "impersonate", Resource: "users", Name: f.subjects["owner"].username}}}
		Expect(k8sClient.Create(ctx, review)).To(Succeed())
		Expect(review.Status.Allowed).To(BeFalse(), "the source cluster must not authorize this impersonation")
		admin, err := kubernetes.NewForConfig(cfg)
		Expect(err).NotTo(HaveOccurred())
		token, err := admin.CoreV1().ServiceAccounts(f.namespaces["identities"]).CreateToken(ctx, "reader", &authenticationv1.TokenRequest{}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		c := &rest.Config{Host: f.proxyConfig.Host, BearerToken: token.Status.Token, TLSClientConfig: rest.TLSClientConfig{CAFile: f.proxyConfig.CAFile, CAData: f.proxyConfig.CAData, ServerName: f.proxyConfig.ServerName}, Timeout: 15 * time.Second, Impersonate: rest.ImpersonationConfig{UserName: f.subjects["owner"].username, Groups: f.subjects["owner"].groups}}
		cl, err := dynamic.NewForConfig(c)
		Expect(err).NotTo(HaveOccurred())
		name := f.id + "-impersonated"
		Eventually(func() error {
			_, err := cl.Resource(databases).Create(ctx, newDatabase(name, "remote"), metav1.CreateOptions{})
			return err
		}, accessTimeout, defaultPollInterval).Should(Succeed())
		_, err = destination.Resource(databases).Get(ctx, name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(nativeDestination.RbacV1().ClusterRoleBindings().Delete(ctx, binding.Name, metav1.DeleteOptions{})).To(Succeed())
		Eventually(func(g Gomega) {
			request := review.DeepCopy()
			request.ResourceVersion = ""
			request.Status = authorizationv1.SubjectAccessReviewStatus{}
			result, err := nativeDestination.AuthorizationV1().SubjectAccessReviews().Create(ctx, request, metav1.CreateOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.Status.Allowed).To(BeFalse())
		}, accessTimeout, defaultPollInterval).Should(Succeed())
		_, err = cl.Resource(databases).Create(ctx, newDatabase(name+"-denied", "remote"), metav1.CreateOptions{})
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "destination impersonation revocation must be enforced: %v", err)
	})

	It("invalidates changed credentials and exposes readiness conditions as metrics", func() {
		Eventually(metricsText, accessTimeout, defaultPollInterval).Should(ContainSubstring(metricLine(setting.Name, metav1.ConditionTrue)))
		DeferCleanup(restoreSecret)
		current := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), current)).To(Succeed())
		current.Data["kubeconfig"] = []byte("invalid-sensitive-value")
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		waitReady(setting.Name, metav1.ConditionFalse, "InvalidKubeconfig")
		Eventually(metricsText, accessTimeout, defaultPollInterval).Should(ContainSubstring(metricLine(setting.Name, metav1.ConditionFalse)))
		_, err := alice.Resource(databases).Create(ctx, newDatabase(f.id+"-blocked", "must-not-persist"), metav1.CreateOptions{})
		Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue(), "an unavailable destination must not fall back to local RBAC: %v", err)
		_, err = source.Resource(databases).Get(ctx, f.id+"-blocked", metav1.GetOptions{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		observed := &v1beta1.GlobalProxySettings{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(setting), observed)).To(Succeed())
		Expect(observed.Status.Conditions.GetConditionByType(capmeta.ReadyCondition).Message).NotTo(ContainSubstring("invalid-sensitive-value"))
		restoreSecret()
		_, err = alice.Resource(databases).Get(ctx, sharedName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secret.Name, Namespace: secret.Namespace}})).To(Succeed())
		waitReady(setting.Name, metav1.ConditionFalse, "SecretUnavailable")
		_, err = alice.Resource(databases).Get(ctx, sharedName, metav1.GetOptions{})
		Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue(), "deleted credentials must not reuse cached connections: %v", err)
		restoreSecret()
	})

	It("rejects conflicting destinations and removes cached routes on deletion", func() {
		otherSecret := secret.DeepCopy()
		otherSecret.Name = "outbound-second"
		otherSecret.ResourceVersion = ""
		otherSecret.UID = ""
		f.create(otherSecret)
		other := setting.DeepCopy()
		other.Name = f.id + "-conflict"
		other.ResourceVersion = ""
		other.UID = ""
		other.Spec.Cluster.Kubeconfig.SecretName = otherSecret.Name
		f.create(other)
		waitReady(other.Name, metav1.ConditionTrue, "")
		_, err := alice.Resource(databases).Create(ctx, newDatabase(f.id+"-conflict", "must-not-persist"), metav1.CreateOptions{})
		Expect(apierrors.IsConflict(err)).To(BeTrue(), "different credential references cannot select a destination implicitly: %v", err)
		for _, cl := range []dynamic.Interface{source, destination} {
			_, err = cl.Resource(databases).Get(ctx, f.id+"-conflict", metav1.GetOptions{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}
		Expect(k8sClient.Delete(ctx, other)).To(Succeed())
		Eventually(func() error {
			_, err := alice.Resource(databases).Get(ctx, sharedName, metav1.GetOptions{})
			return err
		}, accessTimeout, defaultPollInterval).Should(Succeed())
		Eventually(metricsText, accessTimeout, defaultPollInterval).ShouldNot(ContainSubstring("name=\"" + other.Name + "\""))
	})

	It("preserves destination watch streams and cancellation", func() {
		list, err := alice.Resource(databases).List(ctx, metav1.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		watchContext, cancel := context.WithCancel(ctx)
		defer cancel()
		name := f.id + "-watched"
		stream, err := alice.Resource(databases).Watch(watchContext, metav1.ListOptions{ResourceVersion: list.GetResourceVersion(), FieldSelector: "metadata.name=" + name})
		Expect(err).NotTo(HaveOccurred())
		defer stream.Stop()
		_, err = source.Resource(databases).Create(ctx, newDatabase(name, "local"), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = destination.Resource(databases).Create(ctx, newDatabase(name, "remote"), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		var event watch.Event
		Eventually(stream.ResultChan(), accessTimeout).Should(Receive(&event))
		Expect(event.Type).To(Equal(watch.Added))
		object := event.Object.(*unstructured.Unstructured)
		origin, _, _ := unstructured.NestedString(object.Object, "spec", "origin")
		Expect(origin).To(Equal("remote"))
		cancel()
		Eventually(stream.ResultChan(), 10*time.Second).Should(BeClosed())
	})

	It("reports unsupported selector configurations and leaves local tenant access intact", func() {
		proxyClient, err := kubernetes.NewForConfig(actorConfig(f.proxyConfig, "owner"))
		Expect(err).NotTo(HaveOccurred())
		podReview := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authorizationv1.ResourceAttributes{Resource: "pods", Verb: "list"}}}
		baseline, err := proxyClient.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, podReview, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(baseline.Status.Allowed).To(BeTrue())
		wildcard := setting.DeepCopy()
		wildcard.Name, wildcard.UID, wildcard.ResourceVersion = f.id+"-core-wildcard", "", ""
		wildcard.Spec.Rules[0].ClusterResources = []v1beta1.ClusterResource{{APIGroups: []string{""}, Resources: []string{"*"}}}
		f.create(wildcard)
		waitReady(wildcard.Name, metav1.ConditionTrue, "")
		reviewed, err := proxyClient.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, podReview, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(reviewed.Status.Allowed).To(Equal(baseline.Status.Allowed), "remote wildcard must preserve local namespaced reviews")
		_, err = proxyClient.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		deniedReview := podReview.DeepCopy()
		deniedReview.Spec.ResourceAttributes.Namespace = f.namespaces["b"]
		denied, err := proxyClient.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, deniedReview, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(denied.Status.Allowed).To(BeFalse(), "remote wildcard must not grant cross-tenant pod access")
		Expect(k8sClient.Delete(ctx, wildcard)).To(Succeed())
		bad := setting.DeepCopy()
		bad.Name = f.id + "-unsupported"
		bad.ResourceVersion = ""
		bad.UID = ""
		bad.Spec.Rules[0].Subjects = []v1beta1.GlobalSubject{{Kind: capsulerbac.UserOwner, Name: f.subjects["coowner"].username}}
		bad.Spec.Rules[0].ClusterResources[0].Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"tenant": "a"}}
		f.create(bad)
		waitReady(bad.Name, metav1.ConditionFalse, "InvalidRules")
		maps := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
		for _, pair := range []struct{ subject, allowed, denied string }{{"owner", "a", "b"}, {"other", "b", "a"}} {
			Eventually(func() error {
				_, err := f.subjects[pair.subject].client.Resource(maps).Namespace(f.namespaces[pair.allowed]).Get(ctx, "local-access", metav1.GetOptions{})
				return err
			}, accessTimeout, defaultPollInterval).Should(Succeed())
			_, err := f.subjects[pair.subject].client.Resource(maps).Namespace(f.namespaces[pair.denied]).Get(ctx, "local-access", metav1.GetOptions{})
			Expect(apierrors.IsForbidden(err)).To(BeTrue(), "outbound settings must preserve local tenant boundaries: %v", err)
		}
		_, err = outsider.Resource(databases).Get(ctx, sharedName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred(), "unmatched subjects must retain native local access")
	})

	It("applies subject updates without retaining the previous outbound grant", func() {
		original := setting.Spec.DeepCopy()
		DeferCleanup(func() {
			Eventually(func() error {
				current := &v1beta1.GlobalProxySettings{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(setting), current); err != nil {
					return err
				}
				current.Spec = *original.DeepCopy()
				return k8sClient.Update(ctx, current)
			}, accessTimeout, defaultPollInterval).Should(Succeed())
			waitReady(setting.Name, metav1.ConditionTrue, "")
		})
		current := &v1beta1.GlobalProxySettings{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(setting), current)).To(Succeed())
		current.Spec.Rules[0].Subjects = []v1beta1.GlobalSubject{{Kind: capsulerbac.UserOwner, Name: f.subjects["outsider"].username}}
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		waitReady(setting.Name, metav1.ConditionTrue, "")
		Eventually(func() (string, error) {
			object, err := alice.Resource(databases).Get(ctx, sharedName, metav1.GetOptions{})
			if err != nil {
				return "", err
			}
			origin, _, err := unstructured.NestedString(object.Object, "spec", "origin")
			return origin, err
		}, accessTimeout, defaultPollInterval).Should(Equal("local"))
		_, err := outsider.Resource(databases).Get(ctx, sharedName, metav1.GetOptions{})
		Expect(apierrors.IsForbidden(err)).To(BeTrue(), "new subjects must still satisfy destination RBAC: %v", err)
	})

	It("records direct and proxied latency with increasing group counts", func() {
		for _, count := range []int{0, 8} {
			groups := make([]string, count)
			for i := range groups {
				groups[i] = fmt.Sprintf("%s-extra-%d", f.id, i)
			}
			for _, base := range []*rest.Config{destinationConfig, f.proxyConfig} {
				cl, err := dynamic.NewForConfig(actorConfig(base, "owner", groups...))
				Expect(err).NotTo(HaveOccurred())
				const requests = 10
				start := time.Now()
				for range requests {
					object, err := cl.Resource(databases).Get(ctx, sharedName, metav1.GetOptions{})
					Expect(err).NotTo(HaveOccurred())
					origin, _, _ := unstructured.NestedString(object.Object, "spec", "origin")
					Expect(origin).To(Equal("remote"))
				}
				elapsed := time.Since(start)
				fmt.Fprintf(GinkgoWriter, "outbound GET proxy=%t extra-groups=%d requests=%d mean=%s throughput=%.1f/s\n", base == f.proxyConfig, count, requests, elapsed/requests, float64(requests)/elapsed.Seconds())
			}
		}
	})
})
