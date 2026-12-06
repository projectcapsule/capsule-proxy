// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package indexer

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule-proxy/api/v1beta1"
)

func TestGlobalProxySettingSecretIndex(t *testing.T) {
	index := GlobalProxySettingSecret{}
	for _, tc := range []struct {
		object client.Object
		want   []string
	}{
		{&v1beta1.GlobalProxySettings{}, nil},
		{&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "unrelated"}}, nil},
		{&v1beta1.GlobalProxySettings{Spec: v1beta1.GlobalProxySettingsSpec{Cluster: &v1beta1.ProxyCluster{Kubeconfig: v1beta1.KubeconfigSecretReference{SecretNamespace: "one", SecretName: "credentials"}}}}, []string{"one/credentials"}},
		{&v1beta1.GlobalProxySettings{Spec: v1beta1.GlobalProxySettingsSpec{Cluster: &v1beta1.ProxyCluster{Kubeconfig: v1beta1.KubeconfigSecretReference{SecretNamespace: "two", SecretName: "credentials"}}}}, []string{"two/credentials"}},
	} {
		if got := index.Func()(tc.object); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("index=%v want=%v", got, tc.want)
		}
	}
}
