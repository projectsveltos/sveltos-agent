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
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	"github.com/projectsveltos/libsveltos/lib/mgmtagent"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

const (
	DeploymentKind  = "Deployment"
	StatefulSetKind = "StatefulSet"
	DaemonSetKind   = "DaemonSet"
	ConfigMapKind   = "ConfigMap"
	SecretKind      = "Secret"
)

func getReloaderReportNameInManagedCluster(mountedResourcekind, mountedResourceNamespace, mountedResourceName, clusterName string,
	clusterType *libsveltosv1beta1.ClusterType) string {

	return libsveltosv1beta1.GetReloaderReportName(mountedResourcekind, mountedResourceNamespace, mountedResourceName, clusterName, clusterType)
}

func getReloaderReportNameInManagementCluster(mountedResourcekind, mountedResourceNamespace, mountedResourceName, clusterName string,
	clusterType *libsveltosv1beta1.ClusterType) string {

	return libsveltosv1beta1.GetReloaderReportName(mountedResourcekind, mountedResourceNamespace, mountedResourceName, clusterName, clusterType)
}

func getReloaderReportNamespaceInManagedCluster(sveltosNamespace string) string {
	return sveltosNamespace
}

func getReloadeReportNamespaceInManagementCluster(clusterNamespace string) string {
	return clusterNamespace
}

// When ClusterProfile reloader knob is set to true, corresponding Reloader
// instance is deployed in the managed cluster after add-ons are deployed.
// If a ClusterProfile with reloader knob set to true is matching a managed cluster
// after deploying Helm charts, Reloader is created with all Deployments/StatefulSet/DaemonSet
// deployed because of such helm charts.
// If same ClusterProfile with reloader knob set to true is also deploying resources contained
// in ConfigMap/Secrets, another Reloader is created with all Deployments/StatefulSet/DaemonSet
// deployed because of referenced ConfigMaps/Secrets.

const (
	partNumber = 2
)

// initializeReloaderMaps creates the maps tracking which Deployment/StatefulSet/DaemonSet each
// Reloader references and which ConfigMap/Secret they mount. They belong to the manager, not to
// the package: they describe one cluster, and one process can run the manager of several.
func (m *manager) initializeReloaderMaps() {
	m.reloaderMap = make(map[corev1.ObjectReference]*libsveltosset.Set)
	m.resourceMap = make(map[corev1.ObjectReference]*libsveltosset.Set)
	m.volumeMap = make(map[corev1.ObjectReference]*libsveltosset.Set)
}

// evaluateReloaders evaluates all reloaders awaiting evaluation
func (m *manager) evaluateReloaders(ctx context.Context, wg *sync.WaitGroup) {
	var once sync.Once

	for {
		select {
		case <-ctx.Done():
			m.log.V(logs.LogInfo).Info("Context canceled. Exiting evaluation.")
			return // Exit the goroutine
		default:
			// Sleep before next evaluation
			time.Sleep(m.interval)

			m.log.V(logs.LogDebug).Info("Evaluating Reloaders")
			m.mu.Lock()
			// Copy queue content. That is only operation that
			// needs to be done in a mutex protect section
			jobQueueCopy := make([]string, len(m.reloaderJobQueue))
			i := 0
			for k := range m.reloaderJobQueue {
				jobQueueCopy[i] = k
				i++
			}
			// Reset current queue
			m.reloaderJobQueue = make(map[string]bool)
			m.mu.Unlock()

			failedEvaluations := make([]string, 0)

			// format is
			// - kind:name for Reloader
			// - kind:namespace/name for ConfigMap/Secret

			for i := range jobQueueCopy {
				var err error
				parts := strings.Split(jobQueueCopy[i], ":")
				if len(parts) != partNumber {
					m.log.V(logs.LogInfo).Info(fmt.Sprintf("incorrect format %s", jobQueueCopy[i]))
					continue
				}

				if strings.Contains(parts[1], "/") {
					m.log.V(logs.LogDebug).Info(fmt.Sprintf("Evaluating %s %s", parts[0], parts[1]))
					err = m.evaluateMountedResource(ctx, parts[0], parts[1])
				} else {
					m.log.V(logs.LogDebug).Info(fmt.Sprintf("Evaluating Reloader %s", parts[1]))
					err = m.evaluateReloaderInstance(ctx, parts[1])
				}

				if err != nil {
					m.log.V(logs.LogInfo).Error(err,
						fmt.Sprintf("failed to evaluate %s", jobQueueCopy[i]))
					failedEvaluations = append(failedEvaluations, jobQueueCopy[i])
				}
			}

			// Re-queue all Reloaders whose evaluation failed, preserving the original key format
			for i := range failedEvaluations {
				m.log.V(logs.LogDebug).Info(fmt.Sprintf("requeuing %s for evaluation", failedEvaluations[i]))
				m.mu.Lock()
				m.reloaderJobQueue[failedEvaluations[i]] = true
				m.mu.Unlock()
			}

			once.Do(func() {
				wg.Done()
			})
		}
	}
}

// evaluateMountedResource finds all Deployments/StatefulSets/DaemonSets currently mounting
// resource and updates corresponding ReloaderReport.
// Kind is either ConfigMap/Secret. resourceInfo is ConfigMap/Secret namespace/name
func (m *manager) evaluateMountedResource(ctx context.Context, kind, resourceInfo string) error {
	// resourceInfo is in the form namespace/name
	parts := strings.Split(resourceInfo, "/")
	if len(parts) != partNumber {
		errMsg := fmt.Sprintf("incorrect name format %s", resourceInfo)
		m.log.V(logs.LogInfo).Info(errMsg)
		return fmt.Errorf("%s", errMsg)
	}

	mountedResource := &corev1.ObjectReference{
		Kind:       kind,
		APIVersion: corev1.SchemeGroupVersion.String(), // both Secret and ConfigMap are corev1
		Namespace:  parts[0],
		Name:       parts[1],
	}

	// Finds all Deployments/StatefulSets/DaemonSets currently mounting this resource.
	// Updates ReloaderReport Spec and Status accordingly.
	err := m.updateReloaderReport(ctx, mountedResource)
	if err != nil {
		return err
	}

	if m.sendReport {
		err = m.sendReloaderReportToMgtmCluster(ctx, mountedResource)
		if err != nil {
			m.log.Error(err, "failed to send EventReport")
			return err
		}
	}

	return nil
}

// updateReloaderReport updates ReloaderReport Spec and Status.
// Spec will contain list of Deployments/StatefulSets/DaemonSets currently mounting resource
// represented by ref.
func (m *manager) updateReloaderReport(ctx context.Context, mountedResource *corev1.ObjectReference) error {
	// Get list of all Deployments/StatefulSet/DaemonSet currently mounting the ConfigMap/Secret
	// represented by ref
	v, ok := m.volumeMap[*mountedResource]
	if !ok {
		return nil
	}

	reloaderReport, err := m.getReloaderReport(ctx, mountedResource)
	if err != nil {
		m.log.V(logs.LogInfo).Error(err, "failed to get reloaderReport")
		return err
	}

	if reloaderReport.Spec.ResourcesToReload == nil {
		reloaderReport.Spec.ResourcesToReload = make([]libsveltosv1beta1.ReloaderInfo, 0)
	}

	resources := v.Items()
	for i := range resources {
		reloaderReport.Spec.ResourcesToReload = append(reloaderReport.Spec.ResourcesToReload,
			libsveltosv1beta1.ReloaderInfo{
				Kind:      resources[i].Kind,
				Namespace: resources[i].Namespace,
				Name:      resources[i].Name,
			})
	}

	err = m.localClient.Update(ctx, reloaderReport)
	if err != nil {
		m.log.V(logs.LogInfo).Error(err, "failed to update reloaderReport")
		return err
	}

	return m.updateReloaderReportStatus(ctx, reloaderReport)
}

// updateHealthCheckReportStatus updates HealthCheckReport Status by marking Phase as ReportWaitingForDelivery
func (m *manager) updateReloaderReportStatus(ctx context.Context,
	reloaderReport *libsveltosv1beta1.ReloaderReport) error {

	logger := m.log.WithValues("reloaderReport", reloaderReport.Name)
	logger.V(logs.LogDebug).Info("updating reloaderReport status")

	phase := libsveltosv1beta1.ReportWaitingForDelivery
	reloaderReport.Status.Phase = &phase

	return m.localClient.Status().Update(ctx, reloaderReport)
}

// getReloaderReport gets ReloaderReport. It creates one if does not exist already
func (m *manager) getReloaderReport(ctx context.Context, mountedResource *corev1.ObjectReference,
) (*libsveltosv1beta1.ReloaderReport, error) {

	var reloaderReportNamespace, reloaderReportName string
	if m.isInMgmtCluster {
		reloaderReportNamespace = getReloadeReportNamespaceInManagementCluster(m.clusterNamespace)
		reloaderReportName = getReloaderReportNameInManagementCluster(mountedResource.Kind, mountedResource.Namespace,
			mountedResource.Name, m.clusterName, &m.clusterType)
	} else {
		reloaderReportNamespace = getReloaderReportNamespaceInManagedCluster(m.sveltosNamespace)
		reloaderReportName = getReloaderReportNameInManagedCluster(mountedResource.Kind, mountedResource.Namespace,
			mountedResource.Name, m.clusterName, &m.clusterType)
	}

	reloaderReport := &libsveltosv1beta1.ReloaderReport{}

	err := m.localClient.Get(ctx,
		types.NamespacedName{Namespace: reloaderReportNamespace, Name: reloaderReportName}, reloaderReport)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return m.createReloaderReport(ctx, mountedResource)
		}
		return nil, err
	}

	return reloaderReport, nil
}

// createReloaderReport creates ReloaderReport
func (m *manager) createReloaderReport(ctx context.Context, mountedResource *corev1.ObjectReference,
) (*libsveltosv1beta1.ReloaderReport, error) {

	var reloaderReportNamespace, reloaderReportName string
	if m.isInMgmtCluster {
		reloaderReportNamespace = getReloadeReportNamespaceInManagementCluster(m.clusterNamespace)
		reloaderReportName = getReloaderReportNameInManagementCluster(mountedResource.Kind, mountedResource.Namespace,
			mountedResource.Name, m.clusterName, &m.clusterType)
	} else {
		reloaderReportNamespace = getReloaderReportNamespaceInManagedCluster(m.sveltosNamespace)
		reloaderReportName = getReloaderReportNameInManagedCluster(mountedResource.Kind, mountedResource.Namespace,
			mountedResource.Name, m.clusterName, &m.clusterType)
	}

	reloaderReport := &libsveltosv1beta1.ReloaderReport{
		ObjectMeta: metav1.ObjectMeta{
			Name:      reloaderReportName,
			Namespace: reloaderReportNamespace,
			Labels: libsveltosv1beta1.GetReloaderReportLabels(
				m.clusterName, &m.clusterType),
			Annotations: libsveltosv1beta1.GetReloaderReportAnnotations(
				mountedResource.Kind, mountedResource.Namespace, mountedResource.Name,
			),
		},
		Spec: libsveltosv1beta1.ReloaderReportSpec{
			ResourcesToReload: make([]libsveltosv1beta1.ReloaderInfo, 0),
		},
	}

	err := m.localClient.Create(ctx, reloaderReport)
	return reloaderReport, err
}

// sendReloaderReportToMgtmCluster sends default ReloaderReport to management cluster. It also deletes ReloaderReport
// in the managed cluster after updates is sent.
func (m *manager) sendReloaderReportToMgtmCluster(ctx context.Context, mountedResource *corev1.ObjectReference) error {
	logger := m.log.WithValues("reloaderReport", mountedResource.Name)

	// ReloaderReport name info in the managed cluster
	reloaderReportNamespace := getReloaderReportNamespaceInManagedCluster(m.sveltosNamespace)
	reloaderReportName := getReloaderReportNameInManagedCluster(mountedResource.Kind, mountedResource.Namespace,
		mountedResource.Name, m.clusterName, &m.clusterType)

	// Get reloaderReport in the managed cluster
	reloaderReport := &libsveltosv1beta1.ReloaderReport{}
	err := m.localClient.Get(ctx,
		types.NamespacedName{Namespace: reloaderReportNamespace, Name: reloaderReportName}, reloaderReport)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get reloaderReport")
		return err
	}

	logger.V(logs.LogDebug).Info("send reloaderReport to management cluster")
	err = m.createOrUpdateReloaderReportInMgtmtCluster(ctx, mountedResource, reloaderReport)
	if err != nil {
		logger.V(logs.LogInfo).Error(err,
			"failed to create/update reloaderReport in the mgtm cluster")
		return err
	}

	logger.V(logs.LogDebug).Info("delete reloaderReport in managed cluster")
	return m.deleteReloaderReport(ctx, reloaderReport)
}

func (m *manager) deleteReloaderReport(ctx context.Context, reloaderReport *libsveltosv1beta1.ReloaderReport) error {
	return m.localClient.Delete(ctx, reloaderReport)
}

// createOrUpdateReloaderReport creates or updates ReloaderReport in the management cluster
func (m *manager) createOrUpdateReloaderReportInMgtmtCluster(ctx context.Context, mountedResource *corev1.ObjectReference,
	reloaderReport *libsveltosv1beta1.ReloaderReport) error {

	agentClient, err := m.getManamegentClusterClient(ctx, m.log)
	if err != nil {
		return err
	}
	currentReloaderReport := &libsveltosv1beta1.ReloaderReport{}

	// ReloaderReport name info in the managed cluster
	reloaderReportNamespace := getReloadeReportNamespaceInManagementCluster(m.clusterNamespace)
	reloaderReportName := getReloaderReportNameInManagementCluster(mountedResource.Kind, mountedResource.Namespace,
		mountedResource.Name, m.clusterName, &m.clusterType)

	err = agentClient.Get(ctx,
		types.NamespacedName{Namespace: reloaderReportNamespace, Name: reloaderReportName}, currentReloaderReport)
	if err != nil {
		if apierrors.IsNotFound(err) {
			currentReloaderReport.Namespace = reloaderReportNamespace
			currentReloaderReport.Name = reloaderReportName
			currentReloaderReport.Spec = reloaderReport.Spec
			currentReloaderReport.Spec.ClusterNamespace = m.clusterNamespace
			currentReloaderReport.Spec.ClusterName = m.clusterName
			currentReloaderReport.Spec.ClusterType = m.clusterType
			currentReloaderReport.Labels = reloaderReport.Labels
			currentReloaderReport.Annotations = reloaderReport.Annotations
			return agentClient.Create(ctx, currentReloaderReport)
		}
		return err
	}

	currentReloaderReport.Namespace = reloaderReportNamespace
	currentReloaderReport.Name = reloaderReportName
	currentReloaderReport.Spec.ClusterType = m.clusterType
	currentReloaderReport.Spec.ResourcesToReload = reloaderReport.Spec.ResourcesToReload
	currentReloaderReport.Labels = reloaderReport.Labels
	currentReloaderReport.Annotations = reloaderReport.Annotations

	return agentClient.Update(ctx, currentReloaderReport)
}

// evaluateReloaderInstance evaluates reloader instance.
// - Updates reloaderMap => Deployment/StatefulSet/DaemonSet each reloader is currently referencing
// - Updates resourceMap => for each Deployment/StatefulSet/DaemonSet list of mounted ConfigMaps/Secrets
// - Updates volumeMap => for each mounted ConfigMap/Secret list of Deployments/StatefulSets/DaemonSets
// currently mounting it
func (m *manager) evaluateReloaderInstance(ctx context.Context, reloaderName string) error {
	reloader := &libsveltosv1beta1.Reloader{}

	logger := m.log.WithValues("reloader", reloaderName)
	logger.V(logs.LogDebug).Info("evaluating")

	err := m.localClient.Get(ctx, types.NamespacedName{Name: reloaderName}, reloader)
	if err != nil {
		if apierrors.IsNotFound(err) {
			m.cleanReloaderMap(reloaderName)
			m.cleanResourceMap(reloaderName)
			return nil
		}
		return err
	}

	if !reloader.DeletionTimestamp.IsZero() {
		m.cleanReloaderMap(reloaderName)
		m.cleanResourceMap(reloaderName)
		return nil
	}

	reloaderRef := getReloaderObjectReference(reloaderName)

	currentResources := &libsveltosset.Set{}
	// Walk over all Deployment/StatefulSet/DaemonSet referenced by
	// this Reloader instance
	for i := range reloader.Spec.ReloaderInfo {
		resource := getObjectRef(&reloader.Spec.ReloaderInfo[i])
		currentResources.Insert(&resource)

		// Add Reloader as a consumer for Deployment/StatefulSet/DaemonSet
		// More than one ClusterProfile migth be deploying such Deployment/
		// StatefulSet/DaemonSet in this managed cluster. And more than one
		// ClusterProfile might have reloader knob set.
		s := m.resourceMap[resource]
		if s == nil {
			s = &libsveltosset.Set{}
			m.resourceMap[resource] = s
		}
		m.resourceMap[resource].Insert(reloaderRef)

		err := m.updateVolumeMap(ctx, &reloader.Spec.ReloaderInfo[i])
		if err != nil {
			return err
		}

		// Get list of Deployment/StatefulSet/DaemonSet previously
		// referenced by this Reloader instance.
		var toBeRemoved []corev1.ObjectReference
		if v, ok := m.reloaderMap[*reloaderRef]; ok {
			// Compare list of Deployment/StatefulSet/DaemonSet currently referenced
			// and previously referenced.
			toBeRemoved = v.Difference(currentResources)
		}

		for i := range toBeRemoved {
			reloaderSet := m.resourceMap[toBeRemoved[i]]
			if reloaderSet == nil {
				continue
			}
			reloaderSet.Erase(reloaderRef)
			if reloaderSet.Len() == 0 {
				// Since no Reloader is referencing Deployment/StatefulSet/DaemonSet
				// anymore, clean volumeMap as well.
				// volumeMap contains all ConfigMap/Secret mounted by watched
				// Deployment/StatefulSet/DaemonSet
				delete(m.resourceMap, toBeRemoved[i])
				m.cleanVolumeMap(&toBeRemoved[i])
			}
		}
	}
	m.reloaderMap[*reloaderRef] = currentResources

	return nil
}

func getReloaderObjectReference(reloaderName string) *corev1.ObjectReference {
	return &corev1.ObjectReference{
		Kind:       libsveltosv1beta1.ReloaderKind,
		APIVersion: libsveltosv1beta1.GroupVersion.String(),
		Name:       reloaderName,
	}
}

func getObjectRef(reloaderInfo *libsveltosv1beta1.ReloaderInfo) corev1.ObjectReference {
	return corev1.ObjectReference{
		Kind:       reloaderInfo.Kind,
		Namespace:  reloaderInfo.Namespace,
		Name:       reloaderInfo.Name,
		APIVersion: appsv1.SchemeGroupVersion.String(), // Deployments/StatefulSet/DaemonSet are all apps/v1
	}
}

func (m *manager) updateVolumeMap(ctx context.Context,
	reloaderInfo *libsveltosv1beta1.ReloaderInfo) error {

	volumes, err := m.getResourceVolumeMounts(ctx, reloaderInfo)
	if err != nil {
		return err
	}

	envRef, err := m.getResourceEnvReferences(ctx, reloaderInfo)
	if err != nil {
		return err
	}

	volumes = append(volumes, envRef...)

	ref := getObjectRef(reloaderInfo)

	for i := range volumes {
		v := &volumes[i]
		s := m.volumeMap[*v]
		if s == nil {
			s = &libsveltosset.Set{}
			m.volumeMap[*v] = s
		}
		m.volumeMap[*v].Insert(&ref)
	}

	return nil
}

func (m *manager) getResourceVolumeMounts(ctx context.Context,
	reloaderInfo *libsveltosv1beta1.ReloaderInfo,
) ([]corev1.ObjectReference, error) {

	switch reloaderInfo.Kind {
	case DeploymentKind:
		return m.getDeploymentVolumeMounts(ctx, reloaderInfo)
	case StatefulSetKind:
		return m.getStatufulSetVolumeMounts(ctx, reloaderInfo)
	case DaemonSetKind:
		return m.getDaemonSetVolumeMounts(ctx, reloaderInfo)
	}

	return nil, fmt.Errorf("unknown reloaderInfo")
}

func (m *manager) getResourceEnvReferences(ctx context.Context,
	reloaderInfo *libsveltosv1beta1.ReloaderInfo,
) ([]corev1.ObjectReference, error) {

	switch reloaderInfo.Kind {
	case DeploymentKind:
		return m.getDeploymentEnvReferences(ctx, reloaderInfo)
	case StatefulSetKind:
		return m.getStatufulSetEnvReferences(ctx, reloaderInfo)
	case DaemonSetKind:
		return m.getDaemonSetEnvReferences(ctx, reloaderInfo)
	}

	return nil, fmt.Errorf("unknown reloaderInfo")
}

func (m *manager) getVolumes(resource client.Object, namespace string,
	mountedVolumes []corev1.Volume) []corev1.ObjectReference {

	volumes := make([]corev1.ObjectReference, 0)
	for i := range mountedVolumes {
		volume := mountedVolumes[i]
		if volume.ConfigMap != nil {
			configMap := corev1.ObjectReference{
				Kind:       ConfigMapKind,
				Name:       volume.ConfigMap.Name,
				Namespace:  resource.GetNamespace(),
				APIVersion: corev1.SchemeGroupVersion.String(),
			}
			volumes = append(volumes, configMap)
		}
		if volume.Secret != nil {
			secret := corev1.ObjectReference{
				Kind:       SecretKind,
				Name:       volume.Secret.SecretName,
				Namespace:  resource.GetNamespace(),
				APIVersion: corev1.SchemeGroupVersion.String(),
			}
			volumes = append(volumes, secret)
		}
		if volume.Projected != nil {
			volumes = append(volumes, m.getProjectedVolumes(namespace, volume.Projected)...)
		}
	}

	return volumes
}

func (m *manager) getProjectedVolumes(namespace string, projected *corev1.ProjectedVolumeSource) []corev1.ObjectReference {
	volumes := make([]corev1.ObjectReference, 0)
	for i := range projected.Sources {
		source := &projected.Sources[i]
		if source.ConfigMap != nil {
			configMap := corev1.ObjectReference{
				Kind:       ConfigMapKind,
				Name:       source.ConfigMap.Name,
				Namespace:  namespace,
				APIVersion: corev1.SchemeGroupVersion.String(),
			}
			volumes = append(volumes, configMap)
		} else if source.Secret != nil {
			secret := corev1.ObjectReference{
				Kind:       SecretKind,
				Name:       source.Secret.Name,
				Namespace:  namespace,
				APIVersion: corev1.SchemeGroupVersion.String(),
			}
			volumes = append(volumes, secret)
		}
	}

	return volumes
}

// getStatufulSetVolumeMounts returns list of ConfigMaps/Secrets mounted by
// a StatefulSet
func (m *manager) getStatufulSetVolumeMounts(ctx context.Context,
	reloaderInfo *libsveltosv1beta1.ReloaderInfo,
) ([]corev1.ObjectReference, error) {

	statufulSet := &appsv1.StatefulSet{}
	err := m.reloaderTargetsClient.Get(ctx,
		types.NamespacedName{Namespace: reloaderInfo.Namespace, Name: reloaderInfo.Name}, statufulSet)
	if err != nil {
		return nil, err
	}

	return m.getVolumes(statufulSet, reloaderInfo.Namespace, statufulSet.Spec.Template.Spec.Volumes), nil
}

// getDeploymentVolumeMounts returns list of ConfigMaps/Secrets mounted by
// a Deployment
func (m *manager) getDeploymentVolumeMounts(ctx context.Context,
	reloaderInfo *libsveltosv1beta1.ReloaderInfo,
) ([]corev1.ObjectReference, error) {

	depl := &appsv1.Deployment{}
	err := m.reloaderTargetsClient.Get(ctx,
		types.NamespacedName{Namespace: reloaderInfo.Namespace, Name: reloaderInfo.Name}, depl)
	if err != nil {
		return nil, err
	}

	return m.getVolumes(depl, reloaderInfo.Namespace, depl.Spec.Template.Spec.Volumes), nil
}

// getDaemonSetVolumeMounts returns list of ConfigMaps/Secrets mounted by
// a DaemonSet
func (m *manager) getDaemonSetVolumeMounts(ctx context.Context,
	reloaderInfo *libsveltosv1beta1.ReloaderInfo,
) ([]corev1.ObjectReference, error) {

	daemonSet := &appsv1.DaemonSet{}
	err := m.reloaderTargetsClient.Get(ctx,
		types.NamespacedName{Namespace: reloaderInfo.Namespace, Name: reloaderInfo.Name}, daemonSet)
	if err != nil {
		return nil, err
	}

	return m.getVolumes(daemonSet, reloaderInfo.Namespace, daemonSet.Spec.Template.Spec.Volumes), nil
}

// getEnvReferences scans the list of containers for references to ConfigMaps
// and Secrets used as environment variables (via 'env' or 'envFrom') and returns
// a unique list of corev1.ObjectReference for each discovered object.
func (m *manager) getEnvReferences(resource client.Object, containers []corev1.Container,
) []corev1.ObjectReference {

	// Use a map to store references uniquely (Key: Kind/Name)
	uniqueRefs := make(map[string]corev1.ObjectReference)
	ns := resource.GetNamespace()

	// APIVersion is constant for corev1 objects
	apiVersion := corev1.SchemeGroupVersion.String()

	for i := range containers {
		container := &containers[i]
		// 1. Process explicit environment variables (.env)
		for _, env := range container.Env {
			if env.ValueFrom == nil {
				continue
			}

			// Check for ConfigMapKeyRef (single value from CM)
			if ref := env.ValueFrom.ConfigMapKeyRef; ref != nil {
				key := "ConfigMap/" + ref.Name
				uniqueRefs[key] = corev1.ObjectReference{
					Kind:       ConfigMapKind,
					Name:       ref.Name,
					Namespace:  ns,
					APIVersion: apiVersion,
				}
			}

			// Check for SecretKeyRef (single value from Secret)
			if ref := env.ValueFrom.SecretKeyRef; ref != nil {
				key := "Secret/" + ref.Name
				uniqueRefs[key] = corev1.ObjectReference{
					Kind:       SecretKind,
					Name:       ref.Name,
					Namespace:  ns,
					APIVersion: apiVersion,
				}
			}
		}

		// 2. Process environment variables from source (.envFrom)
		for _, envFrom := range container.EnvFrom {
			// Check for ConfigMapRef (all keys from CM)
			if ref := envFrom.ConfigMapRef; ref != nil {
				key := "ConfigMap/" + ref.Name
				uniqueRefs[key] = corev1.ObjectReference{
					Kind:       ConfigMapKind,
					Name:       ref.Name,
					Namespace:  ns,
					APIVersion: apiVersion,
				}
			}

			// Check for SecretRef (all keys from Secret)
			if ref := envFrom.SecretRef; ref != nil {
				key := "Secret/" + ref.Name
				uniqueRefs[key] = corev1.ObjectReference{
					Kind:       SecretKind,
					Name:       ref.Name,
					Namespace:  ns,
					APIVersion: apiVersion,
				}
			}
		}
	}

	// Convert map values back to a slice
	references := make([]corev1.ObjectReference, 0, len(uniqueRefs))
	for _, ref := range uniqueRefs {
		references = append(references, ref)
	}

	return references
}

// getStatufulSetEnvReferences returns list of ConfigMaps/Secrets mounted by
// a StatefulSet via environment references
func (m *manager) getStatufulSetEnvReferences(ctx context.Context,
	reloaderInfo *libsveltosv1beta1.ReloaderInfo,
) ([]corev1.ObjectReference, error) {

	statufulSet := &appsv1.StatefulSet{}
	err := m.reloaderTargetsClient.Get(ctx,
		types.NamespacedName{Namespace: reloaderInfo.Namespace, Name: reloaderInfo.Name}, statufulSet)
	if err != nil {
		return nil, err
	}

	envRefs := m.getEnvReferences(statufulSet, statufulSet.Spec.Template.Spec.Containers)
	envRefs = append(envRefs,
		m.getEnvReferences(statufulSet, statufulSet.Spec.Template.Spec.InitContainers)...)

	return envRefs, nil
}

// getDeploymentVolumeEnvReferences returns list of ConfigMaps/Secrets mounted by
// a Deployment via environment references
func (m *manager) getDeploymentEnvReferences(ctx context.Context,
	reloaderInfo *libsveltosv1beta1.ReloaderInfo,
) ([]corev1.ObjectReference, error) {

	depl := &appsv1.Deployment{}
	err := m.reloaderTargetsClient.Get(ctx,
		types.NamespacedName{Namespace: reloaderInfo.Namespace, Name: reloaderInfo.Name}, depl)
	if err != nil {
		return nil, err
	}

	envRefs := m.getEnvReferences(depl, depl.Spec.Template.Spec.Containers)
	envRefs = append(envRefs,
		m.getEnvReferences(depl, depl.Spec.Template.Spec.InitContainers)...)

	return envRefs, nil
}

// getDaemonSetEnvReferences returns list of ConfigMaps/Secrets mounted by
// a DaemonSet via environment references
func (m *manager) getDaemonSetEnvReferences(ctx context.Context,
	reloaderInfo *libsveltosv1beta1.ReloaderInfo,
) ([]corev1.ObjectReference, error) {

	daemonSet := &appsv1.DaemonSet{}
	err := m.reloaderTargetsClient.Get(ctx,
		types.NamespacedName{Namespace: reloaderInfo.Namespace, Name: reloaderInfo.Name}, daemonSet)
	if err != nil {
		return nil, err
	}

	envRefs := m.getEnvReferences(daemonSet, daemonSet.Spec.Template.Spec.Containers)
	envRefs = append(envRefs,
		m.getEnvReferences(daemonSet, daemonSet.Spec.Template.Spec.InitContainers)...)

	return envRefs, nil
}

// cleanReloaderMap stops tracking Reloader.
// reloaderMap keeps track of all Reloader instance and for each
// reloader instance list of Deployment/StatefulSet/DaemonSet referenced
// by the reloader
func (m *manager) cleanReloaderMap(reloaderName string) {
	objRef := getReloaderObjectReference(reloaderName)
	delete(m.reloaderMap, *objRef)
}

// cleanResourceMap cleans resourceMap by removing reloader.
// Reloader contains Deployment/StatefulSet/DaemonSet instances
// that needs to be reloaded if a mounted ConfigMap/Secret changes.
// resourceMap contains for each Deployment/StatefulSet/DaemonSet list
// of reloader instances referencing it.
func (m *manager) cleanResourceMap(reloaderName string) {
	objRef := getReloaderObjectReference(reloaderName)

	// r is a ObjectReference for a Deployment/StatefulSet/DaemonSet
	for r := range m.resourceMap {
		reloaderSet := m.resourceMap[r]
		reloaderSet.Erase(objRef)
		if reloaderSet.Len() == 0 {
			// Since no Reloader is referencing Deployment/StatefulSet/DaemonSet
			// anymore, clean volumeMap as well.
			// volumeMap contains all ConfigMap/Secret mounted by watched
			// Deployment/StatefulSet/DaemonSet
			delete(m.resourceMap, r)
			m.cleanVolumeMap(&r)
		}
	}
}

// cleanVolumeMap cleans volumeMap by removing resource.
// Resource represents a Deployment/StatefulSet/DaemonSet.
// volumeMap contains all ConfigMap/Secret instances mounted by
// Deployments/StatefulSets/DaemonSets referenced by a Reloader.
func (m *manager) cleanVolumeMap(resource *corev1.ObjectReference) {
	for r := range m.volumeMap {
		resourceSet := m.volumeMap[r]
		resourceSet.Erase(resource)
		if resourceSet.Len() == 0 {
			delete(m.volumeMap, r)
		}
	}
}

// Agentless mode prevents automatic Reloaders replication to managed clusters.
// To ensure proper evaluation, each sveltos-agent requires knowledge of the Reloaders
// intended for its specific cluster. The addon-controller component creates a ConfigMap containing
// this information. This method retrieves and returns the list of Reloader instances
// defined in that ConfigMap for the current cluster.
func (m *manager) getCurrentReloaders(ctx context.Context) (map[string]bool, error) {
	configMapNamespace := m.clusterNamespace
	configMapName := mgmtagent.GetConfigMapName(m.clusterName, m.clusterType)
	currentConfigMap := &corev1.ConfigMap{}
	err := m.localClient.Get(ctx, types.NamespacedName{Namespace: configMapNamespace, Name: configMapName}, currentConfigMap)
	if err != nil {
		m.log.V(logs.LogDebug).Info(fmt.Sprintf("failed to get configMap: %v", err))
		return nil, err
	}

	// Build map of Reloaders currently for this cluster
	currentReloaders := map[string]bool{}
	for k := range currentConfigMap.Data {
		if mgmtagent.IsReloaderEntry(k) {
			currentReloaders[currentConfigMap.Data[k]] = true
		}
	}

	return currentReloaders, nil
}
