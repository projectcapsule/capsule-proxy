// Copyright 2020-2025 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package v1beta1

import (
	capmeta "github.com/projectcapsule/capsule/pkg/api/meta"
	capsulerbac "github.com/projectcapsule/capsule/pkg/api/rbac"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GlobalProxySettingsSpec defines the desired state of GlobalProxySettings.
type GlobalProxySettingsSpec struct {
	// Cluster selects an outbound Kubernetes cluster. Omitted means the local cluster.
	// Remote rules route cluster-scoped requests and always require destination RBAC.
	// +optional
	Cluster *ProxyCluster `json:"cluster,omitempty"`
	// Subjects that should receive additional permissions.
	// The subjects are selected based on the oncoming requests. They don't have to relate to an existing tenant.
	// By default, callers must be recognized as Capsule identities.
	// Set --require-capsule-user=false to also allow authenticated non-Capsule subjects.
	// +kubebuilder:validation:MinItems=1
	Rules []GlobalSubjectSpec `json:"rules"`
}

// ProxyCluster identifies the credentials used to connect to an outbound cluster.
type ProxyCluster struct {
	Kubeconfig KubeconfigSecretReference `json:"kubeconfig"`
}

// KubeconfigSecretReference selects an inline kubeconfig in a local Secret.
// Executable credential plugins and references to local files are not supported.
type KubeconfigSecretReference struct {
	// +kubebuilder:validation:MinLength=1
	SecretName string `json:"secretName"`
	// +kubebuilder:validation:MinLength=1
	SecretNamespace string `json:"secretNamespace"`
	// +kubebuilder:default=kubeconfig
	// +kubebuilder:validation:MinLength=1
	// +optional
	SecretKey string `json:"secretKey,omitempty"`
}

type GlobalSubjectSpec struct {
	// Subjects that should receive additional permissions.
	// The subjects are selected based on the oncoming requests. They don't have to relate to an existing tenant.
	// By default, callers must be recognized as Capsule identities.
	// Set --require-capsule-user=false to also allow authenticated non-Capsule subjects.
	Subjects []GlobalSubject `json:"subjects"`
	// Cluster Resources for tenant Owner.
	ClusterResources []ClusterResource `json:"clusterResources,omitempty"`
}

type GlobalSubject struct {
	// Kind of tenant owner. Possible values are "User", "Group", and "ServiceAccount".
	Kind capsulerbac.OwnerKind `json:"kind"`
	// Name of tenant owner.
	Name string `json:"name"`
}

// GlobalProxySettingsStatus defines the observed state of GlobalProxySettings.
type GlobalProxySettingsStatus struct {
	// ObservedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions contains the reconciliation conditions for this GlobalProxySettings.
	// +optional
	Conditions capmeta.ConditionList `json:"conditions,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:scope=Cluster
//+kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type==\"Ready\")].status",description="Reconcile status of this GlobalProxySettings"
//+kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Age"

// GlobalProxySettings is the Schema for the globalproxysettings API.
type GlobalProxySettings struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec GlobalProxySettingsSpec `json:"spec,omitempty"`
	// +optional
	Status GlobalProxySettingsStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// GlobalProxySettingsList contains a list of GlobalProxySettings.
type GlobalProxySettingsList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []GlobalProxySettings `json:"items"`
}

//nolint:gochecknoinits
func init() {
	SchemeBuilder.Register(&GlobalProxySettings{}, &GlobalProxySettingsList{})
}
