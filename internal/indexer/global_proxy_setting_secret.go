// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package indexer

import (
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectcapsule/capsule-proxy/api/v1beta1"
)

//nolint:gosec // This string names a cache index; it is not a credential.
const GlobalSecretField = "spec.cluster.kubeconfig.secret"

type GlobalProxySettingSecret struct{}

func (GlobalProxySettingSecret) Object() client.Object { return &v1beta1.GlobalProxySettings{} }
func (GlobalProxySettingSecret) Field() string         { return GlobalSecretField }
func (GlobalProxySettingSecret) Func() client.IndexerFunc {
	return func(object client.Object) []string {
		setting, ok := object.(*v1beta1.GlobalProxySettings)
		if !ok {
			return nil
		}

		if setting.Spec.Cluster == nil {
			return nil
		}

		ref := setting.Spec.Cluster.Kubeconfig

		return []string{ref.SecretNamespace + "/" + ref.SecretName}
	}
}
