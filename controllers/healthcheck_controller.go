/*
Copyright 2026. projectsveltos.io. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"fmt"
	"sync"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	"github.com/projectsveltos/libsveltos/lib/mgmtagent"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
	"github.com/projectsveltos/sveltos-agent/pkg/scope"
)

// HealthCheckReconciler reconciles a HealthCheck object
type HealthCheckReconciler struct {
	LocalClient client.Client
	Scheme      *runtime.Scheme

	Logger           logr.Logger
	RunMode          Mode
	IsInMgmtCluster  bool
	SveltosNamespace string
	ClusterNamespace string
	ClusterName      string
	ClusterType      libsveltosv1beta1.ClusterType

	// Evaluator is the manager queuing for evaluation. When not set, the process-wide manager
	// is used (one sveltos-agent serves one cluster). A sveltos-agent serving several clusters
	// gives each cluster its own.
	Evaluator evaluation.Evaluator
	// Used to update internal maps and sets
	Mux sync.RWMutex
	// key: GVK, Value: list of HealthChecks based on that GVK
	GVKHealthChecks map[schema.GroupVersionKind]*libsveltosset.Set

	// ManagementClusterHealthChecks lists HealthChecks within this management
	// cluster that sveltos-agent will process when running in the management
	// cluster. Although sveltos-agent monitors all HealthCheck instances present
	// in the management cluster, only those explicitly included in this map are
	// actively handled.
	ManagementClusterHealthChecks map[string]bool
}

//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=healthchecks,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=healthchecks/finalizers,verbs=update
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=healthcheckreports,verbs=get;list;create;update;delete;patch
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=healthcheckreports/status,verbs=get;update;patch

func (r *HealthCheckReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	logger := ctrl.LoggerFrom(ctx)
	logger.V(logs.LogDebug).Info("Reconciling")

	// Fecth the HealthCheck instance
	healthCheck := &libsveltosv1beta1.HealthCheck{}
	err := r.LocalClient.Get(ctx, req.NamespacedName, healthCheck)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// When resources are deployed to managed cluster, finalizer is added
			// to ensure proper cleanup. But when running in the management cluster
			// sveltos-agent does not manage finalizer, so this is needed
			healthCheckRef := &corev1.ObjectReference{
				Name:       req.Name,
				Kind:       libsveltosv1beta1.HealthCheckKind,
				APIVersion: libsveltosv1beta1.GroupVersion.String(),
			}
			r.cleanMaps(healthCheckRef)
			return reconcile.Result{}, nil
		}
		logger.Error(err, "Failed to fetch HealthCheck")
		return reconcile.Result{}, errors.Wrapf(
			err,
			"Failed to fetch HealthCheck %s",
			req.NamespacedName,
		)
	}

	if r.shouldIgnore(healthCheck) {
		return reconcile.Result{}, nil
	}

	logger.V(logs.LogDebug).Info("request to re-evaluate resource to watch")
	manager := getEvaluator(r.Evaluator)
	manager.ReEvaluateResourceToWatch()

	healthCheckScope, err := scope.NewHealthCheckScope(scope.HealthCheckScopeParams{
		Client:      r.LocalClient,
		Logger:      logger,
		HealthCheck: healthCheck,
	})
	if err != nil {
		logger.Error(err, "Failed to create healthCheckScope")
		return reconcile.Result{}, errors.Wrapf(
			err,
			"unable to create healthCheck scope for %s",
			req.NamespacedName,
		)
	}

	// Always close the scope when exiting this function so we can persist any HealthCheck
	// changes.
	defer func() {
		if err := healthCheckScope.Close(ctx); err != nil {
			reterr = err
		}
	}()

	// Handle deleted healthCheck
	if !healthCheck.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, healthCheckScope, logger), nil
	}

	// Handle non-deleted healthCheck
	return ctrl.Result{}, r.reconcileNormal(ctx, healthCheckScope, logger)
}

func (r *HealthCheckReconciler) reconcileDelete(ctx context.Context,
	healthCheckScope *scope.HealthCheckScope,
	logger logr.Logger,
) reconcile.Result {

	logger.V(logs.LogDebug).Info("reconcile delete")

	logger.V(logs.LogDebug).Info("remove healthCheck from maps")
	policyRef := getKeyFromObject(r.Scheme, healthCheckScope.HealthCheck)
	r.cleanMaps(policyRef)

	// Queue HealthCheck for evaluation
	manager := getEvaluator(r.Evaluator)
	manager.EvaluateHealthCheck(healthCheckScope.Name())

	if r.canManageFinalizer() {
		canRemove, err := r.canRemoveFinalizer(ctx, healthCheckScope)
		if err != nil {
			return reconcile.Result{RequeueAfter: deleteRequeueAfter}
		}

		if canRemove {
			if controllerutil.ContainsFinalizer(healthCheckScope.HealthCheck, libsveltosv1beta1.HealthCheckFinalizer) {
				controllerutil.RemoveFinalizer(healthCheckScope.HealthCheck, libsveltosv1beta1.HealthCheckFinalizer)
			}
		} else {
			return reconcile.Result{RequeueAfter: deleteRequeueAfter}
		}
	}

	logger.V(logs.LogDebug).Info("reconciliation succeeded")
	return reconcile.Result{}
}

func (r *HealthCheckReconciler) reconcileNormal(ctx context.Context,
	healthCheckScope *scope.HealthCheckScope,
	logger logr.Logger,
) error {

	logger.V(logs.LogDebug).Info("reconcile")

	if r.canManageFinalizer() {
		if !controllerutil.ContainsFinalizer(healthCheckScope.HealthCheck, libsveltosv1beta1.HealthCheckFinalizer) {
			if err := addFinalizer(ctx, r.LocalClient, healthCheckScope.HealthCheck, libsveltosv1beta1.HealthCheckFinalizer,
				logger); err != nil {
				logger.V(logs.LogDebug).Info("failed to update finalizer")
				return err
			}
		}
	}

	logger.V(logs.LogDebug).Info("update maps")
	r.updateMaps(healthCheckScope.HealthCheck)

	// Queue HealthCheck for evaluation
	manager := getEvaluator(r.Evaluator)
	manager.EvaluateHealthCheck(healthCheckScope.Name())

	logger.V(logs.LogDebug).Info("reconciliation succeeded")
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *HealthCheckReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&libsveltosv1beta1.HealthCheck{})

	if r.IsInMgmtCluster {
		// Only in agentless mode does a per-cluster ConfigMap list which HealthChecks this
		// cluster's sveltos-agent should process (see shouldIgnore). Running in the managed
		// cluster, sveltos-agent processes every HealthCheck deployed there, so this watch
		// would just be dead weight.
		b = b.Watches(&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(r.requeueHealthCheck),
			builder.WithPredicates(
				SourceConfigMapPredicate(mgr.GetLogger().WithValues("predicate", "configmappredicate"),
					r.ClusterNamespace, getSourceConfigMapName(r.ClusterName, r.ClusterType)),
			),
		)
	}

	_, err := b.Build(r)
	if err != nil {
		return errors.Wrap(err, "error creating controller")
	}

	getEvaluator(r.Evaluator).RegisterHealthCheckMethod(r.react)

	return nil
}

func (r *HealthCheckReconciler) cleanMaps(healthCheckRef *corev1.ObjectReference) {
	r.Mux.Lock()
	defer r.Mux.Unlock()

	for i := range r.GVKHealthChecks {
		r.GVKHealthChecks[i].Erase(healthCheckRef)
	}
}

func (r *HealthCheckReconciler) updateMaps(healthCheck *libsveltosv1beta1.HealthCheck) {
	policyRef := getKeyFromObject(r.Scheme, healthCheck)

	r.Mux.Lock()
	defer r.Mux.Unlock()

	for i := range healthCheck.Spec.ResourceSelectors {
		rs := &healthCheck.Spec.ResourceSelectors[i]
		gvk := schema.GroupVersionKind{
			Group:   rs.Group,
			Version: rs.Version,
			Kind:    rs.Kind,
		}

		_, ok := r.GVKHealthChecks[gvk]
		if !ok {
			r.GVKHealthChecks[gvk] = &libsveltosset.Set{}
		}
		r.GVKHealthChecks[gvk].Insert(policyRef)
	}
}

// react gets called when an instance of passed in gvk has been modified.
// This method queues all HealthCheck currently using that gvk to be evaluated.
func (r *HealthCheckReconciler) react(gvk *schema.GroupVersionKind, obj interface{}) {
	r.Mux.RLock()
	defer r.Mux.RUnlock()

	if gvk == nil {
		return
	}

	manager := getEvaluator(r.Evaluator)

	// Convert interface to metav1.Object to access Name/Namespace
	metaObj, ok := obj.(metav1.Object)
	if !ok {
		return
	}

	if v, ok := r.GVKHealthChecks[*gvk]; ok {
		healtchChecks := v.Items()
		for i := range healtchChecks {
			healtchCheck := healtchChecks[i]

			if r.shouldProcess(&healtchCheck, gvk, metaObj) {
				manager.EvaluateHealthCheck(healtchCheck.Name)
			}
		}
	}
}

// shouldProcess checks if the changed object matches the ResourceSelector criteria
func (r *HealthCheckReconciler) shouldProcess(hc *corev1.ObjectReference, gvk *schema.GroupVersionKind,
	obj metav1.Object) bool {

	healthCheck := &libsveltosv1beta1.HealthCheck{}
	err := r.LocalClient.Get(context.TODO(),
		types.NamespacedName{Namespace: hc.Namespace, Name: hc.Name},
		healthCheck)
	if err != nil {
		return true
	}

	for i := range healthCheck.Spec.ResourceSelectors {
		selector := &healthCheck.Spec.ResourceSelectors[i]
		// 1. Check GVK Match
		if selector.Group != gvk.Group || selector.Version != gvk.Version || selector.Kind != gvk.Kind {
			continue
		}

		// 2. Check Name Match (if specified)
		if selector.Name != "" && selector.Name != obj.GetName() {
			continue
		}

		// 3. Check Namespace Match (if specified)
		// Note: Empty string in selector means "all namespaces" for namespaced resources
		if selector.Namespace != "" && selector.Namespace != obj.GetNamespace() {
			continue
		}

		// If we reached here, the GVK, Name, and Namespace match.
		// (LabelSelectors and Lua/CEL evaluation usually happen inside the Manager)
		return true
	}
	return false
}

// canRemoveFinalizer returns true if HealthCheck can be removed.
// HealthCheck can be removed only if corresponding HealthCheckReport is
// either not found or marked as deleted and Status is set to ReportProcessed.
func (r *HealthCheckReconciler) canRemoveFinalizer(ctx context.Context,
	healthCheckScope *scope.HealthCheckScope) (bool, error) {

	healthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
	err := r.LocalClient.Get(ctx,
		types.NamespacedName{Namespace: r.SveltosNamespace, Name: healthCheckScope.Name()}, healthCheckReport)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}

	if healthCheckReport.DeletionTimestamp.IsZero() ||
		healthCheckReport.Status.Phase == nil ||
		*healthCheckReport.Status.Phase != libsveltosv1beta1.ReportProcessed {

		return false, nil
	}

	return true, nil
}

func (r *HealthCheckReconciler) canManageFinalizer() bool {
	// Only when instances are deployed to the managed cluster, sveltos-agent
	// can manage finalizer
	return !r.IsInMgmtCluster
}

func (r *HealthCheckReconciler) requeueHealthCheck(_ context.Context, o client.Object) []reconcile.Request {
	logger := r.Logger.WithValues(
		"objectMapper",
		"requeueHealthCheck",
		"reference",
		o.GetName(),
	)

	logger.V(logs.LogVerbose).Info("reacting to configMap change")

	configMap := o.(*corev1.ConfigMap)
	healthChecks := map[string]bool{}

	requests := make([]ctrl.Request, 0)
	for k := range configMap.Data {
		if mgmtagent.IsHealthCheckEntry(k) {
			healthCheckName := configMap.Data[k]
			logger.V(logs.LogDebug).Info(fmt.Sprintf("requeue HealthCheck: %s", healthCheckName))
			requests = append(requests,
				ctrl.Request{NamespacedName: client.ObjectKey{
					Name: healthCheckName,
				}})
			healthChecks[healthCheckName] = true
		}
	}

	r.Mux.Lock()
	defer r.Mux.Unlock()
	r.ManagementClusterHealthChecks = healthChecks

	return requests
}

func (r *HealthCheckReconciler) shouldIgnore(healthCheck client.Object) bool {
	if shouldIgnore(healthCheck, r.IsInMgmtCluster) {
		return true
	}

	if r.IsInMgmtCluster {
		r.Mux.Lock()
		defer r.Mux.Unlock()
		// When running in the management cluster, not all HealthChecks
		// are meant for a given cluster.
		// In the management cluster, sveltos-agent only processes HealthChecks
		// listed in the per-cluster ConfigMap (loaded into ManagementClusterHealthChecks).
		_, ok := r.ManagementClusterHealthChecks[healthCheck.GetName()]
		// Skip EventSources not explicitly tracked for this cluster.
		return !ok
	}

	return false
}
