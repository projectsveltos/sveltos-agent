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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/pkg/errors"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
)

// EventReportReconciler reconciles a EventReport object
type EventReportReconciler struct {
	LocalClient     client.Client
	Scheme          *runtime.Scheme
	IsInMgmtCluster bool
}

//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=eventreports,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=eventreports/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=lib.projectsveltos.io,resources=eventreports/finalizers,verbs=update

func (r *EventReportReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx)
	logger.V(logs.LogDebug).Info("Reconciling")

	// Fecth the EventReport instance
	eventReport := &libsveltosv1beta1.EventReport{}
	err := r.LocalClient.Get(ctx, req.NamespacedName, eventReport)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		logger.Error(err, "Failed to fetch EventReport")
		return reconcile.Result{}, errors.Wrapf(
			err,
			"Failed to fetch EventReport %s",
			req.NamespacedName,
		)
	}

	if shouldIgnore(eventReport, r.IsInMgmtCluster) {
		return reconcile.Result{}, nil
	}

	logger.V(logs.LogDebug).Info("request to re-evaluate resource to watch")

	// Handle deleted healthCheck
	if !eventReport.DeletionTimestamp.IsZero() {
		if eventReport.Status.Phase != nil &&
			*eventReport.Status.Phase == libsveltosv1beta1.ReportProcessed {

			if controllerutil.ContainsFinalizer(eventReport, libsveltosv1beta1.EventReportFinalizer) {
				err = removeFinalizer(ctx, r.LocalClient, eventReport, libsveltosv1beta1.EventReportFinalizer,
					logger)
			}
		}
	} else {
		if !controllerutil.ContainsFinalizer(eventReport, libsveltosv1beta1.EventReportFinalizer) {
			err = addFinalizer(ctx, r.LocalClient, eventReport, libsveltosv1beta1.EventReportFinalizer,
				logger)
		}
	}

	if err != nil {
		return reconcile.Result{RequeueAfter: deleteRequeueAfter}, nil
	}

	return reconcile.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *EventReportReconciler) SetupWithManager(mgr ctrl.Manager) error {
	_, err := ctrl.NewControllerManagedBy(mgr).
		For(&libsveltosv1beta1.EventReport{}).
		Build(r)
	if err != nil {
		return errors.Wrap(err, "error creating controller")
	}

	return nil
}
