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
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/go-logr/logr"
	"github.com/mitchellh/mapstructure"
	lua "github.com/yuin/gopher-lua"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	sveltoscel "github.com/projectsveltos/libsveltos/lib/cel"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	sveltoslua "github.com/projectsveltos/libsveltos/lib/lua"
)

func getClassifierNameInManagedCluster(classifierName string) string {
	return classifierName
}

func getClassifierNameInManagementCluster(classifierName, clusterName string, clusterType libsveltosv1beta1.ClusterType) string {
	return libsveltosv1beta1.GetClassifierReportName(classifierName, clusterName, &clusterType)
}

func getClassifierNamespaceInManagedCluster(sveltosNamespace string) string {
	return sveltosNamespace
}

func getClassifierNamespaceInManagementCluster(clusterNamespace string) string {
	return clusterNamespace
}

type aggregatedClassification struct {
	Matching bool   `json:"matching,omitempty"`
	Message  string `json:"message"`
}

// evaluateClassifiers evaluates all classifiers awaiting evaluation
func (m *manager) evaluateClassifiers(ctx context.Context, wg *sync.WaitGroup) {
	var once sync.Once

	for {
		select {
		case <-ctx.Done():
			m.log.V(logs.LogInfo).Info("Context canceled. Exiting evaluation.")
			return // Exit the goroutine
		default:
			isTimeoutError := false
			const classifierFactor = 2
			// Sleep before next evaluation
			time.Sleep(classifierFactor * m.interval)

			m.log.V(logs.LogDebug).Info("Evaluating Classifiers")
			m.mu.Lock()
			// Copy queue content. That is only operation that
			// needs to be done in a mutex protect section
			jobQueueCopy := make([]string, len(m.classifierJobQueue))
			i := 0
			for k := range m.classifierJobQueue {
				jobQueueCopy[i] = k
				i++
			}
			// Reset current queue
			m.classifierJobQueue = make(map[string]bool)
			m.mu.Unlock()

			failedEvaluations := make([]string, 0)

			for i := range jobQueueCopy {
				m.log.V(logs.LogDebug).Info(fmt.Sprintf("Evaluating Classifier %s", jobQueueCopy[i]))
				err := m.evaluateClassifierInstance(ctx, jobQueueCopy[i])
				if err != nil {
					m.log.V(logs.LogInfo).Error(err,
						fmt.Sprintf("failed to evaluate classifier %s", jobQueueCopy[i]))
					failedEvaluations = append(failedEvaluations, jobQueueCopy[i])
				}
				if isTimeout(err) {
					isTimeoutError = true
				}
			}

			// Re-queue all Classifiers whose evaluation failed
			for i := range failedEvaluations {
				m.log.V(logs.LogDebug).Info(fmt.Sprintf("requeuing Classifier %s for evaluation", failedEvaluations[i]))
				m.EvaluateClassifier(failedEvaluations[i])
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

// evaluateClassifierInstance evaluates whether current state of the cluster
// matches specified Classifier instance.
// Creates (or updates if already exists) a ClassifierReport.
func (m *manager) evaluateClassifierInstance(ctx context.Context, classifierName string) error {
	classifier := &libsveltosv1beta1.Classifier{}

	logger := m.log.WithValues("classifier", classifierName)
	logger.V(logs.LogDebug).Info("evaluating")

	err := m.localClient.Get(ctx, types.NamespacedName{Name: classifierName}, classifier)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return m.cleanClassifierReport(ctx, classifierName)
		}
		return err
	}

	if !classifier.DeletionTimestamp.IsZero() {
		return m.cleanClassifierReport(ctx, classifierName)
	}

	match, err := m.isVersionAMatch(ctx, classifier)
	if err != nil {
		logger.Error(err, "failed to validate if Kubernetes version is a match")
		m.patchClassifierReportAgentFailure(ctx, classifierName, err)
		return err
	}

	if match {
		match, err = m.areResourcesAMatch(ctx, classifier)
		if err != nil {
			logger.Error(err, "failed to validate if current cluster resources are a match")
			m.patchClassifierReportAgentFailure(ctx, classifierName, err)
			return err
		}
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("isMatch %t", match))

	err = m.createClassifierReport(ctx, classifier, match)
	if err != nil {
		logger.Error(err, "failed to create/update ClassifierReport")
		return err
	}

	if m.sendReport {
		err = m.sendClassifierReport(ctx, classifier)
		if err != nil {
			logger.Error(err, "failed to send ClassifierReport")
			return err
		}
	}

	return nil
}

// isVersionAMatch returns true if current cluster kubernetes version
// is currently a match for Classif
func (m *manager) isVersionAMatch(ctx context.Context,
	classifier *libsveltosv1beta1.Classifier) (bool, error) {

	currentVersion, err := k8s_utils.GetKubernetesVersion(ctx, m.remoteConfig, m.log)
	if err != nil {
		m.log.Error(err, "failed to get cluster kubernetes version")
		return false, err
	}

	m.log.V(logs.LogDebug).Info(fmt.Sprintf("cluster version %s", currentVersion))

	currentSemVersion, err := semver.NewVersion(currentVersion)
	if err != nil {
		m.log.Error(err, "failed to get semver for current version %s", currentVersion)
		return false, err
	}

	// Build version that can be compared
	var comparableSemVersion *semver.Version
	comparableSemVersion, err = semver.NewVersion(fmt.Sprintf("%d.%d.%d",
		currentSemVersion.Major(), currentSemVersion.Minor(), currentSemVersion.Patch()))
	if err != nil {
		m.log.Error(err, "failed to create comparable semver version")
		return false, err
	}

	for i := range classifier.Spec.KubernetesVersionConstraints {
		kubernetesVersionConstraint := &classifier.Spec.KubernetesVersionConstraints[i]

		var c *semver.Constraints
		switch kubernetesVersionConstraint.Comparison {
		case string(libsveltosv1beta1.ComparisonEqual):
			c, err = semver.NewConstraint(fmt.Sprintf("= %s", kubernetesVersionConstraint.Version))
		case string(libsveltosv1beta1.ComparisonNotEqual):
			c, err = semver.NewConstraint(fmt.Sprintf("!= %s", kubernetesVersionConstraint.Version))
		case string(libsveltosv1beta1.ComparisonGreaterThan):
			c, err = semver.NewConstraint(fmt.Sprintf("> %s", kubernetesVersionConstraint.Version))
		case string(libsveltosv1beta1.ComparisonGreaterThanOrEqualTo):
			c, err = semver.NewConstraint(fmt.Sprintf(">= %s", kubernetesVersionConstraint.Version))
		case string(libsveltosv1beta1.ComparisonLessThan):
			c, err = semver.NewConstraint(fmt.Sprintf("< %s", kubernetesVersionConstraint.Version))
		case string(libsveltosv1beta1.ComparisonLessThanOrEqualTo):
			c, err = semver.NewConstraint(fmt.Sprintf("<= %s", kubernetesVersionConstraint.Version))
		default:
			return false, fmt.Errorf("unknown comparison operator %q", kubernetesVersionConstraint.Comparison)
		}
		if err != nil {
			m.log.Error(err, "failed to build constraints")
			return false, err
		}

		if !c.Check(comparableSemVersion) {
			return false, nil
		}
	}
	// Check if the version meets the constraints. The a variable will be true.
	return true, nil
}

// areResourcesAMatch consider all ResourceSelectors and AggregatedClassification.
// If AggregatedClassification is not provided, a cluster is considered a match if and
// only if each ResourceSelector finds at least one matching resource.
// Otherwise, the function first collects the resources that match each ResourceSelector
// and then passes all of these resources to the AggregatedClassification function for
// further evaluation.
func (m *manager) areResourcesAMatch(ctx context.Context,
	classifier *libsveltosv1beta1.Classifier) (bool, error) {

	if classifier.Spec.DeployedResourceConstraint == nil {
		return true, nil
	}

	logger := m.log.WithValues("classifier", classifier.Name)
	var resources []*unstructured.Unstructured
	// Consider all ResourceSelectors. If AggregatedClassification is not defined,
	// a Cluster is a match only if each ResourceSelector returns at least a match.
	// If AggregatedClassification is specified, collect all resources via ResourceSelectors
	// then pass those to AggregatedClassification and let that method decide if cluster
	// is a match
	for i := range classifier.Spec.DeployedResourceConstraint.ResourceSelectors {
		rs := &classifier.Spec.DeployedResourceConstraint.ResourceSelectors[i]
		tmpResult, err := m.getResourcesForResourceSelector(ctx, rs, logger)
		if err != nil {
			return false, err
		}
		if classifier.Spec.DeployedResourceConstraint.AggregatedClassification == "" {
			// If AggregatedClassification is not specified, a Cluster is a match if
			// each ResourceSelector returns at least a match.
			if len(tmpResult) == 0 {
				logger.V(logs.LogDebug).Info(fmt.Sprintf("not a match for %s:%s:%s",
					rs.Group, rs.Version, rs.Kind))
				return false, nil
			}
		}
		logger.V(logs.LogDebug).Info(fmt.Sprintf("GVK: %s.%s:%s found %d resources",
			rs.Group, rs.Version, rs.Kind, len(tmpResult)))
		resources = append(resources, tmpResult...)
	}

	if classifier.Spec.DeployedResourceConstraint.AggregatedClassification != "" {
		return m.aggregatedClassification(classifier.Spec.DeployedResourceConstraint.AggregatedClassification,
			resources, logger)
	}

	return true, nil
}

func (m *manager) fetchClassifierDeployedResources(ctx context.Context, rs *libsveltosv1beta1.ResourceSelector,
	logger logr.Logger) ([]*unstructured.Unstructured, error) {

	return m.fetchResourcesMatchingResourceSelector(ctx, rs, "", "", "", logger)
}

func (m *manager) getResourcesForResourceSelector(ctx context.Context, rs *libsveltosv1beta1.ResourceSelector,
	logger logr.Logger) ([]*unstructured.Unstructured, error) {

	list, err := m.fetchClassifierDeployedResources(ctx, rs, logger)
	if err != nil {
		return nil, err
	}

	if list == nil {
		return nil, nil
	}

	result := make([]*unstructured.Unstructured, 0)
	for i := range list {
		l := logger.WithValues("resource", fmt.Sprintf("%s/%s", list[i].GetNamespace(), list[i].GetName()))
		var match bool

		u := list[i]

		match, err = sveltoscel.EvaluateRules(u, rs.EvaluateCEL, logger)
		if err != nil {
			return nil, err
		}

		if match {
			result = append(result, list[i])
			continue
		}

		if rs.EvaluateCEL != nil && rs.Evaluate == "" {
			// Before CEL/CUE, Sveltos behavior was for a resource to be a match if Evaluate was empty
			// If CEL rules or CUE rules are present and Lua is not defined, treat as non-match (new behavior)
		} else {
			match, err = m.isMatchForResourceSelectorScript(u, rs.Evaluate, l)
			if err != nil {
				return nil, err
			}
		}

		if match {
			result = append(result, list[i])
		}
	}

	return result, nil
}

func (m *manager) aggregatedClassification(luaScript string, resources []*unstructured.Unstructured,
	logger logr.Logger) (bool, error) {

	if luaScript == "" {
		return true, nil
	}

	// Create a new Lua state
	l := m.classifierLuaPool.Get().(*lua.LState)
	defer func() {
		// Clear the stack so it's fresh for the next use
		l.SetTop(0)
		// Clear the global "resources" variable to free memory
		l.SetGlobal("resources", lua.LNil)

		// One collection for the whole evaluation, and only if many objects went through Lua
		collectGarbageIfLarge(len(resources))

		// Return to pool instead of closing
		m.classifierLuaPool.Put(l)
	}()

	// Load the Lua script
	if err := l.DoString(luaScript); err != nil {
		logger.V(logs.LogInfo).Error(err, "doString failed")
		return false, err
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
		logger.V(logs.LogInfo).Error(err, "failed to call evaluate function")
		return false, err
	}

	lv := l.Get(-1)
	tbl, ok := lv.(*lua.LTable)
	if !ok {
		logger.V(logs.LogInfo).Info(sveltoslua.LuaTableError)
		return false, fmt.Errorf("%s", sveltoslua.LuaTableError)
	}

	goResult := sveltoslua.ToGoValue(tbl)
	resultJson, err := json.Marshal(goResult)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to marshal result")
		return false, err
	}

	var result aggregatedClassification
	err = json.Unmarshal(resultJson, &result)
	if err != nil {
		m.log.V(logs.LogInfo).Error(err, "failed to marshal result")
		return false, err
	}

	if result.Message != "" {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("message: %s", result.Message))
	}

	logger.V(logs.LogInfo).Info(fmt.Sprintf("matching: %t", result.Matching))

	return result.Matching, nil
}

func (m *manager) isMatchForResourceSelectorScript(resource *unstructured.Unstructured, script string,
	logger logr.Logger) (bool, error) {

	if script == "" {
		return true, nil
	}

	// Create a new Lua state
	l := m.classifierLuaPool.Get().(*lua.LState)
	defer func() {
		// Clear the stack so it's fresh for the next use
		l.SetTop(0)
		// Clear the global "resources" variable to free memory
		l.SetGlobal("resources", lua.LNil)

		// Return to pool instead of closing
		m.classifierLuaPool.Put(l)
	}()

	obj := sveltoslua.MapToTable(resource.UnstructuredContent())

	if err := l.DoString(script); err != nil {
		m.log.V(logs.LogInfo).Error(err, "doString failed")
		return false, err
	}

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
		TagName: jsonTagName,
		Result:  &result,
	}

	decoder, err := mapstructure.NewDecoder(decoderConfig)
	if err != nil {
		return false, fmt.Errorf("failed to create decoder: %w", err)
	}

	if err := decoder.Decode(goResult); err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to decode results")
		return false, err
	}

	if result.Message != "" {
		logger.V(logs.LogInfo).Info(fmt.Sprintf("message: %s", result.Message))
	}

	logger.V(logs.LogDebug).Info(fmt.Sprintf("is a match: %t", result.Matching))

	return result.Matching, nil
}

// getClassifierReport returns ClassifierReport instance that needs to be created
func (m *manager) getClassifierReport(classifierName string, isMatch bool) *libsveltosv1beta1.ClassifierReport {
	var classifierReportNamespace, classifierReportName string
	if m.isInMgmtCluster {
		classifierReportNamespace = getClassifierNamespaceInManagementCluster(m.clusterNamespace)
		classifierReportName = getClassifierNameInManagementCluster(classifierName, m.clusterName, m.clusterType)
	} else {
		classifierReportNamespace = getClassifierNamespaceInManagedCluster(m.sveltosNamespace)
		classifierReportName = getClassifierNameInManagedCluster(classifierName)
	}

	cr := &libsveltosv1beta1.ClassifierReport{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: classifierReportNamespace,
			Name:      classifierReportName,
			Labels: map[string]string{
				libsveltosv1beta1.ClassifierlNameLabel: classifierName,
			},
		},
		Spec: libsveltosv1beta1.ClassifierReportSpec{
			ClassifierName: classifierName,
			Match:          isMatch,
		},
	}

	if m.isInMgmtCluster {
		cr.Labels[libsveltosv1beta1.ClassifierReportClusterNameLabel] = m.clusterName
		cr.Labels[libsveltosv1beta1.ClassifierReportClusterTypeLabel] = strings.ToLower(string(m.clusterType))
	}

	return cr
}

// getManamegentClusterClient gets the Secret containing the Kubeconfig to access
// management cluster and return magamenet cluster client.
func (m *manager) getManamegentClusterClient(ctx context.Context, logger logr.Logger,
) (client.Client, error) {

	kubeconfigContent, err := m.getKubeconfig(ctx)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get management cluster kubeconfig")
		return nil, err
	}

	kubeconfigFile, err := os.CreateTemp("", "kubeconfig")
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get store kubeconfig")
		return nil, err
	}
	defer os.Remove(kubeconfigFile.Name())

	_, err = kubeconfigFile.Write(kubeconfigContent)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get store kubeconfig")
		return nil, err
	}

	restConfig, err := clientcmd.BuildConfigFromFlags("", kubeconfigFile.Name())
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get management cluster config")
		return nil, err
	}

	s := runtime.NewScheme()
	err = libsveltosv1beta1.AddToScheme(s)
	if err != nil {
		return nil, err
	}

	agentClient, err := client.New(restConfig, client.Options{Scheme: s})
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get management cluster client")
		return nil, err
	}

	return agentClient, nil
}

// sendClassifierReport sends classifierReport to management cluster
func (m *manager) sendClassifierReport(ctx context.Context, classifier *libsveltosv1beta1.Classifier) error {
	logger := m.log.WithValues("classifier", classifier.Name)

	// ClassifierReport name info in local cluster
	classifierReportNamespace := getClassifierNamespaceInManagedCluster(m.sveltosNamespace)
	classifierReportName := getClassifierNameInManagedCluster(classifier.Name)

	classifierReport := &libsveltosv1beta1.ClassifierReport{}
	err := m.localClient.Get(ctx,
		types.NamespacedName{Namespace: classifierReportNamespace, Name: classifierReportName}, classifierReport)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get classifier")
		return err
	}

	agentClient, err := m.getManamegentClusterClient(ctx, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get management cluster client")
		return err
	}

	logger.V(logs.LogDebug).Info("send classifierReport to management cluster")

	// ClassifierReport name info in the management cluster
	classifierReportNamespace = getClassifierNamespaceInManagementCluster(m.clusterNamespace)
	classifierReportName = getClassifierNameInManagementCluster(classifier.Name, m.clusterName, m.clusterType)

	currentClassifierReport := &libsveltosv1beta1.ClassifierReport{}

	err = agentClient.Get(ctx,
		types.NamespacedName{Namespace: classifierReportNamespace, Name: classifierReportName},
		currentClassifierReport)
	if err != nil {
		if apierrors.IsNotFound(err) {
			currentClassifierReport.Namespace = classifierReportNamespace
			currentClassifierReport.Name = classifierReportName
			currentClassifierReport.Spec = classifierReport.Spec
			currentClassifierReport.Spec.ClusterNamespace = m.clusterNamespace
			currentClassifierReport.Spec.ClusterName = m.clusterName
			currentClassifierReport.Spec.ClusterType = m.clusterType
			currentClassifierReport.Labels = libsveltosv1beta1.GetClassifierReportLabels(
				classifier.Name, m.clusterName, &m.clusterType,
			)
			return agentClient.Create(ctx, currentClassifierReport)
		}
		return err
	}

	currentClassifierReport.Namespace = classifierReportNamespace
	currentClassifierReport.Name = classifierReportName
	currentClassifierReport.Spec.ClusterType = m.clusterType
	currentClassifierReport.Spec.Match = classifierReport.Spec.Match
	currentClassifierReport.Labels = libsveltosv1beta1.GetClassifierReportLabels(
		classifier.Name, m.clusterName, &m.clusterType,
	)

	return agentClient.Update(ctx, currentClassifierReport)
}

// createClassifierReport creates ClassifierReport or updates it if already exists.
func (m *manager) createClassifierReport(ctx context.Context, classifier *libsveltosv1beta1.Classifier,
	isMatch bool) error {

	logger := m.log.WithValues("classifier", classifier.Name)

	var classifierReportNamespace, classifierReportName string
	if m.isInMgmtCluster {
		classifierReportNamespace = getClassifierNamespaceInManagementCluster(m.clusterNamespace)
		classifierReportName = getClassifierNameInManagementCluster(classifier.Name, m.clusterName, m.clusterType)
	} else {
		classifierReportNamespace = getClassifierNamespaceInManagedCluster(m.sveltosNamespace)
		classifierReportName = getClassifierNameInManagedCluster(classifier.Name)
	}

	classifierReport := &libsveltosv1beta1.ClassifierReport{}
	err := m.localClient.Get(ctx,
		types.NamespacedName{Namespace: classifierReportNamespace, Name: classifierReportName}, classifierReport)
	if err == nil {
		return m.updateClassifierReport(ctx, classifier, isMatch, classifierReport)
	}

	if err != nil && !apierrors.IsNotFound(err) {
		logger.Error(err, "failed to get ClassifierReport")
		return err
	}

	logger.V(logs.LogDebug).Info("creating ClassifierReport")
	classifierReport = m.getClassifierReport(classifier.Name, isMatch)
	err = m.localClient.Create(ctx, classifierReport)
	if err != nil {
		logger.Error(err, "failed to create ClassifierReport")
		return err
	}

	return m.updateClassifierReportStatus(ctx, classifierReport)
}

// updateClassifierReport updates ClassifierReport
func (m *manager) updateClassifierReport(ctx context.Context, classifier *libsveltosv1beta1.Classifier,
	isMatch bool, classifierReport *libsveltosv1beta1.ClassifierReport) error {

	logger := m.log.WithValues("classifier", classifier.Name)
	logger.V(logs.LogDebug).Info("updating ClassifierReport")
	if classifierReport.Labels == nil {
		classifierReport.Labels = map[string]string{}
	}
	classifierReport.Labels[libsveltosv1beta1.ClassifierlNameLabel] = classifier.Name
	if m.isInMgmtCluster {
		classifierReport.Labels[libsveltosv1beta1.ClassifierReportClusterNameLabel] = m.clusterName
		classifierReport.Labels[libsveltosv1beta1.ClassifierReportClusterTypeLabel] = strings.ToLower(string(m.clusterType))
	}
	classifierReport.Spec.Match = isMatch

	err := m.localClient.Update(ctx, classifierReport)
	if err != nil {
		logger.Error(err, "failed to update ClassifierReport")
		return err
	}

	return m.updateClassifierReportStatus(ctx, classifierReport)
}

// updateClassifierReportStatus updates ClassifierReport Status by marking Phase as ReportWaitingForDelivery
func (m *manager) updateClassifierReportStatus(ctx context.Context,
	classifierReport *libsveltosv1beta1.ClassifierReport) error {

	logger := m.log.WithValues("classifierReport", classifierReport.Name)
	logger.V(logs.LogDebug).Info("updating ClassifierReport status")

	phase := libsveltosv1beta1.ReportWaitingForDelivery

	// Executes immediately using your current resourceVersion.
	// Retries only if another process modified the object in the interim.
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		classifierReport.Status.Phase = &phase
		classifierReport.Status.AgentFailureMessage = nil

		// Attempt the update
		err := m.localClient.Status().Update(ctx, classifierReport)

		if err != nil {
			// If conflict (the 10% case), refresh the object to get the new ResourceVersion
			if apierrors.IsConflict(err) {
				logger.V(logs.LogDebug).Info("conflict: refreshing classifierReport version")
				return m.localClient.Get(ctx, client.ObjectKeyFromObject(classifierReport), classifierReport)
			}
			return err // Stop and return for any other error type
		}

		return nil // Success on first attempt (the 90% case)
	})
}

// patchClassifierReportAgentFailure records evalErr as ClassifierReport.Status.AgentFailureMessage,
// leaving Spec.Match exactly as it was from the last successful evaluation: classifier's label
// management reads Spec.Match directly, so a report left untouched here keeps it acting on the
// last known-good result instead of a false non-match. Also resets Status.Phase to
// ReportWaitingForDelivery: collectors gate redelivery on Phase (e.g. sveltos-applier's
// shouldReprocess in pull mode), and this patch is the only thing that changed, so leaving
// Phase at Processed would make the new AgentFailureMessage never actually get collected. Skips
// entirely when evalErr's message is unchanged from what's already recorded, otherwise a
// persistently-failing evaluation would reset Phase every single cycle and the management-cluster
// counterpart would keep refetching/redelivering the same unchanged report forever. Only patches
// an already-existing report; if none exists yet there is nothing to preserve, and
// createClassifierReport will create one on the next successful evaluation. Best-effort: logs
// and returns nothing, since evaluation has already failed and the caller's own error is what
// matters to the retry loop.
func (m *manager) patchClassifierReportAgentFailure(ctx context.Context, classifierName string, evalErr error) {
	var classifierReportNamespace, classifierReportName string
	if m.isInMgmtCluster {
		classifierReportNamespace = getClassifierNamespaceInManagementCluster(m.clusterNamespace)
		classifierReportName = getClassifierNameInManagementCluster(classifierName, m.clusterName, m.clusterType)
	} else {
		classifierReportNamespace = getClassifierNamespaceInManagedCluster(m.sveltosNamespace)
		classifierReportName = getClassifierNameInManagedCluster(classifierName)
	}

	logger := m.log.WithValues("classifier", classifierName)

	classifierReport := &libsveltosv1beta1.ClassifierReport{}
	err := m.localClient.Get(ctx,
		types.NamespacedName{Namespace: classifierReportNamespace, Name: classifierReportName}, classifierReport)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Error(err, "failed to get ClassifierReport to record agent failure")
		}
		return
	}

	msg := evalErr.Error()
	if samePtrString(classifierReport.Status.AgentFailureMessage, &msg) {
		return
	}

	phase := libsveltosv1beta1.ReportWaitingForDelivery
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		classifierReport.Status.AgentFailureMessage = &msg
		classifierReport.Status.Phase = &phase
		updateErr := m.localClient.Status().Update(ctx, classifierReport)
		if updateErr != nil {
			if apierrors.IsConflict(updateErr) {
				return m.localClient.Get(ctx, client.ObjectKeyFromObject(classifierReport), classifierReport)
			}
			return updateErr
		}
		return nil
	})
	if err != nil {
		logger.Error(err, "failed to record agent failure on ClassifierReport")
	}
}

func (m *manager) cleanClassifierReport(ctx context.Context, classifierName string) error {
	// In the management cluster classifierReport is removed by classifier-manager when Classifier is removed.
	// classifier-manager reads from the ClassifierReport the labels it has to remove from the cluster. Deleting it
	// here would race with that: when this agent wins, the labels would be left on the cluster.
	if m.isInMgmtCluster {
		return nil
	}

	// Find classifierReport and delete it.
	classifierReportNamespace := getClassifierNamespaceInManagedCluster(m.sveltosNamespace)
	classifierReportName := getClassifierNameInManagedCluster(classifierName)

	classifierReport := &libsveltosv1beta1.ClassifierReport{}
	err := m.localClient.Get(ctx,
		types.NamespacedName{Namespace: classifierReportNamespace, Name: classifierReportName}, classifierReport)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	return m.localClient.Delete(ctx, classifierReport)
}
