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
	"sync"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
	"github.com/projectsveltos/sveltos-agent/pkg/scope"
)

const (
	// classifierFinalizer is the finalizer sveltos-agent adds to the Classifier instances it processes.
	// It must differ from libsveltosv1beta1.ClassifierFinalizer, owned by classifier-manager. When the
	// management cluster is registered as a managed cluster, sveltos-agent processes the very Classifier
	// classifier-manager reconciles: sharing the finalizer would let sveltos-agent remove the one
	// classifier-manager relies on to clean up the other clusters.
	classifierFinalizer = "sveltos-agent.projectsveltos.io/classifier"
)

type Mode int64

const (
	SendReports Mode = iota
	DoNotSendReports
)

// ClassifierReconciler reconciles a Classifier object
type ClassifierReconciler struct {
	LocalClient      client.Client
	Scheme           *runtime.Scheme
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
	// key: GVK, Value: list of Classifiers based on that GVK
	GVKClassifiers map[schema.GroupVersionKind]*libsveltosset.Set
	// List of Classifier instances based on Kubernetes version
	VersionClassifiers libsveltosset.Set
}

//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=classifiers,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=classifiers/finalizers,verbs=update
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=classifierreports,verbs=get;list;create;update;delete;patch;watch
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=classifierreports/status,verbs=get;update;patch

func (r *ClassifierReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	logger := ctrl.LoggerFrom(ctx)
	logger.V(logs.LogDebug).Info("Reconciling")

	// Fecth the Classifier instance
	classifier := &libsveltosv1beta1.Classifier{}
	err := r.LocalClient.Get(ctx, req.NamespacedName, classifier)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// When resources are deployed to managed cluster, finalizer is added
			// to ensure proper cleanup. But when running in the management cluster
			// sveltos-agent does not manage finalizer, so this is needed
			classifierRef := &corev1.ObjectReference{
				Name:       req.Name,
				Kind:       libsveltosv1beta1.ClassifierKind,
				APIVersion: libsveltosv1beta1.GroupVersion.String(),
			}
			r.cleanMaps(classifierRef)
			return reconcile.Result{}, nil
		}
		logger.Error(err, "Failed to fetch Classifier")
		return reconcile.Result{}, errors.Wrapf(
			err,
			"Failed to fetch Classifier %s",
			req.NamespacedName,
		)
	}

	if shouldIgnore(classifier, r.IsInMgmtCluster) {
		return reconcile.Result{}, nil
	}

	logger.V(logs.LogDebug).Info("request to re-evaluate resource to watch")
	manager := getEvaluator(r.Evaluator)
	manager.ReEvaluateResourceToWatch()

	classifierScope, err := scope.NewClassifierScope(scope.ClassifierScopeParams{
		Client:     r.LocalClient,
		Logger:     logger,
		Classifier: classifier,
	})
	if err != nil {
		logger.Error(err, "Failed to create classifierScope")
		return reconcile.Result{}, errors.Wrapf(
			err,
			"unable to create classifier scope for %s",
			req.NamespacedName,
		)
	}

	// Always close the scope when exiting this function so we can persist any Classifier
	// changes.
	defer func() {
		if err := classifierScope.Close(ctx); err != nil {
			reterr = err
		}
	}()

	// Handle deleted classifier
	if !classifier.DeletionTimestamp.IsZero() {
		r.reconcileDelete(classifierScope, logger)
		return ctrl.Result{}, nil
	}

	// Handle non-deleted classifier
	return ctrl.Result{}, r.reconcileNormal(ctx, classifierScope, logger)
}

func (r *ClassifierReconciler) reconcileDelete(
	classifierScope *scope.ClassifierScope,
	logger logr.Logger,
) {

	logger.V(logs.LogDebug).Info("reconcile delete")

	logger.V(logs.LogDebug).Info("remove classifier from maps")
	classifierRef := getKeyFromObject(r.Scheme, classifierScope.Classifier)
	r.cleanMaps(classifierRef)

	// Queue Classifier for evaluation
	manager := getEvaluator(r.Evaluator)
	manager.EvaluateClassifier(classifierScope.Name())

	if r.canManageFinalizer() {
		// Only when classifier instances are deployed to managed cluster, sveltos-agent manages finalizer
		if controllerutil.ContainsFinalizer(classifierScope.Classifier, classifierFinalizer) {
			controllerutil.RemoveFinalizer(classifierScope.Classifier, classifierFinalizer)
		}
	}

	logger.V(logs.LogDebug).Info("reconciliation succeeded")
}

func (r *ClassifierReconciler) reconcileNormal(ctx context.Context,
	classifierScope *scope.ClassifierScope,
	logger logr.Logger,
) error {

	logger.V(logs.LogDebug).Info("reconcile")

	if r.canManageFinalizer() {
		// Only when classifier instances are deployed to managed cluster, sveltos-agent manages finalizer
		if !controllerutil.ContainsFinalizer(classifierScope.Classifier, classifierFinalizer) {
			if err := addFinalizer(ctx, r.LocalClient, classifierScope.Classifier, classifierFinalizer,
				logger); err != nil {
				logger.V(logs.LogDebug).Info("failed to update finalizer")
				return err
			}
		}
	}

	logger.V(logs.LogDebug).Info("update maps")
	r.updateMaps(classifierScope.Classifier)

	// Queue Classifier for evaluation
	manager := getEvaluator(r.Evaluator)
	manager.EvaluateClassifier(classifierScope.Name())

	logger.V(logs.LogDebug).Info("reconciliation succeeded")
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ClassifierReconciler) SetupWithManager(mgr ctrl.Manager) error {
	_, err := ctrl.NewControllerManagedBy(mgr).
		For(&libsveltosv1beta1.Classifier{}).
		Build(r)
	if err != nil {
		return errors.Wrap(err, "error creating controller")
	}

	getEvaluator(r.Evaluator).RegisterClassifierMethod(r.react)

	return nil
}

func (r *ClassifierReconciler) updateMaps(classifier *libsveltosv1beta1.Classifier) {
	r.Mux.Lock()
	defer r.Mux.Unlock()

	policyRef := getKeyFromObject(r.Scheme, classifier)

	if classifier.Spec.KubernetesVersionConstraints != nil {
		r.VersionClassifiers.Insert(policyRef)
	}

	if classifier.Spec.DeployedResourceConstraint == nil {
		return
	}

	gvks := make([]schema.GroupVersionKind, len(classifier.Spec.DeployedResourceConstraint.ResourceSelectors))
	for i := range classifier.Spec.DeployedResourceConstraint.ResourceSelectors {
		rs := &classifier.Spec.DeployedResourceConstraint.ResourceSelectors[i]
		gvk := schema.GroupVersionKind{
			Group:   rs.Group,
			Version: rs.Version,
			Kind:    rs.Kind,
		}
		gvks[i] = gvk
	}

	for i := range gvks {
		_, ok := r.GVKClassifiers[gvks[i]]
		if !ok {
			r.GVKClassifiers[gvks[i]] = &libsveltosset.Set{}
		}
		r.GVKClassifiers[gvks[i]].Insert(policyRef)
	}
}

// react gets called when an instance of passed in gvk has been modified.
// This method queues all Classifier currently using that gvk to be evaluated.
func (r *ClassifierReconciler) react(gvk *schema.GroupVersionKind, _ interface{}) {
	r.Mux.RLock()
	defer r.Mux.RUnlock()

	if gvk == nil {
		return
	}

	manager := getEvaluator(r.Evaluator)

	if v, ok := r.GVKClassifiers[*gvk]; ok {
		classifiers := v.Items()
		for i := range classifiers {
			classifier := classifiers[i]
			manager.EvaluateClassifier(classifier.Name)
		}
	}
}

func (r *ClassifierReconciler) canManageFinalizer() bool {
	// Only when instances are deployed to the managed cluster, sveltos-agent
	// can manage finalizer
	return !r.IsInMgmtCluster
}

func (r *ClassifierReconciler) cleanMaps(classifierRef *corev1.ObjectReference) {
	r.Mux.Lock()
	defer r.Mux.Unlock()

	r.VersionClassifiers.Erase(classifierRef)

	for i := range r.GVKClassifiers {
		r.GVKClassifiers[i].Erase(classifierRef)
	}
}
