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

package evaluation

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/mitchellh/mapstructure"
	lua "github.com/yuin/gopher-lua"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	sveltoslua "github.com/projectsveltos/libsveltos/lib/lua"
	"github.com/projectsveltos/libsveltos/lib/mgmtagent"
)

func getHealthReportNameInManagedCluster(healthCheckName string) string {
	return healthCheckName
}

func getHealthReportNameInManagementCluster(healthCheckName, clusterName string, clusterType libsveltosv1beta1.ClusterType) string {
	return libsveltosv1beta1.GetHealthCheckReportName(healthCheckName, clusterName, &clusterType)
}

func getHealthReportNamespaceInManagedCluster(sveltosNamespace string) string {
	return sveltosNamespace
}

func getHealthReportNamespaceInManagementCluster(clusterNamespace string) string {
	return clusterNamespace
}

type ResourceResult struct {
	// Resource identify a Kubernetes resource
	Resource *unstructured.Unstructured `json:"resource"`

	// Status is the current status of the resource
	Status libsveltosv1beta1.HealthStatus `json:"status"`

	// Message is an optional field.
	// +optional
	Message string `json:"message,omitempty"`

	// reEvaluate is an optional field. If set to true,
	// the healthCheck instance will be re-evaluated in 10 seconds
	// +optional
	ReEvaluate bool `json:"reEvaluate,omitempty"`
}

// HealthSource.EvaluateHealth will return a struct of this type
type healthStatus struct {
	// Top-level status/message returned by Lua when there are no per-resource entries
	// (e.g. when no resources matched the selector).
	Status    string           `json:"status,omitempty"`
	Message   string           `json:"message,omitempty"`
	Resources []ResourceResult `json:"resources,omitempty"`
}

// evaluateHealthChecks evaluates all healthchecks awaiting evaluation
func (m *manager) evaluateHealthChecks(ctx context.Context, wg *sync.WaitGroup) {
	var once sync.Once

	for {
		select {
		case <-ctx.Done():
			m.log.V(logs.LogInfo).Info("Context canceled. Exiting evaluation.")
			return // Exit the goroutine
		default:
			isTimeoutError := false
			const healthCheckFactor = 2
			// Sleep before next evaluation
			time.Sleep(healthCheckFactor * m.interval)

			m.log.V(logs.LogDebug).Info("Evaluating HealthChecks")
			m.mu.Lock()
			// Copy queue content. That is only operation that
			// needs to be done in a mutex protect section
			jobQueueCopy := make([]string, len(m.healthCheckJobQueue))
			i := 0
			for k := range m.healthCheckJobQueue {
				jobQueueCopy[i] = k
				i++
			}
			// Reset current queue
			m.healthCheckJobQueue = make(map[string]bool)
			m.mu.Unlock()

			failedEvaluations := make([]string, 0)

			for i := range jobQueueCopy {
				m.log.V(logs.LogDebug).Info(fmt.Sprintf("Evaluating HealthCheck %s", jobQueueCopy[i]))
				err := m.evaluateHealthCheckInstance(ctx, jobQueueCopy[i])
				if err != nil {
					m.log.V(logs.LogInfo).Error(err,
						fmt.Sprintf("failed to evaluate HealthCheck %s", jobQueueCopy[i]))
					// A report too large to be stored fails the same way on every retry. The
					// HealthCheck is evaluated again when it or the selected resources change.
					if !isRequestTooLarge(err) {
						failedEvaluations = append(failedEvaluations, jobQueueCopy[i])
					}
				}
				if isTimeout(err) {
					isTimeoutError = true
				}
			}

			// Calling this clean up here is fine, even if ConfigMap gets updated while clean up is
			// happening at next iteration everything will be in sync
			m.cleanStaleHealthReportFromCluster(ctx)

			// Re-queue all HealthChecks whose evaluation failed
			for i := range failedEvaluations {
				m.log.V(logs.LogDebug).Info(fmt.Sprintf("requeuing HealthCheck %s for evaluation", failedEvaluations[i]))
				m.EvaluateHealthCheck(failedEvaluations[i])
			}

			once.Do(func() {
				wg.Done()
			})

			// In case of timeout errors, lets be less aggressive by adding an extra 30 second sleep
			if isTimeoutError {
				const sleepTime = 30 * time.Second
				time.Sleep(sleepTime)
			}
		}
	}
}

// evaluateHealthCheckInstance evaluates healthCheck status.
// Creates (or updates if already exists) a HealthCheckReport.
func (m *manager) evaluateHealthCheckInstance(ctx context.Context, healthCheckName string) error {
	healthCheck := &libsveltosv1beta1.HealthCheck{}

	logger := m.log.WithValues("healthCheck", healthCheckName)
	logger.V(logs.LogDebug).Info("evaluating")

	err := m.localClient.Get(ctx, types.NamespacedName{Name: healthCheckName}, healthCheck)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return m.cleanHealthCheckReport(ctx, healthCheckName)
		}
		return err
	}

	if !healthCheck.DeletionTimestamp.IsZero() {
		return m.cleanHealthCheckReport(ctx, healthCheckName)
	}

	var status []libsveltosv1beta1.ResourceStatus
	status, err = m.getHealthStatus(ctx, healthCheck)
	if err != nil {
		m.patchHealthCheckReportAgentFailure(ctx, healthCheck, err)
		return err
	}

	var pending []libsveltosv1beta1.PendingResourceStatus
	status, pending, err = m.applyFlapping(ctx, healthCheck, status)
	if err != nil {
		logger.Error(err, "failed to apply flapping policy")
		return err
	}

	eventErr := m.generateEvents(ctx, healthCheck, status)

	err = m.createHealthCheckReport(ctx, healthCheck, status, pending)
	if err != nil {
		logger.Error(err, "failed to create/update HealthCheckReport")
		m.patchHealthCheckReportAgentFailureIfTooLarge(ctx, healthCheck, len(status), err)
		return err
	}

	if eventErr != nil {
		logger.Error(eventErr, "failed to generate events")
		return eventErr
	}

	if m.sendReport {
		err = m.sendHealthCheckReport(ctx, healthCheck)
		if err != nil {
			logger.Error(err, "failed to send HealthCheckReport")
			return err
		}
	}

	return nil
}

// applyFlapping applies HealthCheck.Spec.Flapping (if set) to rawStatuses.
// A resource newly found in a non-Healthy status is held back until it has been found in a
// non-Healthy status for ConsecutiveEvaluations consecutive evaluations, filtering out
// transient flapping. A resource already reported non-Healthy stays reported for as long as it
// keeps being non-Healthy, without re-earning the threshold. Recovery to Healthy is always
// immediate: a single Healthy evaluation (or the resource no longer being present in
// rawStatuses at all) drops any pending count for it.
// Returns the ResourceStatuses to write to HealthCheckReport.Spec.ResourceStatuses and the
// PendingResourceStatuses to write to HealthCheckReport.Status.PendingResourceStatuses.
// When Spec.Flapping is unset, rawStatuses is returned unchanged and pending is nil, exactly
// matching pre-Flapping behavior.
func (m *manager) applyFlapping(ctx context.Context, healthCheck *libsveltosv1beta1.HealthCheck,
	rawStatuses []libsveltosv1beta1.ResourceStatus,
) ([]libsveltosv1beta1.ResourceStatus, []libsveltosv1beta1.PendingResourceStatus, error) {

	if healthCheck.Spec.Flapping == nil {
		return rawStatuses, nil, nil
	}

	threshold := healthCheck.Spec.Flapping.ConsecutiveEvaluations

	confirmed := make(map[corev1.ObjectReference]bool)
	previousPending := make(map[corev1.ObjectReference]libsveltosv1beta1.PendingResourceStatus)

	existingReport, err := m.getHealthCheckReport(ctx, healthCheck)
	if err == nil {
		for i := range existingReport.Spec.ResourceStatuses {
			rs := existingReport.Spec.ResourceStatuses[i]
			if rs.HealthStatus != libsveltosv1beta1.HealthStatusHealthy {
				confirmed[rs.ObjectRef] = true
			}
		}
		for i := range existingReport.Status.PendingResourceStatuses {
			p := existingReport.Status.PendingResourceStatuses[i]
			previousPending[p.ObjectRef] = p
		}
	} else if !apierrors.IsNotFound(err) {
		return nil, nil, err
	}

	finalStatuses := make([]libsveltosv1beta1.ResourceStatus, 0, len(rawStatuses))
	pending := make([]libsveltosv1beta1.PendingResourceStatus, 0)

	for i := range rawStatuses {
		rs := rawStatuses[i]

		if rs.HealthStatus == libsveltosv1beta1.HealthStatusHealthy {
			// Recovery is always immediate.
			finalStatuses = append(finalStatuses, rs)
			continue
		}

		if confirmed[rs.ObjectRef] {
			// Already reported non-Healthy: stays reported without re-earning the threshold.
			finalStatuses = append(finalStatuses, rs)
			continue
		}

		count := int32(1)
		if prev, ok := previousPending[rs.ObjectRef]; ok {
			count = prev.ConsecutiveCount + 1
		}

		if count >= threshold {
			finalStatuses = append(finalStatuses, rs)
			continue
		}

		pending = append(pending, libsveltosv1beta1.PendingResourceStatus{
			ObjectRef:        rs.ObjectRef,
			HealthStatus:     rs.HealthStatus,
			Message:          rs.Message,
			ConsecutiveCount: count,
		})
	}

	if len(pending) > 0 {
		m.log.V(logs.LogDebug).Info("resources pending flapping confirmation, requeuing healthCheck for evaluation",
			"healthCheck", healthCheck.Name)
		m.EvaluateHealthCheck(healthCheck.Name)
	}

	return finalStatuses, pending, nil
}

func (m *manager) generateEvents(ctx context.Context, healthCheck *libsveltosv1beta1.HealthCheck,
	statuses []libsveltosv1beta1.ResourceStatus) error {

	logger := m.log.WithValues("healthCheck", healthCheck.Name)

	if m.eventRecorder == nil || reflect.ValueOf(m.eventRecorder).IsNil() {
		return nil
	}

	if !healthCheck.Spec.CollectResources {
		return nil
	}

	raisedEvents := make(map[corev1.ObjectReference]struct{})

	healthCheckReport, err := m.getHealthCheckReport(ctx, healthCheck)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			logger.V(logs.LogInfo).Error(err, "failed to get healthCheckReport")
			return err
		}
	} else {
		for i := range healthCheckReport.Spec.ResourceStatuses {
			rs := &healthCheckReport.Spec.ResourceStatuses[i]
			if rs.HealthStatus == libsveltosv1beta1.HealthStatusDegraded {
				raisedEvents[corev1.ObjectReference{
					Kind:      rs.ObjectRef.Kind,
					Namespace: rs.ObjectRef.Namespace,
					Name:      rs.ObjectRef.Name,
				}] = struct{}{}
			}
		}
	}

	for i := range statuses {
		if statuses[i].HealthStatus != libsveltosv1beta1.HealthStatusDegraded {
			continue
		}

		ref := corev1.ObjectReference{
			Kind:      statuses[i].ObjectRef.Kind,
			Namespace: statuses[i].ObjectRef.Namespace,
			Name:      statuses[i].ObjectRef.Name,
		}

		if _, ok := raisedEvents[ref]; ok {
			// Event was already raised. Do not raise it again
			continue
		}

		message := fmt.Sprintf("HealthCheck %s status is Degraded. Affected Resource %s %s/%s",
			healthCheck.Name, statuses[i].ObjectRef.APIVersion,
			statuses[i].ObjectRef.Namespace,
			statuses[i].ObjectRef.Name)
		message += statuses[i].Message

		var u *unstructured.Unstructured
		u, err := k8s_utils.GetUnstructured(statuses[i].Resource)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to get unstructured")
			continue
		}

		m.eventRecorder.Eventf(u, healthCheck, corev1.EventTypeWarning, "Sveltos",
			libsveltosv1beta1.HealthCheckKind, message)
	}

	return nil
}

// createHealthCheckReport creates HealthCheckReport or updates it if already exists.
func (m *manager) createHealthCheckReport(ctx context.Context, healthCheck *libsveltosv1beta1.HealthCheck,
	statuses []libsveltosv1beta1.ResourceStatus, pending []libsveltosv1beta1.PendingResourceStatus) error {

	logger := m.log.WithValues("healthCheck", healthCheck.Name)

	healthCheckReport, err := m.getHealthCheckReport(ctx, healthCheck)
	if err == nil {
		return m.updateHealthCheckReport(ctx, healthCheck, statuses, pending, healthCheckReport)
	}

	if !apierrors.IsNotFound(err) {
		m.log.Error(err, "failed to get HealthCheck")
		return err
	}

	m.log.V(logs.LogDebug).Info("creating HealthCheckReport")
	healthCheckReport = m.getHealthCheckReportReport(healthCheck.Name, statuses)
	err = m.localClient.Create(ctx, healthCheckReport)
	if err != nil {
		logger.Error(err, "failed to create healthCheckReport")
		return err
	}

	return m.updateHealthCheckReportStatus(ctx, healthCheckReport, pending)
}

func (m *manager) getHealthCheckReport(ctx context.Context, healthCheck *libsveltosv1beta1.HealthCheck,
) (*libsveltosv1beta1.HealthCheckReport, error) {

	var healthReportNamespace, healthReportName string
	if m.isInMgmtCluster {
		healthReportNamespace = getHealthReportNamespaceInManagementCluster(m.clusterNamespace)
		healthReportName = getHealthReportNameInManagementCluster(healthCheck.Name, m.clusterName, m.clusterType)
	} else {
		healthReportNamespace = getHealthReportNamespaceInManagedCluster(m.sveltosNamespace)
		healthReportName = getHealthReportNameInManagedCluster(healthCheck.Name)
	}

	healthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
	err := m.localClient.Get(ctx,
		types.NamespacedName{Namespace: healthReportNamespace, Name: healthReportName}, healthCheckReport)

	return healthCheckReport, err
}

// updateHealthCheckReport updates HealthCheckReport
func (m *manager) updateHealthCheckReport(ctx context.Context, healthCheck *libsveltosv1beta1.HealthCheck,
	status []libsveltosv1beta1.ResourceStatus, pending []libsveltosv1beta1.PendingResourceStatus,
	healthCheckReport *libsveltosv1beta1.HealthCheckReport) error {

	logger := m.log.WithValues("healthCheck", healthCheck.Name)
	logger.V(logs.LogDebug).Info("updating healthCheckReport")
	if healthCheckReport.Labels == nil {
		healthCheckReport.Labels = map[string]string{}
	}
	healthCheckReport.Labels[libsveltosv1beta1.HealthCheckNameLabel] = healthCheck.Name
	if m.isInMgmtCluster {
		healthCheckReport.Labels[libsveltosv1beta1.HealthCheckReportClusterNameLabel] = m.clusterName
		healthCheckReport.Labels[libsveltosv1beta1.HealthCheckReportClusterTypeLabel] = strings.ToLower(string(m.clusterType))
	}

	healthCheckReport.Spec.ResourceStatuses = status

	err := m.localClient.Update(ctx, healthCheckReport)
	if err != nil {
		logger.Error(err, "failed to update HealthCheckReport")
		return err
	}

	return m.updateHealthCheckReportStatus(ctx, healthCheckReport, pending)
}

// updateHealthCheckReportStatus updates HealthCheckReport Status with optimistic concurrency
func (m *manager) updateHealthCheckReportStatus(ctx context.Context, healthCheckReport *libsveltosv1beta1.HealthCheckReport,
	pending []libsveltosv1beta1.PendingResourceStatus) error {

	logger := m.log.WithValues("healthCheckReport", healthCheckReport.Name)
	logger.V(logs.LogDebug).Info("updating healthCheckReport status")

	phase := libsveltosv1beta1.ReportWaitingForDelivery

	// retry.RetryOnConflict only triggers if the error is a 409 Conflict
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Apply the change to your current local object
		healthCheckReport.Status.Phase = &phase
		healthCheckReport.Status.AgentFailureMessage = nil
		healthCheckReport.Status.PendingResourceStatuses = pending

		// Attempt the update immediately
		err := m.localClient.Status().Update(ctx, healthCheckReport)

		if err != nil {
			// If conflict (rare), fetch latest object to refresh ResourceVersion
			if apierrors.IsConflict(err) {
				logger.V(logs.LogDebug).Info("conflict: refreshing healthCheckReport version")
				return m.localClient.Get(ctx, client.ObjectKeyFromObject(healthCheckReport), healthCheckReport)
			}
			return err // Return other errors immediately
		}

		return nil // Success
	})
}

// patchHealthCheckReportAgentFailureIfTooLarge records on the HealthCheckReport status that the report
// could not be stored because it is too large. An existing HealthCheckReport (spec included) is left as
// it is, see patchHealthCheckReportAgentFailure. If there is no HealthCheckReport yet, an empty one is
// created to carry the message: nothing was ever reported for this HealthCheck, so there is no previous
// result to replace. Does nothing for any other error.
func (m *manager) patchHealthCheckReportAgentFailureIfTooLarge(ctx context.Context,
	healthCheck *libsveltosv1beta1.HealthCheck, resourceStatusesCount int, err error) {

	if !isRequestTooLarge(err) {
		return
	}

	m.createEmptyHealthCheckReportIfMissing(ctx, healthCheck)

	failure := fmt.Errorf("HealthCheckReport with %d resource statuses is too large to be stored, "+
		"narrow the HealthCheck selectors or rules: %w", resourceStatusesCount, err)
	m.patchHealthCheckReportAgentFailure(ctx, healthCheck, failure)
}

// createEmptyHealthCheckReportIfMissing creates a HealthCheckReport with no resource statuses, unless
// one already exists. Best-effort: logs and returns nothing.
func (m *manager) createEmptyHealthCheckReportIfMissing(ctx context.Context,
	healthCheck *libsveltosv1beta1.HealthCheck) {

	logger := m.log.WithValues("healthCheck", healthCheck.Name)

	_, err := m.getHealthCheckReport(ctx, healthCheck)
	if err == nil {
		return
	}
	if !apierrors.IsNotFound(err) {
		logger.Error(err, "failed to get HealthCheckReport")
		return
	}

	logger.V(logs.LogInfo).Info("creating empty HealthCheckReport to record the agent failure")
	err = m.localClient.Create(ctx, m.getHealthCheckReportReport(healthCheck.Name, nil))
	if err != nil && !apierrors.IsAlreadyExists(err) {
		logger.Error(err, "failed to create HealthCheckReport")
	}
}

// patchHealthCheckReportAgentFailure records evalErr as
// HealthCheckReport.Status.AgentFailureMessage, leaving Spec.ResourceStatuses exactly as it was
// from the last successful evaluation. Also resets Status.Phase to ReportWaitingForDelivery:
// collectors gate redelivery on Phase, and this patch is the only thing that changed, so leaving
// Phase at Processed would make the new AgentFailureMessage never actually get collected. Skips
// entirely when evalErr's message is unchanged from what's already recorded, otherwise a
// persistently-failing evaluation would reset Phase every single cycle and the management-cluster
// counterpart would keep refetching/redelivering the same unchanged report forever. Only patches
// an already-existing report; if none exists yet there is nothing to preserve, and
// createHealthCheckReport will create one on the next successful evaluation. Best-effort: logs
// and returns nothing, since evaluation has already failed and the caller's own error is what
// matters to the retry loop.
func (m *manager) patchHealthCheckReportAgentFailure(ctx context.Context,
	healthCheck *libsveltosv1beta1.HealthCheck, evalErr error) {

	logger := m.log.WithValues("healthCheck", healthCheck.Name)

	healthCheckReport, err := m.getHealthCheckReport(ctx, healthCheck)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Error(err, "failed to get HealthCheckReport to record agent failure")
		}
		return
	}

	msg := evalErr.Error()
	if samePtrString(healthCheckReport.Status.AgentFailureMessage, &msg) {
		return
	}

	phase := libsveltosv1beta1.ReportWaitingForDelivery
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		healthCheckReport.Status.AgentFailureMessage = &msg
		healthCheckReport.Status.Phase = &phase
		updateErr := m.localClient.Status().Update(ctx, healthCheckReport)
		if updateErr != nil {
			if apierrors.IsConflict(updateErr) {
				return m.localClient.Get(ctx, client.ObjectKeyFromObject(healthCheckReport), healthCheckReport)
			}
			return updateErr
		}
		return nil
	})
	if err != nil {
		logger.Error(err, "failed to record agent failure on HealthCheckReport")
	}
}

func (m *manager) cleanHealthCheckReport(ctx context.Context, healthCheckName string) error {
	var healthReportNamespace, healthReportName string
	if m.isInMgmtCluster {
		healthReportNamespace = getHealthReportNamespaceInManagementCluster(m.clusterNamespace)
		healthReportName = getHealthReportNameInManagementCluster(healthCheckName, m.clusterName, m.clusterType)
	} else {
		healthReportNamespace = getHealthReportNamespaceInManagedCluster(m.sveltosNamespace)
		healthReportName = getHealthReportNameInManagedCluster(healthCheckName)
	}

	healthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
	err := m.localClient.Get(ctx,
		types.NamespacedName{Namespace: healthReportNamespace, Name: healthReportName}, healthCheckReport)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	if !healthCheckReport.DeletionTimestamp.IsZero() {
		// if healthCheckReport is already marked for deletion
		// do nothing
		return nil
	}

	// reset status
	phase := libsveltosv1beta1.ReportWaitingForDelivery
	healthCheckReport.Status.Phase = &phase

	err = m.localClient.Status().Update(ctx, healthCheckReport)
	if err != nil {
		m.log.V(logs.LogInfo).Error(err, "failed to update status")
		return err
	}

	// Now delete it. HealthCheckReport is created with a finalizer.
	// HealthCheck Reconciler will remove finalizer only when HealthCheckReport
	// is delivered to management cluster.
	return m.localClient.Delete(ctx, healthCheckReport)
}

// getHealthStatus returns current health status.
// fetch all matching resources based on ResourceSelectors.
// For every resource matching ResourceSelectors, health is evaluated using EvaluateHealth
func (m *manager) getHealthStatus(ctx context.Context, healthCheck *libsveltosv1beta1.HealthCheck,
) ([]libsveltosv1beta1.ResourceStatus, error) {

	logger := m.log.WithValues("healthCheck", healthCheck.Name)
	// use ResourceSelectors to fetch all resources to be considered.
	resources, err := m.fetchHealthCheckResources(ctx, healthCheck)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to fetch resources")
		return nil, err
	}

	if resources == nil {
		return nil, nil
	}

	// Pass all selected resources using ResourceSelectors to EvaluateHealth
	healthStatus, err := m.getResourceHealthStatuses(resources, healthCheck.Spec.EvaluateHealth,
		healthCheck.Spec.EvaluateIndependently, healthCheck.Spec.CollectResources)
	if err != nil {
		return nil, err
	}

	if healthStatus == nil {
		return nil, nil
	}

	// When Lua returns a top-level degraded status with no per-resource entries
	// (e.g. "no deployments found"), surface it as a synthetic ResourceStatus so
	// the HealthCheckReport is not silently empty. One entry per ResourceSelector
	// so sveltosctl can show the GVK/namespace that had no matches.
	if len(healthStatus.Resources) == 0 &&
		healthStatus.Status != "" &&
		healthStatus.Status != string(libsveltosv1beta1.HealthStatusHealthy) {

		statuses := make([]libsveltosv1beta1.ResourceStatus, 0, len(healthCheck.Spec.ResourceSelectors))
		for i := range healthCheck.Spec.ResourceSelectors {
			rs := &healthCheck.Spec.ResourceSelectors[i]
			apiVersion := rs.Version
			if rs.Group != "" {
				apiVersion = rs.Group + "/" + rs.Version
			}
			statuses = append(statuses, libsveltosv1beta1.ResourceStatus{
				ObjectRef: corev1.ObjectReference{
					APIVersion: apiVersion,
					Kind:       rs.Kind,
					Namespace:  rs.Namespace,
				},
				HealthStatus: libsveltosv1beta1.HealthStatus(healthStatus.Status),
				Message:      healthStatus.Message,
			})
		}
		return statuses, nil
	}

	resourceStatuses := make([]libsveltosv1beta1.ResourceStatus, len(healthStatus.Resources))
	for i := range healthStatus.Resources {
		if healthCheck.Spec.CollectResources {
			if healthStatus.Resources[i].Resource == nil {
				logger.V(logs.LogInfo).Info("got nil resource")
				continue
			}
			tmpJson, err := healthStatus.Resources[i].Resource.MarshalJSON()
			if err != nil {
				return nil, err
			}
			resourceStatuses[i].Resource = tmpJson
		}
		resourceStatuses[i].ObjectRef.Kind = healthStatus.Resources[i].Resource.GetKind()
		resourceStatuses[i].ObjectRef.Namespace = healthStatus.Resources[i].Resource.GetNamespace()
		resourceStatuses[i].ObjectRef.Name = healthStatus.Resources[i].Resource.GetName()
		resourceStatuses[i].ObjectRef.APIVersion = healthStatus.Resources[i].Resource.GetAPIVersion()
		resourceStatuses[i].HealthStatus = healthStatus.Resources[i].Status
		resourceStatuses[i].Message = healthStatus.Resources[i].Message

		if healthStatus.Resources[i].ReEvaluate {
			logger := m.log.WithValues("healthCheck", healthCheck.Name,
				"resource", fmt.Sprintf("%s %s/%s", healthStatus.Resources[i].Resource.GetKind(),
					healthStatus.Resources[i].Resource.GetNamespace(), healthStatus.Resources[i].Resource.GetName()))
			logger.V(logs.LogDebug).Info("requeue healthCheck for evaluation")
			m.EvaluateHealthCheck(healthCheck.Name)
		}
	}

	return resourceStatuses, nil
}

// keepOnlyResourceIdentity replaces the Resource of each result with an object holding only
// apiVersion, kind, name and namespace.
// The Lua script usually returns the whole resource (resource=resource). Unless
// CollectResources is set, the agent only reads those four fields from it. Dropping
// the rest right away means the full copies do not pile up while the remaining chunks are evaluated.
func keepOnlyResourceIdentity(results []ResourceResult) {
	for i := range results {
		if results[i].Resource == nil {
			continue
		}

		identity := &unstructured.Unstructured{}
		identity.SetAPIVersion(results[i].Resource.GetAPIVersion())
		identity.SetKind(results[i].Resource.GetKind())
		identity.SetName(results[i].Resource.GetName())
		identity.SetNamespace(results[i].Resource.GetNamespace())
		results[i].Resource = identity
	}
}

// All resources selected using ResourceSelectors will be passed to EvaluateHealth.
// If collectResources is false, only the identity of each returned resource is kept
// (see keepOnlyResourceIdentity).
func (m *manager) getResourceHealthStatuses(resources []*unstructured.Unstructured,
	evaluateHealth string, canSplit, collectResources bool) (*healthStatus, error) {

	proto, err := compileLua(evaluateHealth)
	if err != nil {
		m.log.V(logs.LogInfo).Error(err, "failed to compile lua script")
		return nil, err
	}

	// If the logic cannot be split, or there are no resources to chunk,
	// process everything in one go (empty slice still runs Lua so the
	// script can report a top-level "no resources found" status).
	if !canSplit || len(resources) == 0 {
		var result *healthStatus
		result, err = m.evaluateChunkHealthStatuses(resources, proto)
		if err != nil {
			return nil, err
		}

		if result != nil && !collectResources {
			keepOnlyResourceIdentity(result.Resources)
		}

		collectGarbageIfLarge(len(resources))
		return result, nil
	}

	const chunkSize = 50
	masterResult := &healthStatus{
		Resources: make([]ResourceResult, 0, len(resources)),
	}

	for i := 0; i < len(resources); i += chunkSize {
		// Calculate the end boundary for this chunk
		end := i + chunkSize
		if end > len(resources) {
			end = len(resources)
		}

		// Create the chunk (this is a shallow slice, so it's memory efficient)
		chunk := resources[i:end]
		m.log.V(logs.LogDebug).Info("Processing chunk", "start", i, "end", end)
		chunkResult, err := m.evaluateChunkHealthStatuses(chunk, proto)
		if err != nil {
			return nil, fmt.Errorf("failed evaluating chunk [%d:%d]: %w", i, end, err)
		}

		// 4. Aggregate the results
		if chunkResult != nil && len(chunkResult.Resources) > 0 {
			if !collectResources {
				keepOnlyResourceIdentity(chunkResult.Resources)
			}
			masterResult.Resources = append(masterResult.Resources, chunkResult.Resources...)
		}
	}

	collectGarbageIfLarge(len(resources))
	return masterResult, nil
}

func (m *manager) evaluateChunkHealthStatuses(resources []*unstructured.Unstructured,
	proto *lua.FunctionProto) (*healthStatus, error) {

	// Create a new Lua state
	l := m.healthCheckLuaPool.Get().(*lua.LState)
	defer func() {
		// Clear the stack so it's fresh for the next use
		l.SetTop(0)
		// Clear the global "resources" variable to free memory
		l.SetGlobal("resources", lua.LNil)

		// No garbage collection here: a chunk produces little garbage. getResourceHealthStatuses
		// collects it once, after all chunks have been evaluated.

		// Return to pool instead of closing
		m.healthCheckLuaPool.Put(l)
	}()

	// Load the pre-compiled bytecode
	// This turns the Proto into a callable closure in this specific LState
	l.Push(l.NewFunctionFromProto(proto))

	// Execute the closure
	// This runs the top-level Lua code to define the 'evaluate' function
	if err := l.PCall(0, 0, nil); err != nil {
		m.log.V(logs.LogInfo).Error(err, "failed to initialize compiled lua script")
		return nil, err
	}

	// Create an argument table
	// Pre-allocate the table to avoid re-allocations
	argTable := l.CreateTable(len(resources), 0)

	for i := range resources {
		// 1. Convert the Go map to a Lua Table
		obj := sveltoslua.MapToTable(resources[i].UnstructuredContent())

		// 2. Set the table index (Lua indices start at 1)
		l.RawSet(argTable, lua.LNumber(i+1), obj)
	}

	l.SetGlobal("resources", argTable)

	if err := l.CallByParam(lua.P{
		Fn:      l.GetGlobal("evaluate"), // name of Lua function
		NRet:    1,                       // number of returned values
		Protect: true,                    // return err or panic
	}, argTable); err != nil {
		m.log.V(logs.LogInfo).Error(err, "failed to evaluate health for resource")
		return nil, err
	}

	lv := l.Get(-1)
	tbl, ok := lv.(*lua.LTable)
	if !ok {
		m.log.V(logs.LogInfo).Info(sveltoslua.LuaTableError)
		return nil, fmt.Errorf("%s", sveltoslua.LuaTableError)
	}

	goResult := sveltoslua.ToGoValue(tbl)

	var result healthStatus
	config := &mapstructure.DecoderConfig{
		WeaklyTypedInput: true,
		TagName:          jsonTagName,
		Result:           &result,
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			func(f reflect.Type, t reflect.Type, data interface{}) (interface{}, error) {
				if t == reflect.TypeOf(&unstructured.Unstructured{}) {
					if m, ok := data.(map[string]interface{}); ok {
						return &unstructured.Unstructured{Object: m}, nil
					}
				}
				return data, nil
			},
		),
	}

	decoder, err := mapstructure.NewDecoder(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create decoder: %w", err)
	}

	if err := decoder.Decode(goResult); err != nil {
		m.log.V(logs.LogInfo).Error(err, "failed to decode lua result into struct")
		return nil, err
	}

	return &result, nil
}

// fetchHealthCheckResources fetchs all resources matching an healthCheck
func (m *manager) fetchHealthCheckResources(ctx context.Context, healthCheck *libsveltosv1beta1.HealthCheck,
) ([]*unstructured.Unstructured, error) {

	list := []*unstructured.Unstructured{}

	saNamespace, saName := m.getServiceAccountInfo(healthCheck)
	managedClusterSANamespace, err := m.getManagedClusterServiceAccountNamespace(ctx, healthCheck, saNamespace, saName)
	if err != nil {
		return nil, err
	}
	for i := range healthCheck.Spec.ResourceSelectors {
		rs := &healthCheck.Spec.ResourceSelectors[i]
		tmpList, err := m.fetchResourcesMatchingResourceSelector(ctx, rs, saNamespace, saName,
			managedClusterSANamespace, m.log)
		if err != nil {
			return nil, err
		}
		list = append(list, tmpList...)
	}

	return list, nil
}

// getHealthCheckReport returns HealthCheckReport instance that needs to be created
func (m *manager) getHealthCheckReportReport(healthCheckName string,
	statuses []libsveltosv1beta1.ResourceStatus) *libsveltosv1beta1.HealthCheckReport {

	var healthReportNamespace, healthReportName string
	if m.isInMgmtCluster {
		healthReportNamespace = getHealthReportNamespaceInManagementCluster(m.clusterNamespace)
		healthReportName = getHealthReportNameInManagementCluster(healthCheckName, m.clusterName, m.clusterType)
	} else {
		healthReportNamespace = getHealthReportNamespaceInManagedCluster(m.sveltosNamespace)
		healthReportName = getHealthReportNameInManagedCluster(healthCheckName)
	}

	hcr := &libsveltosv1beta1.HealthCheckReport{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: healthReportNamespace,
			Name:      healthReportName,
			Labels: map[string]string{
				libsveltosv1beta1.HealthCheckNameLabel: healthCheckName,
			},
		},
		Spec: libsveltosv1beta1.HealthCheckReportSpec{
			HealthCheckName:  healthCheckName,
			ResourceStatuses: statuses,
		},
	}

	if m.isInMgmtCluster {
		hcr.Labels[libsveltosv1beta1.HealthCheckReportClusterNameLabel] = m.clusterName
		hcr.Labels[libsveltosv1beta1.HealthCheckReportClusterTypeLabel] = strings.ToLower(string(m.clusterType))
	}

	return hcr
}

// sendHealthCheckReport sends HealthCheckReport to management cluster. It also updates HealthCheckReport Status
// to processed in the managed cluster.
func (m *manager) sendHealthCheckReport(ctx context.Context, healthCheck *libsveltosv1beta1.HealthCheck) error {
	logger := m.log.WithValues("healthCheck", healthCheck.Name)

	// Health report name info in the managed cluster
	healthReportNamespace := getHealthReportNamespaceInManagedCluster(m.sveltosNamespace)
	healthReportName := getHealthReportNameInManagedCluster(healthCheck.Name)

	healthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
	err := m.localClient.Get(ctx,
		types.NamespacedName{Namespace: healthReportNamespace, Name: healthReportName}, healthCheckReport)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get healthCheck")
		return err
	}

	agentClient, err := m.getManamegentClusterClient(ctx, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get management cluster client")
		return err
	}

	logger.V(logs.LogDebug).Info("send healthCheckReport to management cluster")

	// Health report name info in the management cluster
	healthReportNamespace = getHealthReportNamespaceInManagementCluster(m.clusterNamespace)
	healthReportName = getHealthReportNameInManagementCluster(healthCheck.Name, m.clusterName, m.clusterType)

	currentHealthCheckReport := &libsveltosv1beta1.HealthCheckReport{}

	err = agentClient.Get(ctx,
		types.NamespacedName{Namespace: healthReportNamespace, Name: healthReportName},
		currentHealthCheckReport)
	if err != nil {
		if apierrors.IsNotFound(err) {
			currentHealthCheckReport.Namespace = healthReportNamespace
			currentHealthCheckReport.Name = healthReportName
			currentHealthCheckReport.Spec = healthCheckReport.Spec
			currentHealthCheckReport.Spec.ClusterNamespace = m.clusterNamespace
			currentHealthCheckReport.Spec.ClusterName = m.clusterName
			currentHealthCheckReport.Spec.ClusterType = m.clusterType
			currentHealthCheckReport.Labels = libsveltosv1beta1.GetHealthCheckReportLabels(
				healthCheck.Name, m.clusterName, &m.clusterType,
			)
			return agentClient.Create(ctx, currentHealthCheckReport)
		}
		return err
	}

	currentHealthCheckReport.Namespace = healthReportNamespace
	currentHealthCheckReport.Name = healthReportName
	currentHealthCheckReport.Spec.ClusterType = m.clusterType
	currentHealthCheckReport.Spec.ResourceStatuses = healthCheckReport.Spec.ResourceStatuses
	currentHealthCheckReport.Labels = libsveltosv1beta1.GetHealthCheckReportLabels(
		healthCheck.Name, m.clusterName, &m.clusterType,
	)

	err = agentClient.Update(ctx, currentHealthCheckReport)
	if err != nil {
		return err
	}

	phase := libsveltosv1beta1.ReportProcessed
	healthCheckReport.Status.Phase = &phase
	return m.localClient.Status().Update(ctx, healthCheckReport)
}

// cleanStaleHealthReportFromCluster removes outdated HealthReports in agentless mode.
// In agentless mode, if an ClusterHealthCheck no longer matches a cluster or references a different
// HealthCheck, the corresponding HealthReport remains even after the HealthChecks ConfigMap
// for that cluster is updated. This function addresses this by cleaning up such stale reports.
func (m *manager) cleanStaleHealthReportFromCluster(ctx context.Context) {
	if !m.isInMgmtCluster {
		return
	}

	currentHealthChecks, err := m.getCurrentHealthChecks(ctx)
	if err != nil {
		return
	}

	listOptions := []client.ListOption{
		client.InNamespace(m.clusterNamespace),
		client.MatchingLabels{
			libsveltosv1beta1.HealthCheckReportClusterNameLabel: m.clusterName,
			libsveltosv1beta1.HealthCheckReportClusterTypeLabel: strings.ToLower(string(m.clusterType)),
		},
	}

	healthCheckReportList := &libsveltosv1beta1.HealthCheckReportList{}
	err = m.localClient.List(ctx, healthCheckReportList, listOptions...)
	if err != nil {
		m.log.V(logs.LogInfo).Error(err, "failed to list HealthCheckReports")
		return
	}

	for i := range healthCheckReportList.Items {
		_, ok := currentHealthChecks[getHealthCheckFromHealthReports(&healthCheckReportList.Items[i])]
		if ok {
			continue
		}
		err = m.localClient.Delete(ctx, &healthCheckReportList.Items[i])
		if err != nil {
			m.log.V(logs.LogInfo).Error(err, "failed to delete stale HealthCheckReport")
		}
	}
}

func getHealthCheckFromHealthReports(er *libsveltosv1beta1.HealthCheckReport) string {
	lbls := er.Labels
	if lbls == nil {
		return ""
	}

	return lbls[libsveltosv1beta1.HealthCheckNameLabel]
}

// Agentless mode prevents automatic HealthChecks replication to managed clusters.
// To ensure proper evaluation, each sveltos-agent requires knowledge of the HealthChecks
// intended for its specific cluster. The healthcheck-manager component creates a ConfigMap containing
// this information. This method retrieves and returns the list of HealthChecks instances
// defined in that ConfigMap for the current cluster.
func (m *manager) getCurrentHealthChecks(ctx context.Context) (map[string]bool, error) {
	configMapNamespace := m.clusterNamespace
	configMapName := mgmtagent.GetConfigMapName(m.clusterName, m.clusterType)
	currentConfigMap := &corev1.ConfigMap{}
	err := m.localClient.Get(ctx, types.NamespacedName{Namespace: configMapNamespace, Name: configMapName}, currentConfigMap)
	if err != nil {
		m.log.V(logs.LogDebug).Info(fmt.Sprintf("failed to get configMap: %v", err))
		return nil, err
	}

	// Build map of HealthChecks currently for this cluster
	currentHealthChecks := map[string]bool{}
	for k := range currentConfigMap.Data {
		if mgmtagent.IsHealthCheckEntry(k) {
			currentHealthChecks[currentConfigMap.Data[k]] = true
		}
	}

	return currentHealthChecks, nil
}
