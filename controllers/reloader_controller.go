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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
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

// ReloaderReconciler reconciles a Reloader object
type ReloaderReconciler struct {
	LocalClient client.Client
	Scheme      *runtime.Scheme

	// Used to update internal maps and sets
	Mux sync.RWMutex
	// key: GVK, Value: list of Reloaders based on that GVK
	// For instance, for a Deployment, this will contain list of Reloaders
	// listing at least one Deployment
	GVKReloaders map[schema.GroupVersionKind]*libsveltosset.Set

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

	// ManagementClusterReloaders lists Reloaders within this management
	// cluster that sveltos-agent will process when running in the management
	// cluster. Although sveltos-agent monitors all Reloaders instances present
	// in the management cluster, only those explicitly included in this map are
	// actively handled.
	ManagementClusterReloaders map[string]bool
}

//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=reloaders,verbs=get;list;watch;patch
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=reloaders/finalizers,verbs=update;patch
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=reloaderreports,verbs=get;list;watch;create;delete;patch;update
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=reloaderreports/status,verbs=get;update;patch

func (r *ReloaderReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	logger := ctrl.LoggerFrom(ctx)
	logger.V(logs.LogDebug).Info("Reconciling")

	// Fecth the reloader instance
	reloader := &libsveltosv1beta1.Reloader{}
	err := r.LocalClient.Get(ctx, req.NamespacedName, reloader)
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
		logger.Error(err, "Failed to fetch reloader")
		return reconcile.Result{}, errors.Wrapf(
			err,
			"Failed to fetch reloader %s",
			req.NamespacedName,
		)
	}

	if r.shouldIgnore(reloader) {
		logger.V(logs.LogDebug).Info("ignoring it")
		return reconcile.Result{}, nil
	}

	reloaderScope, err := scope.NewReloaderScope(scope.ReloaderScopeParams{
		Client:   r.LocalClient,
		Logger:   logger,
		Reloader: reloader,
	})
	if err != nil {
		logger.Error(err, "Failed to create reloaderScope")
		return reconcile.Result{}, errors.Wrapf(
			err,
			"unable to create reloader scope for %s",
			req.NamespacedName,
		)
	}

	// Always close the scope when exiting this function so we can persist any Reloader
	// changes.
	defer func() {
		if err := reloaderScope.Close(ctx); err != nil {
			reterr = err
		}
	}()

	// Handle deleted reloader
	if !reloader.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(reloaderScope, logger), nil
	}

	// Handle non-deleted healthCheck
	return ctrl.Result{}, r.reconcileNormal(ctx, reloaderScope, logger)
}

func (r *ReloaderReconciler) reconcileDelete(reloaderScope *scope.ReloaderScope,
	logger logr.Logger,
) reconcile.Result {

	logger.V(logs.LogDebug).Info("reconcile delete")

	logger.V(logs.LogDebug).Info("remove reloader from maps")
	policyRef := getKeyFromObject(r.Scheme, reloaderScope.Reloader)
	r.cleanMaps(policyRef)

	// Queue Reloader for evaluation
	manager := getEvaluator(r.Evaluator)
	manager.EvaluateReloader(reloaderScope.Name())

	// The namespaces of this Reloader might not need a ConfigMap/Secret watcher anymore
	logger.V(logs.LogDebug).Info("request to re-evaluate resource to watch")
	manager.ReEvaluateResourceToWatch()

	// All ReloaderReport created because of this Reloader instance
	// are automatically deleted after being processed by management
	// cluster.

	if r.canManageFinalizer() {
		if controllerutil.ContainsFinalizer(reloaderScope.Reloader, libsveltosv1beta1.ReloaderFinalizer) {
			controllerutil.RemoveFinalizer(reloaderScope.Reloader, libsveltosv1beta1.ReloaderFinalizer)
		}
	}

	logger.V(logs.LogDebug).Info("reconciliation succeeded")
	return reconcile.Result{}
}

func (r *ReloaderReconciler) reconcileNormal(ctx context.Context,
	reloaderScope *scope.ReloaderScope, logger logr.Logger,
) error {

	logger.V(logs.LogDebug).Info("reconcile")

	if r.canManageFinalizer() {
		if !controllerutil.ContainsFinalizer(reloaderScope.Reloader, libsveltosv1beta1.ReloaderFinalizer) {
			if err := addFinalizer(ctx, r.LocalClient, reloaderScope.Reloader, libsveltosv1beta1.ReloaderFinalizer,
				logger); err != nil {
				logger.V(logs.LogDebug).Info("failed to update finalizer")
				return err
			}
		}
	}

	logger.V(logs.LogDebug).Info("update maps")
	r.updateMaps(reloaderScope.Reloader)

	// Queue EventSource for evaluation
	manager := getEvaluator(r.Evaluator)
	manager.EvaluateReloader(reloaderScope.Name())

	// ConfigMap/Secret watchers are started per namespace, for the namespaces targeted by
	// Reloaders (see buildListForReloaders). Without this, watchers for a new or changed
	// Reloader would only be started when some other resource requests the list of resources
	// to watch to be rebuilt.
	logger.V(logs.LogDebug).Info("request to re-evaluate resource to watch")
	manager.ReEvaluateResourceToWatch()

	logger.V(logs.LogDebug).Info("reconciliation succeeded")
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ReloaderReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Reloader contains list of Deployment/StatefulSet/DaemonSet instances
	// to reload if mounted ConfigMap/Secret changes. A watcher on ConfigMap/Secret is started
	// here. When ConfigMap/Secret changes according to ConfigMapPredicates/SecretPredicates,
	// ConfigMap/Secret is queued to be evaluated by evaluation manager. The queueing is done
	// in the Predicate itself.
	// Manager has full view of which Deployment/StatefulSet/DaemonSet instances are mounting
	// which ConfigMap instances.
	//
	// In agentless mode (IsInMgmtCluster=true), the mgr connects to the management cluster.
	// The ConfigMap watch is kept because the cache is scoped to the per-cluster ConfigMap
	// which holds the list of Reloader instances for this cluster. The Secret watch is omitted
	// because Secrets that trigger rolling upgrades live in the managed cluster; those are
	// watched via the remoteFactory informer instead (see buildListForReloaders).
	//
	// Outside agentless mode, both watches are normally kept too, for the opposite reason:
	// there is no remoteFactory there, so this cluster-wide watch is the only way to detect a
	// mount change at all. The exception is pullModeNamespaceScopingActive: namespace-scoped
	// watch mode replaces both with evaluation's own per-namespace informers (see
	// buildListForReloaders), the same mechanism agentless mode already relies on, so keeping
	// this cluster-wide watch running alongside it would both double-trigger evaluation and
	// defeat the point of scoping in the first place.
	pullModeScoped := r.pullModeNamespaceScopingActive()

	b := ctrl.NewControllerManagedBy(mgr).
		For(&libsveltosv1beta1.Reloader{})

	if r.IsInMgmtCluster || !pullModeScoped {
		b = b.Watches(&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(r.requeueReloader),
			builder.WithPredicates(
				ConfigMapPredicates(mgr.GetLogger().WithValues("predicate", "configmappredicate"), r.Evaluator,
					r.ClusterNamespace, getSourceConfigMapName(r.ClusterName, r.ClusterType)),
			),
		)
	}

	if !r.IsInMgmtCluster && !pullModeScoped {
		b = b.Watches(&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.nilHandler),
			builder.WithPredicates(
				SecretPredicates(mgr.GetLogger().WithValues("predicate", "secretpredicate"), r.Evaluator),
			),
		)
	}

	_, err := b.Build(r)
	if err != nil {
		return errors.Wrap(err, "error creating controller")
	}

	getEvaluator(r.Evaluator).RegisterReloaderMethod(r.react)

	return err
}

// pullModeNamespaceScopingActive reports whether Reloader's ConfigMap/Secret mount-change
// detection should come from evaluation's per-namespace informers (see buildListForReloaders)
// instead of this reconciler's own cluster-wide controller-runtime watch. Only meaningful
// outside agentless mode: agentless mode always uses evaluation's informers already, for an
// unrelated reason (no remoteFactory there means there is no cluster-wide watch to fall back
// to). NamespaceScopingActive reflects the watch scope (see the app package), which
// today can only be non-empty outside agentless mode when this is a pull-mode deployment.
func (r *ReloaderReconciler) pullModeNamespaceScopingActive() bool {
	return !r.IsInMgmtCluster && getEvaluator(r.Evaluator).NamespaceScopingActive()
}

func (r *ReloaderReconciler) nilHandler(
	ctx context.Context, o client.Object,
) []reconcile.Request {

	return nil
}

func (r *ReloaderReconciler) cleanMaps(reloaderRef *corev1.ObjectReference) {
	r.Mux.Lock()
	defer r.Mux.Unlock()

	for gvk := range r.GVKReloaders {
		r.GVKReloaders[gvk].Erase(reloaderRef)
	}
}

func (r *ReloaderReconciler) updateMaps(reloader *libsveltosv1beta1.Reloader) {
	currentGVKs := make(map[schema.GroupVersionKind]bool)

	for i := range reloader.Spec.ReloaderInfo {
		gvk := schema.GroupVersionKind{
			// Deployment/StatefulSet/DaemonSet are all appsv1
			Group:   appsv1.SchemeGroupVersion.Group,
			Version: appsv1.SchemeGroupVersion.Version,
			Kind:    reloader.Spec.ReloaderInfo[i].Kind,
		}

		currentGVKs[gvk] = true
	}

	policyRef := getKeyFromObject(r.Scheme, reloader)

	r.Mux.Lock()
	defer r.Mux.Unlock()

	for gvk := range r.GVKReloaders {
		if _, ok := currentGVKs[gvk]; !ok {
			r.GVKReloaders[gvk].Erase(policyRef)
		}
	}

	for gvk := range currentGVKs {
		_, ok := r.GVKReloaders[gvk]
		if !ok {
			r.GVKReloaders[gvk] = &libsveltosset.Set{}
		}
		r.GVKReloaders[gvk].Insert(policyRef)
	}
}

// react gets called when an instance of passed in gvk has been modified.
// This method queues all Reloader currently using that gvk to be evaluated.
// In agentless mode, ConfigMap and Secret events arrive from the remoteFactory (managed cluster)
// rather than the controller-runtime manager; they are handled here directly.
func (r *ReloaderReconciler) react(gvk *schema.GroupVersionKind, obj interface{}) {
	r.Mux.RLock()
	defer r.Mux.RUnlock()

	if gvk == nil {
		return
	}

	manager := getEvaluator(r.Evaluator)

	// In agentless mode, and in pull mode with namespace-scoped watch mode active, ConfigMap/
	// Secret changes arrive here from evaluation's own per-namespace informers rather than
	// this controller's Watch predicates (see pullModeNamespaceScopingActive and
	// SetupWithManager, which skips those predicates in exactly this case to avoid
	// double-triggering). Everywhere else, ConfigMapPredicates/SecretPredicates already handle
	// this directly, so this branch must not also fire there.
	if (r.IsInMgmtCluster || r.pullModeNamespaceScopingActive()) && gvk.Group == "" && gvk.Version == "v1" {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return
		}
		switch gvk.Kind {
		case "ConfigMap":
			manager.EvaluateConfigMap(u.GetNamespace(), u.GetName())
			return
		case "Secret":
			manager.EvaluateSecret(u.GetNamespace(), u.GetName())
			return
		}
	}

	if v, ok := r.GVKReloaders[*gvk]; ok {
		reloaders := v.Items()
		for i := range reloaders {
			eventSource := reloaders[i]
			manager.EvaluateReloader(eventSource.Name)
		}
	}
}

func (r *ReloaderReconciler) canManageFinalizer() bool {
	// Only when instances are deployed to the managed cluster, sveltos-agent
	// can manage finalizer
	return !r.IsInMgmtCluster
}

func (r *ReloaderReconciler) requeueReloader(_ context.Context, o client.Object) []reconcile.Request {
	logger := r.Logger.WithValues(
		"objectMapper",
		"requeueReloader",
		"reference",
		o.GetName(),
	)

	logger.V(logs.LogVerbose).Info("reacting to configMap change")

	configMap := o.(*corev1.ConfigMap)
	reloaders := map[string]bool{}

	requests := make([]ctrl.Request, 0)
	for k := range configMap.Data {
		if mgmtagent.IsReloaderEntry(k) {
			reloaderName := configMap.Data[k]
			logger.V(logs.LogDebug).Info(fmt.Sprintf("requeue Reloader: %s", reloaderName))
			requests = append(requests,
				ctrl.Request{NamespacedName: client.ObjectKey{
					Name: reloaderName,
				}})
			reloaders[reloaderName] = true
		}
	}

	r.Mux.Lock()
	defer r.Mux.Unlock()
	r.ManagementClusterReloaders = reloaders

	return requests
}

func (r *ReloaderReconciler) shouldIgnore(reloader client.Object) bool {
	if shouldIgnore(reloader, r.IsInMgmtCluster) {
		return true
	}

	if r.IsInMgmtCluster {
		r.Mux.Lock()
		defer r.Mux.Unlock()
		// When running in the management cluster, not all Reloaders
		// are meant for a given cluster.
		// In the management cluster, sveltos-agent only processes Reloaders
		// listed in the per-cluster ConfigMap (loaded into ManagementClusterReloaders).
		_, ok := r.ManagementClusterReloaders[reloader.GetName()]
		// Skip EventSources not explicitly tracked for this cluster.
		return !ok
	}

	return false
}
