// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"fmt"

	capmeta "github.com/projectcapsule/capsule/pkg/api/meta"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/projectcapsule/capsule-proxy/api/v1beta1"
	"github.com/projectcapsule/capsule-proxy/internal/indexer"
	"github.com/projectcapsule/capsule-proxy/internal/outbound"
)

const (
	globalSettingsNameLabel  = "name"
	invalidGlobalRulesReason = "InvalidRules"
)

// GlobalProxySettingsReconciler prepares outbound connections outside requests.
// Each replica maintains its own connections and reports actual readiness.
type GlobalProxySettingsReconciler struct {
	Client     client.Client
	Outbound   *outbound.Cache
	Conditions *prometheus.GaugeVec
	reader     client.Reader
	QPS        float32
	Burst      int
}

func (r *GlobalProxySettingsReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	r.reader = mgr.GetAPIReader()
	if r.Outbound == nil {
		r.Outbound = outbound.NewCache()
	}

	r.Conditions = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "capsule_proxy_globalproxysettings_condition", Help: "Current GlobalProxySettings condition status (one-hot True, False, Unknown)."}, []string{globalSettingsNameLabel, "condition", "status"})
	if err := metrics.Registry.Register(r.Conditions); err != nil {
		return fmt.Errorf("cannot register GlobalProxySettings condition metric: %w", err)
	}

	informer, err := mgr.GetCache().GetInformer(ctx, &v1beta1.GlobalProxySettings{}, cache.BlockUntilSynced(false))
	if err != nil {
		return err
	}

	registration, err := informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    r.observeSetting,
		UpdateFunc: func(_, object any) { r.observeSetting(object) },
		DeleteFunc: func(object any) {
			if tombstone, ok := object.(toolscache.DeletedFinalStateUnknown); ok {
				object = tombstone.Obj
			}

			if setting, ok := object.(*v1beta1.GlobalProxySettings); ok {
				r.Outbound.Forget(setting.Name, setting.UID)
				r.Conditions.DeletePartialMatch(prometheus.Labels{globalSettingsNameLabel: setting.Name})
			}
		},
	})
	if err != nil {
		return err
	}

	r.Outbound.SetSyncCheck(registration.HasSynced)

	secretHandler := handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			r.enqueueSecret(ctx, e.Object, q)
		},
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if e.ObjectOld.GetResourceVersion() != e.ObjectNew.GetResourceVersion() {
				r.enqueueSecret(ctx, e.ObjectNew, q)
			}
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			r.enqueueSecret(ctx, e.Object, q)
		},
	}
	leaderElection := false

	return ctrl.NewControllerManagedBy(mgr).
		For(&v1beta1.GlobalProxySettings{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WatchesMetadata(&corev1.Secret{}, secretHandler).
		WithOptions(controller.Options{NeedLeaderElection: &leaderElection}).Complete(r)
}

func (r *GlobalProxySettingsReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	instance := &v1beta1.GlobalProxySettings{}
	if err := r.Client.Get(ctx, req.NamespacedName, instance); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	condition := capmeta.NewReadyCondition(instance)
	condition.ObservedGeneration = instance.Generation

	var result reconcile.Result
	if instance.Spec.Cluster != nil {
		result.RequeueAfter = outbound.ProbeInterval
	}

	reason, message := r.prepare(ctx, instance)
	if message != "" {
		condition.Status = metav1.ConditionFalse
		condition.Reason, condition.Message = reason, message

		if r.Outbound != nil {
			r.Outbound.NotReady(instance)
		}
	}

	if err := r.updateStatus(ctx, instance, condition); err != nil {
		return result, err
	}

	return result, nil
}

func (r *GlobalProxySettingsReconciler) observeSetting(object any) {
	if setting, ok := object.(*v1beta1.GlobalProxySettings); ok {
		r.Outbound.Track(setting)
		r.recordCondition(setting)
	}
}

func (r *GlobalProxySettingsReconciler) enqueueSecret(ctx context.Context, object client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	key := client.ObjectKeyFromObject(object)
	if !r.Outbound.ReferencesSecret(key) {
		return
	}

	r.Outbound.InvalidateSecret(key)

	settings := &v1beta1.GlobalProxySettingsList{}
	if err := r.Client.List(ctx, settings, client.MatchingFields{indexer.GlobalSecretField: key.String()}); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "cannot find settings referencing changed kubeconfig Secret")

		return
	}

	for _, setting := range settings.Items {
		q.Add(reconcile.Request{Name: setting.Name})
	}
}

func (r *GlobalProxySettingsReconciler) recordCondition(setting *v1beta1.GlobalProxySettings) {
	if r.Conditions == nil {
		return
	}

	status := metav1.ConditionUnknown
	if ready := setting.Status.Conditions.GetConditionByType(capmeta.ReadyCondition); ready != nil && ready.ObservedGeneration == setting.Generation {
		status = ready.Status
	}

	for _, candidate := range []metav1.ConditionStatus{metav1.ConditionTrue, metav1.ConditionFalse, metav1.ConditionUnknown} {
		value := float64(0)
		if candidate == status {
			value = 1
		}

		r.Conditions.WithLabelValues(setting.Name, capmeta.ReadyCondition, string(candidate)).Set(value)
	}
}

func (r *GlobalProxySettingsReconciler) prepare(ctx context.Context, instance *v1beta1.GlobalProxySettings) (string, string) {
	if err := outbound.Validate(instance, nil); err != nil {
		return invalidGlobalRulesReason, err.Error()
	}

	if instance.Spec.Cluster == nil {
		return "", ""
	}

	if r.Outbound == nil {
		return capmeta.ReconcilingReason, "outbound connection cache is not initialized"
	}

	epoch, current := r.Outbound.Epoch(instance)
	if !current {
		return capmeta.ReconcilingReason, "outbound settings are being reconciled"
	}

	ref := outbound.Reference(instance)

	secret := &corev1.Secret{}
	if err := r.reader.Get(ctx, ref.ObjectKey(), secret); err != nil {
		return "SecretUnavailable", "cannot read the referenced kubeconfig Secret"
	}

	data, ok := secret.Data[ref.Key]
	if !ok || len(data) == 0 {
		return "SecretKeyMissing", "the referenced kubeconfig Secret key is missing or empty"
	}

	endpoint := r.Outbound.Connection(ref, secret.UID, secret.ResourceVersion)

	created := endpoint == nil
	if created {
		var err error

		endpoint, err = outbound.NewEndpoint(data, r.QPS, r.Burst)
		if err != nil {
			return "InvalidKubeconfig", err.Error()
		}
	}

	if err := endpoint.Refresh(ctx); err != nil {
		if created {
			endpoint.CloseIdleConnections()
		}

		return "ConnectionFailed", err.Error()
	}

	if err := outbound.Validate(instance, endpoint); err != nil {
		if created {
			endpoint.CloseIdleConnections()
		}

		return invalidGlobalRulesReason, err.Error()
	}

	if !r.Outbound.Publish(instance, epoch, secret.UID, secret.ResourceVersion, endpoint) {
		if created {
			endpoint.CloseIdleConnections()
		}

		return capmeta.ReconcilingReason, "outbound credentials or settings changed during reconciliation"
	}

	return "", ""
}

var errSettingsChanged = errors.New("GlobalProxySettings changed during reconciliation")

func (r *GlobalProxySettingsReconciler) updateStatus(ctx context.Context, instance *v1beta1.GlobalProxySettings, condition capmeta.Condition) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &v1beta1.GlobalProxySettings{}
		if err := r.reader.Get(ctx, types.NamespacedName{Name: instance.Name}, latest); err != nil {
			return client.IgnoreNotFound(err)
		}

		if latest.UID != instance.UID || latest.Generation != instance.Generation {
			return errSettingsChanged
		}

		changed := latest.Status.Conditions.UpdateConditionByTypeWithStatus(condition)
		if !changed && latest.Status.ObservedGeneration == instance.Generation {
			r.recordCondition(latest)

			return nil
		}

		latest.Status.ObservedGeneration = instance.Generation
		if err := r.Client.Status().Update(ctx, latest); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}

			return err
		}

		r.recordCondition(latest)

		return nil
	})
}
