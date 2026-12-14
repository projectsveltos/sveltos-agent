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

// EventSourceReconciler reconciles a EventSource object
type EventSourceReconciler struct {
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
	// key: GVK, Value: list of EventSources based on that GVK
	GVKEventSources map[schema.GroupVersionKind]*libsveltosset.Set

	// ManagementClusterEventSources lists EventSources within this management
	// cluster that sveltos-agent will process when running in the management
	// cluster. Although sveltos-agent monitors all EventSource instances present
	// in the management cluster, only those explicitly included in this map are
	// actively handled.
	ManagementClusterEventSources map[string]bool
}

// +kubebuilder:rbac:groups=lib.projectsveltos.io,resources=eventsources,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=lib.projectsveltos.io,resources=eventsources/finalizers,verbs=update
// +kubebuilder:rbac:groups=lib.projectsveltos.io,resources=eventreports,verbs=get;list;create;update;delete;patch
// +kubebuilder:rbac:groups=lib.projectsveltos.io,resources=eventreports/status,verbs=get;update;patch

func (r *EventSourceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	logger := ctrl.LoggerFrom(ctx)
	logger.V(logs.LogDebug).Info("Reconciling")

	// Fecth the EventSource instance
	eventSource := &libsveltosv1beta1.EventSource{}
	err := r.LocalClient.Get(ctx, req.NamespacedName, eventSource)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// When resources are deployed to managed cluster, finalizer is added
			// to ensure proper cleanup. But when running in the management cluster
			// sveltos-agent does not manage finalizer, so this is needed
			eventSourceRef := &corev1.ObjectReference{
				Name:       req.Name,
				Kind:       libsveltosv1beta1.EventSourceKind,
				APIVersion: libsveltosv1beta1.GroupVersion.String(),
			}
			r.cleanMaps(eventSourceRef)
			return reconcile.Result{}, nil
		}
		logger.Error(err, "Failed to fetch EventSource")
		return reconcile.Result{}, errors.Wrapf(
			err,
			"Failed to fetch EventSource %s",
			req.NamespacedName,
		)
	}

	if r.shouldIgnore(eventSource) {
		return reconcile.Result{}, nil
	}

	logger.V(logs.LogDebug).Info("request to re-evaluate resource to watch")
	manager := getEvaluator(r.Evaluator)
	manager.ReEvaluateResourceToWatch()

	eventSourceScope, err := scope.NewEventSourceScope(scope.EventSourceScopeParams{
		Client:      r.LocalClient,
		Logger:      logger,
		EventSource: eventSource,
	})
	if err != nil {
		logger.Error(err, "Failed to create eventSourceScope")
		return reconcile.Result{}, errors.Wrapf(
			err,
			"unable to create eventSource scope for %s",
			req.NamespacedName,
		)
	}

	// Always close the scope when exiting this function so we can persist any EventSource
	// changes.
	defer func() {
		if err := eventSourceScope.Close(ctx); err != nil {
			reterr = err
		}
	}()

	// Handle deleted eventSource
	if !eventSource.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, eventSourceScope, logger), nil
	}

	// Handle non-deleted eventSource
	return ctrl.Result{}, r.reconcileNormal(ctx, eventSourceScope, logger)
}

func (r *EventSourceReconciler) reconcileDelete(ctx context.Context,
	eventSourceScope *scope.EventSourceScope,
	logger logr.Logger,
) reconcile.Result {

	logger.V(logs.LogDebug).Info("reconcile delete")

	logger.V(logs.LogDebug).Info("remove eventSource from maps")
	policyRef := getKeyFromObject(r.Scheme, eventSourceScope.EventSource)
	r.cleanMaps(policyRef)

	// Queue EventSource for evaluation
	manager := getEvaluator(r.Evaluator)
	manager.EvaluateEventSource(eventSourceScope.Name())
	manager.UnregisterNatsEventSource(eventSourceScope.Name())

	if r.canManageFinalizer() {
		canRemove, err := r.canRemoveFinalizer(ctx, eventSourceScope)
		if err != nil {
			return reconcile.Result{RequeueAfter: deleteRequeueAfter}
		}

		if canRemove {
			if controllerutil.ContainsFinalizer(eventSourceScope.EventSource, libsveltosv1beta1.EventSourceFinalizer) {
				controllerutil.RemoveFinalizer(eventSourceScope.EventSource, libsveltosv1beta1.EventSourceFinalizer)
			}
		} else {
			return reconcile.Result{RequeueAfter: deleteRequeueAfter}
		}
	}

	logger.V(logs.LogDebug).Info("reconciliation succeeded")
	return reconcile.Result{}
}

func (r *EventSourceReconciler) reconcileNormal(ctx context.Context,
	eventSourceScope *scope.EventSourceScope,
	logger logr.Logger,
) error {

	logger.V(logs.LogDebug).Info("reconcile")

	if r.canManageFinalizer() {
		if !controllerutil.ContainsFinalizer(eventSourceScope.EventSource, libsveltosv1beta1.EventSourceFinalizer) {
			if err := addFinalizer(ctx, r.LocalClient, eventSourceScope.EventSource, libsveltosv1beta1.EventSourceFinalizer,
				logger); err != nil {
				logger.V(logs.LogDebug).Info("failed to update finalizer")
				return err
			}
		}
	}

	logger.V(logs.LogDebug).Info("update maps")
	r.updateMaps(eventSourceScope.EventSource)

	// Queue EventSource for evaluation
	manager := getEvaluator(r.Evaluator)
	manager.EvaluateEventSource(eventSourceScope.Name())

	if eventSourceScope.EventSource.Spec.MessagingMatchCriteria != nil {
		manager.RegisterNatsEventSource(eventSourceScope.Name())
	} else {
		manager.UnregisterNatsEventSource(eventSourceScope.Name())
	}

	logger.V(logs.LogDebug).Info("reconciliation succeeded")
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *EventSourceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&libsveltosv1beta1.EventSource{})

	if r.IsInMgmtCluster {
		// Only in agentless mode does a per-cluster ConfigMap list which EventSources this
		// cluster's sveltos-agent should process (see shouldIgnore). Running in the managed
		// cluster, sveltos-agent processes every EventSource deployed there, so this watch
		// would just be dead weight.
		b = b.Watches(&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(r.requeueEventSource),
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

	getEvaluator(r.Evaluator).RegisterEventSourceMethod(r.react)

	return nil
}

func (r *EventSourceReconciler) cleanMaps(eventSourceRef *corev1.ObjectReference) {
	r.Mux.Lock()
	defer r.Mux.Unlock()

	for i := range r.GVKEventSources {
		r.GVKEventSources[i].Erase(eventSourceRef)
	}
}

func (r *EventSourceReconciler) updateMaps(eventSource *libsveltosv1beta1.EventSource) {
	r.Mux.Lock()
	defer r.Mux.Unlock()

	for i := range eventSource.Spec.ResourceSelectors {
		rs := &eventSource.Spec.ResourceSelectors[i]
		gvk := schema.GroupVersionKind{
			Group:   rs.Group,
			Version: rs.Version,
			Kind:    rs.Kind,
		}

		policyRef := getKeyFromObject(r.Scheme, eventSource)

		_, ok := r.GVKEventSources[gvk]
		if !ok {
			r.GVKEventSources[gvk] = &libsveltosset.Set{}
		}
		r.GVKEventSources[gvk].Insert(policyRef)
	}
}

// react gets called when an instance of passed in gvk has been modified.
// This method queues all EventSource currently using that gvk to be evaluated.
func (r *EventSourceReconciler) react(gvk *schema.GroupVersionKind, obj interface{}) {
	r.Mux.RLock()
	defer r.Mux.RUnlock()

	if gvk == nil {
		return
	}

	manager := getEvaluator(r.Evaluator)

	metaObj, ok := obj.(metav1.Object)
	if !ok {
		return
	}

	if v, ok := r.GVKEventSources[*gvk]; ok {
		eventSources := v.Items()
		for i := range eventSources {
			eventSource := eventSources[i]

			if r.shouldProcess(&eventSource, gvk, metaObj) {
				manager.EvaluateEventSource(eventSource.Name)
			}
		}
	}
}

// shouldProcess checks if the changed object matches the ResourceSelector criteria
func (r *EventSourceReconciler) shouldProcess(es *corev1.ObjectReference, gvk *schema.GroupVersionKind,
	metaObj metav1.Object) bool {

	eventSource := &libsveltosv1beta1.EventSource{}
	err := r.LocalClient.Get(context.TODO(),
		types.NamespacedName{Namespace: es.Namespace, Name: es.Name},
		eventSource)
	if err != nil {
		return true
	}

	for i := range eventSource.Spec.ResourceSelectors {
		selector := &eventSource.Spec.ResourceSelectors[i]
		// 1. Check GVK Match
		if selector.Group != gvk.Group || selector.Version != gvk.Version || selector.Kind != gvk.Kind {
			continue
		}

		// 2. Check Name Match (if specified)
		if selector.Name != "" && selector.Name != metaObj.GetName() {
			continue
		}

		// 3. Check Namespace Match (if specified)
		// Note: Empty string in selector means "all namespaces" for namespaced resources
		if selector.Namespace != "" && selector.Namespace != metaObj.GetNamespace() {
			continue
		}

		// If we reached here, the GVK, Name, and Namespace match.
		// (LabelSelectors and Lua/CEL evaluation usually happen inside the Manager)
		return true
	}

	return false
}

// canRemoveFinalizer returns true if EventSource can be removed.
// EventSource can be removed only if corresponding EventReport is
// either not found or marked as deleted and Status is set to ReportProcessed.
func (r *EventSourceReconciler) canRemoveFinalizer(ctx context.Context,
	eventSourceScope *scope.EventSourceScope) (bool, error) {

	eventReport := &libsveltosv1beta1.EventReport{}
	err := r.LocalClient.Get(ctx,
		types.NamespacedName{Namespace: r.SveltosNamespace, Name: eventSourceScope.Name()}, eventReport)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}

	if eventReport.DeletionTimestamp.IsZero() ||
		eventReport.Status.Phase == nil ||
		*eventReport.Status.Phase != libsveltosv1beta1.ReportProcessed {

		return false, nil
	}

	return true, nil
}

func (r *EventSourceReconciler) canManageFinalizer() bool {
	// Only when instances are deployed to the managed cluster, sveltos-agent
	// can manage finalizer
	return !r.IsInMgmtCluster
}

func (r *EventSourceReconciler) requeueEventSource(
	ctx context.Context, o client.Object,
) []reconcile.Request {

	logger := r.Logger.WithValues(
		"objectMapper",
		"requeueEventSource",
		"reference",
		o.GetName(),
	)

	logger.V(logs.LogVerbose).Info("reacting to configMap change")

	configMap := o.(*corev1.ConfigMap)

	eventSources := map[string]bool{}

	requests := make([]ctrl.Request, 0)
	for k := range configMap.Data {
		if mgmtagent.IsEventSourceEntry(k) {
			eventSourceName := configMap.Data[k]
			logger.V(logs.LogDebug).Info(fmt.Sprintf("requeue EventSource: %s", eventSourceName))
			requests = append(requests,
				ctrl.Request{NamespacedName: client.ObjectKey{
					Name: eventSourceName,
				}})
			eventSources[eventSourceName] = true
		}
	}

	r.Mux.Lock()
	defer r.Mux.Unlock()
	r.ManagementClusterEventSources = eventSources

	return requests
}

func (r *EventSourceReconciler) shouldIgnore(eventSource client.Object) bool {
	if shouldIgnore(eventSource, r.IsInMgmtCluster) {
		return true
	}

	if r.IsInMgmtCluster {
		r.Mux.Lock()
		defer r.Mux.Unlock()
		// When running in the management cluster, not all EventSources
		// are meant for a given cluster.
		// In the management cluster, sveltos-agent only processes EventSources
		// listed in the per-cluster ConfigMap (loaded into ManagementClusterEventSources).
		_, ok := r.ManagementClusterEventSources[eventSource.GetName()]
		// Skip EventSources not explicitly tracked for this cluster.
		return !ok
	}

	return false
}
