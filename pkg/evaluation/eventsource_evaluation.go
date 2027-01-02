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
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/mitchellh/mapstructure"
	lua "github.com/yuin/gopher-lua"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	sveltoscel "github.com/projectsveltos/libsveltos/lib/cel"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	sveltoslua "github.com/projectsveltos/libsveltos/lib/lua"
	"github.com/projectsveltos/libsveltos/lib/mgmtagent"
	"github.com/projectsveltos/libsveltos/lib/roles"
)

func getEventReportNameInManagedCluster(eventSourceName string) string {
	return eventSourceName
}

func getEventReportNameInManagementCluster(eventSourceName, clusterName string, clusterType libsveltosv1beta1.ClusterType) string {
	return libsveltosv1beta1.GetEventReportName(eventSourceName, clusterName, &clusterType)
}

func getEventReportNamespaceInManagedCluster(sveltosNamespace string) string {
	return sveltosNamespace
}

func getEventReportNamespaceInManagementCluster(clusterNamespace string) string {
	return clusterNamespace
}

type eventMatchStatus struct {
	Matching bool   `json:"matching"`
	Message  string `json:"message"`
}

type aggregatedStatus struct {
	Resources []*unstructured.Unstructured `json:"resources,omitempty"`
	Message   string                       `json:"message"`
}

// evaluateEventSources evaluates all healthchecks awaiting evaluation
func (m *manager) evaluateEventSources(ctx context.Context, wg *sync.WaitGroup) {
	var once sync.Once

	for {
		select {
		case <-ctx.Done():
			m.log.V(logs.LogInfo).Info("Context canceled. Exiting evaluation.")
			return // Exit the goroutine
		default:
			isTimeoutError := false
			// Sleep before next evaluation
			time.Sleep(m.interval)

			m.log.V(logs.LogDebug).Info("Evaluating EventSources")
			m.mu.Lock()
			// Copy queue content. That is only operation that
			// needs to be done in a mutex protect section
			jobQueueCopy := make([]string, len(m.eventSourceJobQueue))
			i := 0
			for k := range m.eventSourceJobQueue {
				jobQueueCopy[i] = k
				i++
			}
			// Reset current queue
			m.eventSourceJobQueue = make(map[string]bool)
			m.mu.Unlock()

			failedEvaluations := make([]string, 0)

			for i := range jobQueueCopy {
				m.log.V(logs.LogDebug).Info(fmt.Sprintf("Evaluating EventSource %s", jobQueueCopy[i]))
				err := m.evaluateEventSourceInstance(ctx, jobQueueCopy[i])
				if err != nil {
					m.log.V(logs.LogInfo).Error(err,
						fmt.Sprintf("failed to evaluate EventSource %s", jobQueueCopy[i]))
					// A report too large to be stored fails the same way on every retry. The
					// EventSource is evaluated again when it or the selected resources change.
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
			m.cleanStaleEventReportFromCluster(ctx)

			// Re-queue all EventSources whose evaluation failed
			for i := range failedEvaluations {
				m.log.V(logs.LogDebug).Info(fmt.Sprintf("requeuing EventSource %s for evaluation", failedEvaluations[i]))
				m.EvaluateEventSource(failedEvaluations[i])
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

// evaluateEventSourceInstance evaluates event status.
// Creates (or updates if already exists) a EventReport.
func (m *manager) evaluateEventSourceInstance(ctx context.Context, eventName string) error {
	event := &libsveltosv1beta1.EventSource{}

	logger := m.log.WithValues("eventSource", eventName)
	logger.V(logs.LogDebug).Info("evaluating")

	err := m.localClient.Get(ctx, types.NamespacedName{Name: eventName}, event)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return m.cleanEventReport(ctx, eventName)
		}
		return err
	}

	if !event.DeletionTimestamp.IsZero() {
		return m.cleanEventReport(ctx, eventName)
	}

	var matchingResources []corev1.ObjectReference
	var collectedResources []unstructured.Unstructured
	matchingResources, collectedResources, err = m.getEventMatchingResources(ctx, event, logger)
	if err != nil {
		m.patchEventReportAgentFailure(ctx, eventName, err)
		return err
	}

	if collectedResources == nil || len(matchingResources) == 0 {
		err = m.createEventReport(ctx, event, matchingResources, nil, nil)
		if err != nil {
			logger.Error(err, "failed to create/update EventReport")
			m.patchEventReportAgentFailureIfTooLarge(ctx, eventName, len(matchingResources), err)
			return err
		}
	} else {
		var jsonResources []byte
		jsonResources, err = m.marshalSliceOfUnstructured(collectedResources)
		if err != nil {
			return err
		}

		err = m.createEventReport(ctx, event, matchingResources, jsonResources, nil)
		if err != nil {
			logger.Error(err, "failed to create/update EventReport")
			m.patchEventReportAgentFailureIfTooLarge(ctx, eventName, len(matchingResources), err)
			return err
		}
	}

	if m.sendReport {
		err = m.sendEventReport(ctx, event)
		if err != nil {
			logger.Error(err, "failed to send EventReport")
			return err
		}
	}

	return nil
}

// createEventReport creates EventReport or updates it if already exists.
func (m *manager) createEventReport(ctx context.Context, event *libsveltosv1beta1.EventSource,
	matchinResources []corev1.ObjectReference, jsonResources []byte, cloudEvent []byte) error {

	logger := m.log.WithValues("event", event.Name)

	var eventReportNamespace, eventReportName string
	if m.isInMgmtCluster {
		eventReportNamespace = getEventReportNamespaceInManagementCluster(m.clusterNamespace)
		eventReportName = getEventReportNameInManagementCluster(event.Name, m.clusterName, m.clusterType)
	} else {
		eventReportNamespace = getEventReportNamespaceInManagedCluster(m.sveltosNamespace)
		eventReportName = getEventReportNameInManagedCluster(event.Name)
	}

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		eventReport := &libsveltosv1beta1.EventReport{}
		err := m.localClient.Get(ctx,
			types.NamespacedName{Namespace: eventReportNamespace, Name: eventReportName}, eventReport)
		if err == nil {
			return m.updateEventReport(ctx, event, matchinResources, jsonResources, cloudEvent, eventReport)
		}

		if err != nil && !apierrors.IsNotFound(err) {
			m.log.Error(err, "failed to get EventReport")
			return err
		}

		m.log.V(logs.LogDebug).Info("creating EventReport")
		eventReport = m.getEventReport(event.Name, matchinResources, jsonResources, cloudEvent)
		err = m.localClient.Create(ctx, eventReport)
		if err != nil {
			logger.Error(err, "failed to create eventReport")
			return err
		}

		return m.updateEventReportStatus(ctx, eventReport)
	})
	return err
}

// updateEventReport updates EventReport
func (m *manager) updateEventReport(ctx context.Context, event *libsveltosv1beta1.EventSource,
	matchinResources []corev1.ObjectReference, jsonResources []byte, cloudEvent []byte,
	eventReport *libsveltosv1beta1.EventReport) error {

	logger := m.log.WithValues("event", event.Name)
	if cloudEvent == nil && jsonResources == nil {
		// MatchingResources are sorted. If we are simmply collecting matchinResources
		// (collectResource is false and no cloudEvents) do not update eventReport if
		// nothing has changed. Do not skip while a failure message is recorded: updating is
		// what clears it, even when the matching resources are the ones already stored.
		hasFailure := eventReport.Status.AgentFailureMessage != nil
		if !hasFailure && reflect.DeepEqual(matchinResources, eventReport.Spec.MatchingResources) {
			logger.V(logs.LogDebug).Info("skipping eventReport update")
			return nil
		}
	}

	logger.V(logs.LogDebug).Info("updating eventReport")

	if eventReport.Labels == nil {
		eventReport.Labels = map[string]string{}
	}
	eventReport.Labels[libsveltosv1beta1.EventSourceNameLabel] = event.Name
	if m.isInMgmtCluster {
		eventReport.Labels[libsveltosv1beta1.EventReportClusterNameLabel] = m.clusterName
		eventReport.Labels[libsveltosv1beta1.EventReportClusterTypeLabel] = strings.ToLower(string(m.clusterType))
	}
	if matchinResources != nil {
		eventReport.Spec.MatchingResources = matchinResources
		eventReport.Spec.Resources = jsonResources
	}
	if cloudEvent != nil {
		eventReport.Spec.CloudEvents = append(eventReport.Spec.CloudEvents, cloudEvent)
	}

	err := m.localClient.Update(ctx, eventReport)
	if err != nil {
		logger.Error(err, "failed to update EventReport")
		return err
	}

	return m.updateEventReportStatus(ctx, eventReport)
}

// updateEventReportStatus updates EventReport Status by marking Phase as ReportWaitingForDelivery
func (m *manager) updateEventReportStatus(ctx context.Context,
	eventReport *libsveltosv1beta1.EventReport) error {

	logger := m.log.WithValues("eventReport", eventReport.Name)
	logger.V(logs.LogDebug).Info("updating eventReport status")

	phase := libsveltosv1beta1.ReportWaitingForDelivery

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Try the update with whatever version of eventReport you currently have
		eventReport.Status.Phase = &phase
		eventReport.Status.AgentFailureMessage = nil
		updateErr := m.localClient.Status().Update(ctx, eventReport)

		if updateErr != nil {
			// If it's a conflict, fetch the LATEST version so the NEXT
			// loop iteration has the correct ResourceVersion.
			if apierrors.IsConflict(updateErr) {
				logger.V(logs.LogDebug).Info("Conflict detected, fetching latest version")
				return m.localClient.Get(ctx, client.ObjectKeyFromObject(eventReport), eventReport)
			}
			return updateErr // Return other errors immediately
		}
		return nil // Success!
	})
}

// patchEventReportAgentFailureIfTooLarge records on the EventReport status that the report could not be
// stored because it is too large. An existing EventReport (spec included) is left as it is, see
// patchEventReportAgentFailure. If there is no EventReport yet, an empty one is created to carry the
// message: nothing was ever reported for this EventSource, so event-manager has no ClusterProfiles
// to remove because of it. Does nothing for any other error.
func (m *manager) patchEventReportAgentFailureIfTooLarge(ctx context.Context, eventName string,
	matchingResourcesCount int, err error) {

	if !isRequestTooLarge(err) {
		return
	}

	m.createEmptyEventReportIfMissing(ctx, eventName)

	failure := fmt.Errorf("EventReport with %d matching resources is too large to be stored, "+
		"narrow the EventSource selectors or rules: %w", matchingResourcesCount, err)
	m.patchEventReportAgentFailure(ctx, eventName, failure)
}

// createEmptyEventReportIfMissing creates an EventReport with no matching resources, unless one
// already exists. Best-effort: logs and returns nothing.
func (m *manager) createEmptyEventReportIfMissing(ctx context.Context, eventName string) {
	logger := m.log.WithValues("event", eventName)

	eventReport := m.getEventReport(eventName, nil, nil, nil)
	err := m.localClient.Get(ctx, client.ObjectKeyFromObject(eventReport), &libsveltosv1beta1.EventReport{})
	if err == nil {
		return
	}
	if !apierrors.IsNotFound(err) {
		logger.Error(err, "failed to get EventReport")
		return
	}

	logger.V(logs.LogInfo).Info("creating empty EventReport to record the agent failure")
	err = m.localClient.Create(ctx, eventReport)
	if err != nil && !apierrors.IsAlreadyExists(err) {
		logger.Error(err, "failed to create EventReport")
	}
}

// patchEventReportAgentFailure records evalErr as EventReport.Status.AgentFailureMessage, leaving
// Spec.MatchingResources/Spec.Resources/Spec.CloudEvents exactly as they were from the last
// successful evaluation: event-manager's hasMatchingResources reads Spec directly, so a report
// left untouched here keeps it acting on the last known-good result instead of a false empty
// match (which would otherwise remove ClusterProfiles derived from this EventSource). Also
// resets Status.Phase to ReportWaitingForDelivery: collectors gate redelivery on Phase (e.g.
// sveltos-applier's shouldReprocess in pull mode, event-manager's own shouldReprocess in
// agentless mode), and this patch is the only thing that changed, so leaving Phase at Processed
// would make the new AgentFailureMessage never actually get collected. Skips entirely when
// evalErr's message is unchanged from what's already recorded, otherwise a persistently-failing
// evaluation would reset Phase every single cycle and the management-cluster counterpart would
// keep refetching/redelivering the same unchanged report forever. Only patches an
// already-existing report; if none exists yet there is nothing to preserve, and createEventReport
// will create one on the next successful evaluation. Best-effort: logs and returns nothing, since
// evaluation has already failed and the caller's own error is what matters to the retry loop.
func (m *manager) patchEventReportAgentFailure(ctx context.Context, eventName string, evalErr error) {
	var eventReportNamespace, eventReportName string
	if m.isInMgmtCluster {
		eventReportNamespace = getEventReportNamespaceInManagementCluster(m.clusterNamespace)
		eventReportName = getEventReportNameInManagementCluster(eventName, m.clusterName, m.clusterType)
	} else {
		eventReportNamespace = getEventReportNamespaceInManagedCluster(m.sveltosNamespace)
		eventReportName = getEventReportNameInManagedCluster(eventName)
	}

	logger := m.log.WithValues("event", eventName)

	eventReport := &libsveltosv1beta1.EventReport{}
	err := m.localClient.Get(ctx,
		types.NamespacedName{Namespace: eventReportNamespace, Name: eventReportName}, eventReport)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Error(err, "failed to get EventReport to record agent failure")
		}
		return
	}

	msg := evalErr.Error()
	if samePtrString(eventReport.Status.AgentFailureMessage, &msg) {
		return
	}

	phase := libsveltosv1beta1.ReportWaitingForDelivery
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		eventReport.Status.AgentFailureMessage = &msg
		eventReport.Status.Phase = &phase
		updateErr := m.localClient.Status().Update(ctx, eventReport)
		if updateErr != nil {
			if apierrors.IsConflict(updateErr) {
				return m.localClient.Get(ctx, client.ObjectKeyFromObject(eventReport), eventReport)
			}
			return updateErr
		}
		return nil
	})
	if err != nil {
		logger.Error(err, "failed to record agent failure on EventReport")
	}
}

func (m *manager) cleanEventReport(ctx context.Context, eventName string) error {
	var eventReportNamespace, eventReportName string
	if m.isInMgmtCluster {
		eventReportNamespace = getEventReportNamespaceInManagementCluster(m.clusterNamespace)
		eventReportName = getEventReportNameInManagementCluster(eventName, m.clusterName, m.clusterType)
	} else {
		eventReportNamespace = getEventReportNamespaceInManagedCluster(m.sveltosNamespace)
		eventReportName = getEventReportNameInManagedCluster(eventName)
	}

	eventReport := &libsveltosv1beta1.EventReport{}
	err := m.localClient.Get(ctx,
		types.NamespacedName{Namespace: eventReportNamespace, Name: eventReportName}, eventReport)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	if !eventReport.DeletionTimestamp.IsZero() {
		// if eventReport is already marked for deletion
		// do nothing
		return nil
	}

	// reset status
	phase := libsveltosv1beta1.ReportWaitingForDelivery
	eventReport.Status.Phase = &phase

	err = m.localClient.Status().Update(ctx, eventReport)
	if err != nil {
		m.log.V(logs.LogInfo).Error(err, "failed to update status")
		return err
	}

	// Now delete it. EventReport is created with a finalizer.
	// Reconciler will remove finalizer only when EventReport is delivered to management cluster.
	return m.localClient.Delete(ctx, eventReport)
}

// getEventMatchingResources returns resources matching EventSource.
func (m *manager) getEventMatchingResources(ctx context.Context, event *libsveltosv1beta1.EventSource,
	logger logr.Logger) ([]corev1.ObjectReference, []unstructured.Unstructured, error) {

	resources, err := m.fetchResourcesMatchingEventSource(ctx, event, logger)
	if err != nil {
		m.log.V(logs.LogInfo).Error(err, "failed to fetch resources")
		return nil, nil, err
	}

	if resources == nil {
		return []corev1.ObjectReference{}, nil, nil
	}

	count := len(resources)
	matchingResources := make([]corev1.ObjectReference, count)

	var collectedResources []unstructured.Unstructured
	if event.Spec.CollectResources {
		collectedResources = make([]unstructured.Unstructured, count)
	}

	for i := range resources {
		matchingResources[i] = corev1.ObjectReference{
			Namespace:  resources[i].GetNamespace(),
			Name:       resources[i].GetName(),
			Kind:       resources[i].GetKind(),
			APIVersion: resources[i].GetAPIVersion(),
		}

		if event.Spec.CollectResources {
			res := resources[i].DeepCopy()
			if m.discardManagedFields {
				unstructured.RemoveNestedField(res.Object, "metadata", "managedFields")
			}
			collectedResources[i] = *res
		}
	}

	sort.Slice(matchingResources, func(i, j int) bool {
		return matchingResources[i].Name < matchingResources[j].Name // or your custom logic
	})

	return matchingResources, collectedResources, nil
}

func (m *manager) isMatchForEventSource(resource *unstructured.Unstructured, l *lua.LState,
	logger logr.Logger) (bool, error) {

	if l == nil {
		return true, nil
	}

	defer func() {
		l.SetTop(0)
		l.SetGlobal("obj", lua.LNil)
	}()

	obj := sveltoslua.MapToTable(resource.UnstructuredContent())

	l.SetGlobal("obj", obj)

	if err := l.CallByParam(lua.P{
		Fn:      l.GetGlobal("evaluate"), // name of Lua function
		NRet:    1,                       // number of returned values
		Protect: true,                    // return err or panic
	}, obj); err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to evaluate health for resource")
		return false, err
	}

	lv := l.Get(-1)
	tbl, ok := lv.(*lua.LTable)
	if !ok {
		logger.V(logs.LogInfo).Info(sveltoslua.LuaTableError)
		return false, fmt.Errorf("%s", sveltoslua.LuaTableError)
	}

	goResult := sveltoslua.ToGoValue(tbl)

	var result eventMatchStatus
	decoderConfig := &mapstructure.DecoderConfig{
		TagName: "json", // Respects your existing json struct tags
		Result:  &result,
	}

	decoder, err := mapstructure.NewDecoder(decoderConfig)
	if err != nil {
		return false, fmt.Errorf("failed to create decoder: %w", err)
	}

	if err := decoder.Decode(goResult); err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to decode lua result")
		return false, err
	}

	if result.Message != "" {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("message: %s", result.Message))
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("is a match: %t", result.Matching))

	return result.Matching, nil
}

// fetchResourcesMatchingEventSource fetchs all resources matching an event
func (m *manager) fetchResourcesMatchingEventSource(ctx context.Context,
	event *libsveltosv1beta1.EventSource, logger logr.Logger) ([]*unstructured.Unstructured, error) {

	saNamespace, saName := m.getServiceAccountInfo(event)
	managedClusterSANamespace, err := m.getManagedClusterServiceAccountNamespace(ctx, event, saNamespace, saName)
	if err != nil {
		return nil, err
	}
	list := []*unstructured.Unstructured{}
	for i := range event.Spec.ResourceSelectors {
		rs := &event.Spec.ResourceSelectors[i]
		tmpList, err := m.fetchResourcesMatchingResourceSelector(ctx, rs, saNamespace, saName,
			managedClusterSANamespace, logger)
		if err != nil {
			return nil, err
		}

		list = append(list, tmpList...)
	}

	if event.Spec.AggregatedSelection != "" {
		return m.aggregatedSelection(event.Spec.AggregatedSelection, list, logger)
	}

	return list, nil
}

func (m *manager) aggregatedSelection(luaScript string, resources []*unstructured.Unstructured,
	logger logr.Logger) ([]*unstructured.Unstructured, error) {

	if luaScript == "" {
		return resources, nil
	}

	// Create a new Lua state
	l := m.eventSourceLuaPool.Get().(*lua.LState)
	defer func() {
		// Clear the stack so it's fresh for the next use
		l.SetTop(0)
		// Clear the global "resources" variable to free memory
		l.SetGlobal("resources", lua.LNil)

		// One collection for the whole evaluation, and only if many objects went through Lua
		collectGarbageIfLarge(len(resources))

		// Return to pool instead of closing
		m.eventSourceLuaPool.Put(l)
	}()

	// Load the Lua script
	if err := l.DoString(luaScript); err != nil {
		logger.V(logs.LogInfo).Error(err, "doString failed")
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
		logger.V(logs.LogInfo).Info(fmt.Sprintf("failed to call evaluate function: %s", err.Error()))
		return nil, err
	}

	lv := l.Get(-1)
	tbl, ok := lv.(*lua.LTable)
	if !ok {
		logger.V(logs.LogInfo).Info(sveltoslua.LuaTableError)
		return nil, fmt.Errorf("%s", sveltoslua.LuaTableError)
	}

	goResult := sveltoslua.ToGoValue(tbl)
	resultJson, err := json.Marshal(goResult)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to marshal result")
		return nil, err
	}

	var result aggregatedStatus
	err = json.Unmarshal(resultJson, &result)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to marshal result")
		return nil, err
	}

	if result.Message != "" {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("message: %s", result.Message))
	}

	for i := range result.Resources {
		l := logger.WithValues("resource", fmt.Sprintf("%s:%s/%s",
			result.Resources[i].GetKind(), result.Resources[i].GetNamespace(), result.Resources[i].GetName()))
		l.Info("found a match")
	}

	return result.Resources, nil
}

// calculateLabelSelector combines custom LabelFilters and a standard metav1.LabelSelector
// into a single string selector. If both are present, they are logically ANDed.
func calculateLabelSelector(resourceSelector *libsveltosv1beta1.ResourceSelector) (labels.Selector, error) {
	labelFilter := ""

	// 1. Process custom LabelFilters
	if len(resourceSelector.LabelFilters) > 0 {
		// NOTE: Assuming the logic for addLabelFilters is similar to the snippet provided previously.
		// I'm reproducing the logic here for completeness. You might use a helper function in your actual code.
		for i := range resourceSelector.LabelFilters {
			if labelFilter != "" {
				labelFilter += ","
			}
			f := resourceSelector.LabelFilters[i]
			switch f.Operation {
			case libsveltosv1beta1.OperationEqual:
				labelFilter += fmt.Sprintf("%s=%s", f.Key, f.Value)
			case libsveltosv1beta1.OperationDifferent:
				labelFilter += fmt.Sprintf("%s!=%s", f.Key, f.Value)
			case libsveltosv1beta1.OperationHas:
				labelFilter += f.Key
			case libsveltosv1beta1.OperationDoesNotHave:
				labelFilter += fmt.Sprintf("!%s", f.Key)
			}
		}
	}

	// 2. Process standard metav1.LabelSelector
	if resourceSelector.Selector != nil {
		selector, err := metav1.LabelSelectorAsSelector(resourceSelector.Selector)
		if err != nil {
			return nil, fmt.Errorf("failed to convert Selector to internal selector: %w", err)
		}

		selectorString := selector.String()
		if selectorString != "" {
			if labelFilter != "" {
				// Combine existing labelFilter with the new selector (comma means AND)
				labelFilter += "," + selectorString
			} else {
				labelFilter = selectorString
			}
		}
	}

	// Convert string to labels.Selector
	if labelFilter == "" {
		return labels.Everything(), nil
	}

	selector, err := labels.Parse(labelFilter)
	if err != nil {
		return nil, fmt.Errorf("failed to parse label selector '%s': %w", labelFilter, err)
	}

	return selector, nil
}

// getDcInformers returns the informer(s) backing resourceSelector's GVK. More than one when
// namespace-scoped watch mode is active and resourceSelector.Namespace is empty (see
// watchKeysForResourceSelector): data for a "match anywhere within scopedNamespaces" selector is
// then split across one per-namespace informer per configured namespace instead of one
// cluster-wide informer, mirroring exactly how startWatcher registered them -- reading from the
// cluster-wide informer in that case would just find an empty, never-populated cache.
//
// Returns an explicit error, rather than silently zero informers, when resourceSelector.Namespace
// is set but outside the configured --watch-namespaces: watchKeysForResourceSelector itself
// refuses to watch that namespace at all (see its own doc comment), so falling through to "zero
// informers, zero resources" here would misreport a real misconfiguration as a genuine empty
// match. Callers propagate this error up to evaluation, which (via patch*ReportAgentFailure)
// records it as AgentFailureMessage instead of silently leaving Spec at a false empty result.
func (m *manager) getDcInformers(resourceSelector *libsveltosv1beta1.ResourceSelector,
) ([]informers.GenericInformer, error) {

	if m.resourceSelectorNamespaceOutOfScope(resourceSelector.Namespace) {
		return nil, fmt.Errorf("namespace %q is not one of the configured --watch-namespaces",
			resourceSelector.Namespace)
	}

	gvk := schema.GroupVersionKind{
		Group:   resourceSelector.Group,
		Version: resourceSelector.Version,
		Kind:    resourceSelector.Kind,
	}

	keys := m.watchKeysForResourceSelector(gvk, resourceSelector.Namespace)

	result := make([]informers.GenericInformer, 0, len(keys))
	for i := range keys {
		dcinformer, ok := m.getKeyInformer(keys[i])
		if !ok {
			// No watcher for this key. Either the GVK is not installed in the cluster, so
			// there is nothing to return, or its watcher has not been started yet and the
			// evaluation has to be retried.
			_, err := m.remoteMapper.RESTMapping(keys[i].gvk.GroupKind(), keys[i].gvk.Version)
			if meta.IsNoMatchError(err) {
				continue
			}
			return nil, fmt.Errorf("watcher for %s not started yet", keys[i].String())
		}

		result = append(result, dcinformer)
	}

	return result, nil
}

// listFromInformer lists objects from the informer cache for the given resource selector.
// Returns an error if the informer has not yet completed its initial sync.
func (m *manager) listFromInformer(dcinformer informers.GenericInformer,
	resourceSelector *libsveltosv1beta1.ResourceSelector,
	logger logr.Logger) ([]runtime.Object, error) {

	if !dcinformer.Informer().HasSynced() {
		logger.V(logs.LogInfo).Info("informer not yet synced, will retry")
		return nil, errors.New("informer not yet synced")
	}

	labelSelector, err := calculateLabelSelector(resourceSelector)
	if err != nil {
		return nil, err
	}

	lister := dcinformer.Lister()
	var objects []runtime.Object
	if resourceSelector.Namespace != "" {
		objects, err = lister.ByNamespace(resourceSelector.Namespace).List(labelSelector)
	} else {
		objects, err = lister.List(labelSelector)
	}
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to list from cache")
		return nil, err
	}
	return objects, nil
}

// fetchResourcesMatchingResourceSelector fetchs all resources matching an event
// Those resources are *always* in the managed cluster. remoteConfig points to the managed
// cluster always, irrespective of where sveltos-agent is running
func (m *manager) fetchResourcesMatchingResourceSelector(ctx context.Context,
	resourceSelector *libsveltosv1beta1.ResourceSelector, saNamespace, saName, managedClusterSANamespace string,
	logger logr.Logger) ([]*unstructured.Unstructured, error) {

	if saName != "" {
		return m.impersonateAndFetchResourcesMatchingResourceSelector(ctx, resourceSelector,
			saNamespace, saName, managedClusterSANamespace, logger)
	}

	if !m.factoryStarted {
		logger.V(logs.LogDebug).Info(factoryError)
		return nil, errors.New(factoryError)
	}

	dcinformers, err := m.getDcInformers(resourceSelector)
	if err != nil {
		return nil, err
	} else if len(dcinformers) == 0 {
		return nil, nil
	}

	var objects []runtime.Object
	for i := range dcinformers {
		tmp, err := m.listFromInformer(dcinformers[i], resourceSelector, logger)
		if err != nil {
			return nil, err
		}
		objects = append(objects, tmp...)
	}

	var l *lua.LState
	if resourceSelector.Evaluate != "" {
		l = m.eventSourceLuaPool.Get().(*lua.LState)

		defer func() {
			l.SetTop(0)
			l.SetGlobal("obj", lua.LNil)
			// One collection for the whole evaluation, and only if many objects went through Lua
			collectGarbageIfLarge(len(objects))

			m.eventSourceLuaPool.Put(l)
		}()

		if err := l.DoString(resourceSelector.Evaluate); err != nil {
			m.log.V(logs.LogInfo).Error(err, "doString failed")
			return nil, err
		}
	}

	// Convert runtime.Object to *unstructured.Unstructured and filter
	matches := make([]*unstructured.Unstructured, 0, len(objects))
	for i := range objects {
		u, ok := objects[i].(*unstructured.Unstructured)
		if !ok {
			continue
		}

		// Skip deleting resources, unless the ResourceSelector opted in to include them
		if !resourceSelector.IncludeDeletingResources && !u.GetDeletionTimestamp().IsZero() {
			continue
		}

		// Apply name filter
		if resourceSelector.Name != "" && u.GetName() != resourceSelector.Name {
			continue
		}

		// Apply custom match logic
		isMatch, err := m.isMatch(u, resourceSelector, l, logger)
		if err != nil {
			logger.V(logs.LogDebug).Info("match check failed", "error", err)
			continue
		}

		if isMatch {
			matches = append(matches, u)
		}
	}

	return matches, nil
}

func (m *manager) isMatch(u *unstructured.Unstructured, rs *libsveltosv1beta1.ResourceSelector,
	l *lua.LState, logger logr.Logger) (bool, error) {

	isMatch, err := sveltoscel.EvaluateRules(u, rs.EvaluateCEL, logger)
	if err != nil {
		return false, err
	}

	if isMatch {
		return true, nil
	}

	if rs.EvaluateCEL != nil && rs.Evaluate == "" {
		// Before CEL/CUE, Sveltos behavior was for a resource to be a match if Evaluate was empty
		// If CEL rules or CUE rules are present and Lua is not defined, treat as non-match (new behavior)
		return false, nil
	}

	return m.isMatchForEventSource(u, l, logger)
}

// impersonateAndFetchResourcesMatchingResourceSelector fetchs all resources matching an event
// Those resources are *always* in the managed cluster. remoteConfig points to the managed
// cluster always, irrespective of where sveltos-agent is running
func (m *manager) impersonateAndFetchResourcesMatchingResourceSelector(ctx context.Context,
	resourceSelector *libsveltosv1beta1.ResourceSelector, saNamespace, saName, managedClusterSANamespace string,
	logger logr.Logger) ([]*unstructured.Unstructured, error) {

	gvk := schema.GroupVersionKind{
		Group:   resourceSelector.Group,
		Version: resourceSelector.Version,
		Kind:    resourceSelector.Kind,
	}

	// The mapper of the managed cluster is shared by all evaluations: asking the cluster for all its API
	// resources each time would be slow, and a copy of them is garbage for each evaluation
	mapper := m.getRemoteMapper()
	if mapper == nil {
		logger.V(logs.LogDebug).Info(factoryError)
		return nil, errors.New(factoryError)
	}

	mapping, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}

	resourceId := schema.GroupVersionResource{
		Group:    gvk.Group,
		Version:  gvk.Version,
		Resource: mapping.Resource.Resource,
	}

	options := metav1.ListOptions{}

	// Calculate the combined label selector from both LabelFilters and Selector
	labelSelector, err := calculateLabelSelector(resourceSelector)
	if err != nil {
		return nil, err
	}

	if !labelSelector.Empty() {
		options.LabelSelector = labelSelector.String()
	}

	listInNamespace := shouldListInNamespace(resourceSelector, mapping)
	if resourceSelector.Namespace != "" && !listInNamespace {
		options.FieldSelector += fmt.Sprintf("metadata.namespace=%s", resourceSelector.Namespace)
	}

	if resourceSelector.Name != "" {
		if options.FieldSelector != "" {
			options.FieldSelector += ","
		}
		options.FieldSelector += fmt.Sprintf("metadata.name=%s", resourceSelector.Name)
	}

	currentConfig := m.getConfigWithImpersonation(saNamespace, saName, managedClusterSANamespace)

	d := dynamic.NewForConfigOrDie(currentConfig)
	var list *unstructured.UnstructuredList
	list, err = getResourceInterface(d, resourceId, resourceSelector.Namespace, listInNamespace).List(ctx, options)
	if err != nil {
		return nil, err
	}

	m.log.V(logs.LogDebug).Info(fmt.Sprintf("found %d resources", len(list.Items)))

	var l *lua.LState
	if resourceSelector.Evaluate != "" {
		l = m.eventSourceLuaPool.Get().(*lua.LState)
		if err := l.DoString(resourceSelector.Evaluate); err != nil {
			m.log.V(logs.LogInfo).Error(err, "doString failed")
			return nil, err
		}
	}

	resources := []*unstructured.Unstructured{}
	for i := range list.Items {
		resource := &list.Items[i]
		isMatch, err := m.isUnstructuredAMatch(resource, resourceSelector, l, logger)
		if err != nil {
			return nil, err
		}
		if isMatch {
			resources = append(resources, resource)
		}
	}

	return resources, nil
}

func (m *manager) isUnstructuredAMatch(resource *unstructured.Unstructured,
	resourceSelector *libsveltosv1beta1.ResourceSelector, l *lua.LState,
	logger logr.Logger) (bool, error) {

	if !resourceSelector.IncludeDeletingResources && !resource.GetDeletionTimestamp().IsZero() {
		return false, nil
	}

	return m.isMatch(resource, resourceSelector, l, logger)
}

// shouldListInNamespace returns true if resources must be listed in the namespace of the ResourceSelector.
// This is the case when the ResourceSelector has a namespace and the kind is namespaced.
func shouldListInNamespace(resourceSelector *libsveltosv1beta1.ResourceSelector, mapping *meta.RESTMapping) bool {
	return resourceSelector.Namespace != "" && mapping.Scope.Name() == meta.RESTScopeNameNamespace
}

// getResourceInterface returns the interface used to list resources of resourceId.
// When listInNamespace is true the request is for the namespace only (/namespaces/<ns>/<resource>), so that
// permissions granted in that namespace are enough. Otherwise the request is cluster wide: even when filtering by
// namespace with a field selector, authorization is evaluated for the whole cluster.
func getResourceInterface(d dynamic.Interface, resourceId schema.GroupVersionResource,
	namespace string, listInNamespace bool) dynamic.ResourceInterface {

	if listInNamespace {
		return d.Resource(resourceId).Namespace(namespace)
	}
	return d.Resource(resourceId)
}

// getConfigWithImpersonation returns a rest.Config impersonating the ServiceAccount, in the managed cluster,
// representing the tenant admin saNamespace/saName. managedClusterSANamespace is the namespace of that ServiceAccount.
func (m *manager) getConfigWithImpersonation(saNamespace, saName, managedClusterSANamespace string) *rest.Config {
	if saName != "" {
		currentConfig := rest.CopyConfig(m.remoteConfig)
		saNameInManagedCluster := roles.GetServiceAccountNameInManagedCluster(saNamespace, saName)
		m.log.V(logs.LogInfo).Info(fmt.Sprintf("Impersonating serviceAccount (%s/%s) %s:%s",
			saNamespace, saName, managedClusterSANamespace, saNameInManagedCluster))
		currentConfig.Impersonate = rest.ImpersonationConfig{
			UserName: fmt.Sprintf("system:serviceaccount:%s:%s", managedClusterSANamespace, saNameInManagedCluster),
		}
		return currentConfig
	}

	return m.remoteConfig
}

// getEventReport returns EventReport instance that needs to be created
func (m *manager) getEventReport(eventName string, matchingResources []corev1.ObjectReference,
	jsonResources []byte, cloudEvent []byte) *libsveltosv1beta1.EventReport {

	var eventReportNamespace, eventReportName string
	if m.isInMgmtCluster {
		eventReportNamespace = getEventReportNamespaceInManagementCluster(m.clusterNamespace)
		eventReportName = getEventReportNameInManagementCluster(eventName, m.clusterName, m.clusterType)
	} else {
		eventReportNamespace = getEventReportNamespaceInManagedCluster(m.sveltosNamespace)
		eventReportName = getEventReportNameInManagedCluster(eventName)
	}

	er := &libsveltosv1beta1.EventReport{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: eventReportNamespace,
			Name:      eventReportName,
			Labels: map[string]string{
				libsveltosv1beta1.EventSourceNameLabel: eventName,
			},
		},
		Spec: libsveltosv1beta1.EventReportSpec{
			EventSourceName: eventName,
		},
	}

	if m.isInMgmtCluster {
		er.Labels[libsveltosv1beta1.EventReportClusterNameLabel] = m.clusterName
		er.Labels[libsveltosv1beta1.EventReportClusterTypeLabel] = strings.ToLower(string(m.clusterType))
	}

	if matchingResources != nil {
		er.Spec.MatchingResources = matchingResources
		er.Spec.Resources = jsonResources
	}
	if cloudEvent != nil {
		er.Spec.CloudEvents = [][]byte{cloudEvent}
	}

	return er
}

func (m *manager) marshalSliceOfUnstructured(collectedResources []unstructured.Unstructured) ([]byte, error) {
	result := ""
	for i := range collectedResources {
		r := &collectedResources[i]
		tmpJson, err := r.MarshalJSON()
		if err != nil {
			return nil, err
		}

		result += string(tmpJson)
		result += "---\n"
	}

	return []byte(result), nil
}

// sendEventReport sends EventReport to management cluster. It also updates EventReport Status
// to processed in the managed cluster.
func (m *manager) sendEventReport(ctx context.Context, event *libsveltosv1beta1.EventSource) error {
	logger := m.log.WithValues("event", event.Name)

	// EventReport name info in the local cluster
	eventReportNamespace := getEventReportNamespaceInManagedCluster(m.sveltosNamespace)
	eventReportName := getEventReportNameInManagedCluster(event.Name)

	eventReport := &libsveltosv1beta1.EventReport{}
	err := m.localClient.Get(ctx,
		types.NamespacedName{Namespace: eventReportNamespace, Name: eventReportName}, eventReport)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get event")
		return err
	}

	agentClient, err := m.getManamegentClusterClient(ctx, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get management cluster client")
		return err
	}

	logger.V(logs.LogDebug).Info("send eventReport to management cluster")

	// EventReport name info in the managed cluster
	eventReportNamespace = getEventReportNamespaceInManagementCluster(m.clusterNamespace)
	eventReportName = getEventReportNameInManagementCluster(event.Name, m.clusterName, m.clusterType)

	currentEventReport := &libsveltosv1beta1.EventReport{}

	err = agentClient.Get(ctx,
		types.NamespacedName{Namespace: eventReportNamespace, Name: eventReportName},
		currentEventReport)
	if err != nil {
		if apierrors.IsNotFound(err) {
			currentEventReport.Namespace = eventReportNamespace
			currentEventReport.Name = eventReportName
			currentEventReport.Spec = eventReport.Spec
			currentEventReport.Spec.ClusterNamespace = m.clusterNamespace
			currentEventReport.Spec.ClusterName = m.clusterName
			currentEventReport.Spec.ClusterType = m.clusterType
			currentEventReport.Labels = libsveltosv1beta1.GetEventReportLabels(
				event.Name, m.clusterName, &m.clusterType,
			)
			return agentClient.Create(ctx, currentEventReport)
		}
		return err
	}

	currentEventReport.Namespace = eventReportNamespace
	currentEventReport.Name = eventReportName
	currentEventReport.Spec.ClusterType = m.clusterType
	currentEventReport.Spec.MatchingResources = eventReport.Spec.MatchingResources
	currentEventReport.Labels = libsveltosv1beta1.GetEventReportLabels(
		event.Name, m.clusterName, &m.clusterType,
	)

	err = agentClient.Update(ctx, currentEventReport)
	if err != nil {
		return err
	}

	phase := libsveltosv1beta1.ReportProcessed
	eventReport.Status.Phase = &phase
	return m.localClient.Status().Update(ctx, eventReport)
}

// cleanStaleEventReportFromCluster removes outdated EventReports in agentless mode.
// In agentless mode, if an EventTrigger no longer matches a cluster or references a different
// EventSource, the corresponding EventReport remains even after the EventSources ConfigMap
// for that cluster is updated. This function addresses this by cleaning up such stale reports.
func (m *manager) cleanStaleEventReportFromCluster(ctx context.Context) {
	if !m.isInMgmtCluster {
		return
	}

	currentEventSources, err := m.getCurrentEventSources(ctx)
	if err != nil {
		return
	}

	listOptions := []client.ListOption{
		client.InNamespace(m.clusterNamespace),
		client.MatchingLabels{
			libsveltosv1beta1.EventReportClusterNameLabel: m.clusterName,
			libsveltosv1beta1.EventReportClusterTypeLabel: strings.ToLower(string(m.clusterType)),
		},
	}

	eventReportList := &libsveltosv1beta1.EventReportList{}
	err = m.localClient.List(ctx, eventReportList, listOptions...)
	if err != nil {
		m.log.V(logs.LogInfo).Error(err, "failed to list EventReports")
		return
	}

	for i := range eventReportList.Items {
		_, ok := currentEventSources[getEventSourceFromEventReports(&eventReportList.Items[i])]
		if ok {
			continue
		}
		err = m.localClient.Delete(ctx, &eventReportList.Items[i])
		if err != nil {
			m.log.V(logs.LogInfo).Error(err, "failed to delete stale EventReport")
		}
	}
}

func getEventSourceFromEventReports(er *libsveltosv1beta1.EventReport) string {
	lbls := er.Labels
	if lbls == nil {
		return ""
	}

	return lbls[libsveltosv1beta1.EventSourceNameLabel]
}

// Agentless mode prevents automatic EventSource replication to managed clusters.
// To ensure proper evaluation, each sveltos-agent requires knowledge of the EventSources
// intended for its specific cluster. The event-manager component creates a ConfigMap containing
// this information. This method retrieves and returns the list of EventSource instances
// defined in that ConfigMap for the current cluster.
func (m *manager) getCurrentEventSources(ctx context.Context) (map[string]bool, error) {
	configMapNamespace := m.clusterNamespace
	configMapName := mgmtagent.GetConfigMapName(m.clusterName, m.clusterType)
	currentConfigMap := &corev1.ConfigMap{}
	err := m.localClient.Get(ctx, types.NamespacedName{Namespace: configMapNamespace, Name: configMapName}, currentConfigMap)
	if err != nil {
		m.log.V(logs.LogDebug).Info(fmt.Sprintf("failed to get configMap: %v", err))
		return nil, err
	}

	// Build map of EventSources currently for this cluster
	currentEventSources := map[string]bool{}
	for k := range currentConfigMap.Data {
		if mgmtagent.IsEventSourceEntry(k) {
			currentEventSources[currentConfigMap.Data[k]] = true
		}
	}

	return currentEventSources, nil
}
