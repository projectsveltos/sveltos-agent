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

package evaluation_test

import (
	"fmt"
	"reflect"
	goruntime "runtime"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2/textlogger"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
	"github.com/projectsveltos/libsveltos/lib/mgmtagent"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

var (
	deploymentReplicaCheck = `
function evaluate()
    local statuses = {}
    for _, resource in ipairs(resources) do
	  local status = "Progressing"
	  local message = ""
	  if resource.status ~= nil then
        if resource.status.availableReplicas ~= nil then
          if resource.status.availableReplicas == resource.spec.replicas then
            status="Healthy"
          end
          if resource.status.availableReplicas ~= resource.spec.replicas then
            message = "expected replicas: " .. resource.spec.replicas .. " available: " .. resource.status.availableReplicas
            status="Progressing"
          end
        end
	  end

	  table.insert(statuses, {resource=resource, status =  status, message = message})
	end

	local hs = {}
	if #statuses > 0 then
	  hs.resources = statuses
	end
    return hs
end
`

	// Credit to argoCD. Using this to validate any script used in argoCD can be used here.
	clusterCheck = `
function getStatusBasedOnPhase(obj, hs)
    status = "Progressing"
    message = "Waiting for clusters"
    if obj.status ~= nil and obj.status.phase ~= nil then
        if obj.status.phase == "Provisioned" then
            status = "Healthy"
            message = "Cluster is running"
        end
        if obj.status.phase == "Failed" then
            status = "Degraded"
            message = ""
        end
    end
    return status, message
end

function evaluate()
	local statuses = {}

	for _, resource in ipairs(resources) do
	  if resource.spec.paused ~= nil and obj.spec.paused then
	    table.insert(statuses, {resource=resource, status="Suspended", message="Cluster is paused"})
      else
        status,message = getStatusBasedOnPhase(resource)
        table.insert(statuses, {resource=resource, status=status, message=message})
	  end
	end

	local hs = {}
	if #statuses > 0 then
	  hs.resources = statuses
	end
	return hs
end
`

	cluster_degraded = `apiVersion: cluster.x-k8s.io/v1alpha3
kind: Cluster
metadata:
  labels:
    app.kubernetes.io/managed-by: Helm
    app.kubernetes.io/version: 0.3.11
    argocd.argoproj.io/instance: test
    cluster.x-k8s.io/cluster-name: test
  name: test
  namespace: test
spec:
  clusterNetwork:
    pods:
      cidrBlocks:
        - 10.20.10.0/19
    services:
      cidrBlocks:
        - 10.10.10.0/19
  controlPlaneRef:
    apiVersion: controlplane.cluster.x-k8s.io/v1alpha3
    kind: KubeadmControlPlane
  infrastructureRef:
    apiVersion: infrastructure.cluster.x-k8s.io/v1alpha3
    kind: VSphereCluster
status:
  conditions:
    - lastTransitionTime: '2020-12-21T07:41:10Z'
      status: 'False'
      message: "Error message"
      type: Ready
    - lastTransitionTime: '2020-12-29T09:16:28Z'
      status: 'True'
      type: ControlPlaneReady
    - lastTransitionTime: '2020-11-24T09:15:24Z'
      status: 'True'
      type: InfrastructureReady
  controlPlaneInitialized: true
  controlPlaneReady: true
  infrastructureReady: true
  observedGeneration: 4
  phase: Failed`
)

var _ = Describe("Manager: healthcheck evaluation", func() {
	var healthCheck *libsveltosv1beta1.HealthCheck
	var clusterNamespace string
	var clusterName string
	var clusterType libsveltosv1beta1.ClusterType

	BeforeEach(func() {
		evaluation.Reset()
		clusterNamespace = randomString()
		clusterName = randomString()
		clusterType = libsveltosv1beta1.ClusterTypeCapi
	})

	AfterEach(func() {
		if healthCheck != nil {
			err := testEnv.Delete(ctx, healthCheck)
			if err != nil {
				Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}
		}
	})

	It("GetResourceHealthStatus: evaluates Cluster as degraded", func() {
		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		cluster, err := k8s_utils.GetUnstructured([]byte(cluster_degraded))
		Expect(err).To(BeNil())

		var status *evaluation.HealthStatus
		status, err = evaluation.GetResourceHealthStatuses(manager, []*unstructured.Unstructured{cluster},
			clusterCheck, true, true)
		Expect(err).To(BeNil())
		Expect(status).ToNot(BeNil())
		Expect(len(status.Resources)).To(Equal(1))
		Expect(status.Resources[0].Status).To(Equal(libsveltosv1beta1.HealthStatusDegraded))
	})

	It("GetResourceHealthStatus: evaluates Deployment in HealthStatusHealthy state", func() {
		var replicas int32 = 3
		var availableReplicas = 3
		depl := getDeployment(replicas, int32(availableReplicas))
		addTypeInformationToObject(scheme, depl)

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		var content map[string]interface{}
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(depl)
		Expect(err).To(BeNil())
		Expect(content).ToNot(BeNil())

		var u unstructured.Unstructured
		u.SetUnstructuredContent(content)

		var status *evaluation.HealthStatus
		status, err = evaluation.GetResourceHealthStatuses(manager, []*unstructured.Unstructured{&u},
			deploymentReplicaCheck, true, true)
		Expect(err).To(BeNil())
		Expect(status).ToNot(BeNil())
		Expect(len(status.Resources)).To(Equal(1))
		Expect(status.Resources[0].Status).To(Equal(libsveltosv1beta1.HealthStatusHealthy))
	})

	It("GetResourceHealthStatus: evaluates Deployment in HealthStatusProgressing state", func() {
		var replicas int32 = 3
		var availableReplicas = 1
		depl := getDeployment(replicas, int32(availableReplicas))
		addTypeInformationToObject(scheme, depl)

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		var content map[string]interface{}
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(depl)
		Expect(err).To(BeNil())
		Expect(content).ToNot(BeNil())

		var u unstructured.Unstructured
		u.SetUnstructuredContent(content)

		var status *evaluation.HealthStatus
		status, err = evaluation.GetResourceHealthStatuses(manager, []*unstructured.Unstructured{&u},
			deploymentReplicaCheck, false, true)
		Expect(err).To(BeNil())
		Expect(status).ToNot(BeNil())
		Expect(len(status.Resources)).To(Equal(1))
		Expect(status.Resources[0].Status).To(Equal(libsveltosv1beta1.HealthStatusProgressing))
		Expect(status.Resources[0].Message).To(Equal("expected replicas: 3 available: 1"))
	})

	It("GetResourceHealthStatus: without collectResources only the resource identity is kept", func() {
		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		// More than one chunk of 50, so trimming is exercised across chunk boundaries
		const numResources = 120
		resources := make([]*unstructured.Unstructured, numResources)
		for i := 0; i < numResources; i++ {
			depl := getDeployment(3, 3)
			depl.Name = fmt.Sprintf("depl-%d", i)
			addTypeInformationToObject(scheme, depl)

			content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(depl)
			Expect(err).To(BeNil())
			resources[i] = &unstructured.Unstructured{Object: content}
		}

		for _, canSplit := range []bool{true, false} {
			status, err := evaluation.GetResourceHealthStatuses(manager, resources, deploymentReplicaCheck,
				canSplit, false)
			Expect(err).To(BeNil())
			Expect(status).ToNot(BeNil())
			Expect(len(status.Resources)).To(Equal(numResources))

			for i := range status.Resources {
				result := status.Resources[i]
				Expect(result.Status).To(Equal(libsveltosv1beta1.HealthStatusHealthy))
				Expect(result.Resource.GetAPIVersion()).To(Equal(resources[i].GetAPIVersion()))
				Expect(result.Resource.GetKind()).To(Equal(resources[i].GetKind()))
				Expect(result.Resource.GetName()).To(Equal(resources[i].GetName()))
				Expect(result.Resource.GetNamespace()).To(Equal(resources[i].GetNamespace()))

				// Nothing but identity is left
				Expect(result.Resource.Object).To(HaveLen(3))
				Expect(result.Resource.Object).To(HaveKey("apiVersion"))
				Expect(result.Resource.Object).To(HaveKey("kind"))
				Expect(result.Resource.Object).To(HaveKey("metadata"))
				Expect(result.Resource.Object["metadata"]).To(HaveLen(2))
			}
		}
	})

	It("GetResourceHealthStatus: garbage collection is forced once per evaluation, and only for many resources", func() {
		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		newResources := func(count int) []*unstructured.Unstructured {
			resources := make([]*unstructured.Unstructured, count)
			for i := 0; i < count; i++ {
				depl := getDeployment(3, 3)
				depl.Name = fmt.Sprintf("depl-%d", i)
				addTypeInformationToObject(scheme, depl)

				content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(depl)
				Expect(err).To(BeNil())
				resources[i] = &unstructured.Unstructured{Object: content}
			}
			return resources
		}

		forcedGCs := func(resources []*unstructured.Unstructured, canSplit bool) uint32 {
			var before, after goruntime.MemStats
			goruntime.ReadMemStats(&before)
			_, err := evaluation.GetResourceHealthStatuses(manager, resources, deploymentReplicaCheck, canSplit, false)
			Expect(err).To(BeNil())
			goruntime.ReadMemStats(&after)
			return after.NumForcedGC - before.NumForcedGC
		}

		// Above the threshold: one collection per evaluation, not one per chunk of 50
		large := newResources(evaluation.LuaGCObjectThreshold + 20)
		Expect(forcedGCs(large, true)).To(Equal(uint32(1)))
		Expect(forcedGCs(large, false)).To(Equal(uint32(1)))

		// At or below the threshold: no forced collection
		small := newResources(evaluation.LuaGCObjectThreshold)
		Expect(forcedGCs(small, true)).To(Equal(uint32(0)))
		Expect(forcedGCs(small, false)).To(Equal(uint32(0)))

		Expect(forcedGCs(newResources(1), true)).To(Equal(uint32(0)))
		Expect(forcedGCs([]*unstructured.Unstructured{}, true)).To(Equal(uint32(0)))
	})

	It("GetResourceHealthStatus: with collectResources the whole resource is kept", func() {
		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		depl := getDeployment(3, 3)
		addTypeInformationToObject(scheme, depl)
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(depl)
		Expect(err).To(BeNil())
		resources := []*unstructured.Unstructured{{Object: content}}

		for _, canSplit := range []bool{true, false} {
			var status *evaluation.HealthStatus
			status, err = evaluation.GetResourceHealthStatuses(manager, resources, deploymentReplicaCheck,
				canSplit, true)
			Expect(err).To(BeNil())
			Expect(len(status.Resources)).To(Equal(1))

			var found bool
			_, found, err = unstructured.NestedMap(status.Resources[0].Resource.Object, "spec")
			Expect(err).To(BeNil())
			Expect(found).To(BeTrue())
			Expect(status.Resources[0].Resource.GetLabels()).To(Equal(depl.Labels))
		}
	})

	It("GetResourceHealthStatus: without collectResources a cluster scoped resource has no namespace", func() {
		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		node := &unstructured.Unstructured{}
		node.SetAPIVersion("v1")
		node.SetKind("Node")
		node.SetName(randomString())
		node.SetLabels(map[string]string{randomString(): randomString()})

		status, err := evaluation.GetResourceHealthStatuses(manager, []*unstructured.Unstructured{node},
			deploymentReplicaCheck, true, false)
		Expect(err).To(BeNil())
		Expect(len(status.Resources)).To(Equal(1))

		resource := status.Resources[0].Resource
		Expect(resource.GetKind()).To(Equal("Node"))
		Expect(resource.GetName()).To(Equal(node.GetName()))
		Expect(resource.GetNamespace()).To(BeEmpty())
		Expect(resource.GetLabels()).To(BeEmpty())
	})

	It("fetchHealthCheckResources: fetches all resources mathing label selectors", func() {
		namespaces := make([]string, 0)

		namespace := randomString()
		labels := map[string]string{
			randomString(): randomString(),
			randomString(): randomString(),
		}
		labelFilters := make([]libsveltosv1beta1.LabelFilter, 0)
		for k := range labels {
			labelFilters = append(labelFilters, libsveltosv1beta1.LabelFilter{
				Key: k, Operation: libsveltosv1beta1.OperationEqual, Value: labels[k],
			})
		}

		By("Create namespace")
		createNamespace(namespace)

		namespaces = append(namespaces, namespace)
		matchingServices := 3
		By(fmt.Sprintf("Creating %d services in the correct namespace with proper labels", matchingServices))
		for i := 0; i < matchingServices; i++ {
			service := getService()
			service.Namespace = namespace
			service.Labels = labels
			Expect(testEnv.Create(ctx, service)).To(Succeed())
			addTypeInformationToObject(scheme, service)
		}

		By(fmt.Sprintf("Creating %d services in the incorrect namespace with proper labels", matchingServices))
		for i := 0; i < matchingServices; i++ {
			service := getService()
			randomNamespace := namespace + randomString()
			createNamespace(randomNamespace)
			service.Namespace = randomNamespace
			namespaces = append(namespaces, randomNamespace)
			service.Labels = labels
			Expect(testEnv.Create(ctx, service)).To(Succeed())
			addTypeInformationToObject(scheme, service)
		}

		By(fmt.Sprintf("Creating %d services in the correct namespace with wrong labels", matchingServices))
		for i := 0; i < matchingServices; i++ {
			service := getService()
			service.Namespace = namespace
			service.Labels = map[string]string{randomString(): randomString()}
			Expect(testEnv.Create(ctx, service)).To(Succeed())
			waitForObject(ctx, testEnv.Client, service)
			addTypeInformationToObject(scheme, service)
		}

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.HealthCheckSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:        "",
						Version:      apiVersionV1,
						Kind:         kindService,
						Namespace:    namespace,
						LabelFilters: labelFilters,
					},
				},
			},
		}

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		gvk := &schema.GroupVersionKind{
			Group:   "",
			Version: apiVersionV1,
			Kind:    kindService,
		}

		Expect(evaluation.StartWatcher(manager, ctx, evaluation.NewWatchKey(*gvk, ""))).To(Succeed())

		Eventually(func() bool {
			services, err := evaluation.FetchHealthCheckResources(manager, ctx, healthCheck)
			if err != nil {
				return false
			}
			return len(services) == matchingServices
		}, timeout, pollingInterval).Should(BeTrue())

		By("Deleting all created namespaces")
		for i := range namespaces {
			ns := &corev1.Namespace{}
			Expect(testEnv.Get(ctx, types.NamespacedName{Name: namespaces[i]}, ns)).To(Succeed())
			Expect(testEnv.Delete(ctx, ns)).To(Succeed())
		}
	})

	It("getHealthStatus: returns health status for matching resources", func() {
		namespace := randomString()
		createNamespace(namespace)

		By("Creating a deployment in healthy state")
		healthyDepl := getDeployment(1, 1)
		addTypeInformationToObject(scheme, healthyDepl)
		healthyDepl.Namespace = namespace
		Expect(testEnv.Create(ctx, healthyDepl)).To(Succeed())
		waitForObject(ctx, testEnv.Client, healthyDepl)

		healthyDepl.Status.AvailableReplicas = 1
		healthyDepl.Status.ReadyReplicas = 1
		healthyDepl.Status.Replicas = 1
		Expect(testEnv.Status().Update(ctx, healthyDepl)).To(Succeed())

		By("Creating a deployment in progressing state")
		progressingDepl := getDeployment(2, 0)
		addTypeInformationToObject(scheme, progressingDepl)
		progressingDepl.Namespace = namespace
		Expect(testEnv.Create(ctx, progressingDepl)).To(Succeed())
		waitForObject(ctx, testEnv.Client, progressingDepl)

		By("Creating an HealthCheck matching the Deployments")
		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.HealthCheckSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:     groupApps,
						Version:   apiVersionV1,
						Kind:      kindDeployment,
						Namespace: namespace,
					},
				},
				EvaluateHealth: deploymentReplicaCheck,
			},
		}

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		gvk := &schema.GroupVersionKind{
			Group:   groupApps,
			Version: apiVersionV1,
			Kind:    kindDeployment,
		}

		Expect(evaluation.StartWatcher(manager, ctx, evaluation.NewWatchKey(*gvk, ""))).To(Succeed())

		Eventually(func() bool {
			result, err := evaluation.GetHealthStatus(manager, ctx, healthCheck)
			if err != nil {
				return false
			}
			return len(result) == 2
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("getHealthStatus: returns health status containing resources", func() {
		namespace := randomString()
		createNamespace(namespace)

		By("Creating a deployment in healthy state")
		healthyDepl := getDeployment(1, 1)
		addTypeInformationToObject(scheme, healthyDepl)
		healthyDepl.Namespace = namespace
		Expect(testEnv.Create(ctx, healthyDepl)).To(Succeed())
		waitForObject(ctx, testEnv.Client, healthyDepl)

		healthyDepl.Status.AvailableReplicas = 1
		healthyDepl.Status.ReadyReplicas = 1
		healthyDepl.Status.Replicas = 1
		Expect(testEnv.Status().Update(ctx, healthyDepl)).To(Succeed())

		By("Creating a deployment in progressing state")
		progressingDepl := getDeployment(2, 0)
		addTypeInformationToObject(scheme, progressingDepl)
		progressingDepl.Namespace = namespace
		Expect(testEnv.Create(ctx, progressingDepl)).To(Succeed())
		waitForObject(ctx, testEnv.Client, progressingDepl)

		By("Creating an HealthCheck matching the Deployments")
		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.HealthCheckSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:     groupApps,
						Version:   apiVersionV1,
						Kind:      kindDeployment,
						Namespace: namespace,
					},
				},
				EvaluateHealth:   deploymentReplicaCheck,
				CollectResources: true,
			},
		}

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		gvk := &schema.GroupVersionKind{
			Group:   groupApps,
			Version: apiVersionV1,
			Kind:    kindDeployment,
		}

		Expect(evaluation.StartWatcher(manager, ctx, evaluation.NewWatchKey(*gvk, ""))).To(Succeed())

		Eventually(func() bool {
			statuses, err := evaluation.GetHealthStatus(manager, ctx, healthCheck)
			if err != nil {
				return false
			}
			if len(statuses) != 2 {
				return false
			}
			for i := range statuses {
				if statuses[i].Resource == nil {
					return false
				}
			}
			return true
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("applyFlapping: without Flapping set, returns rawStatuses unchanged and no pending", func() {
		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}

		deplRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}
		rawStatuses := []libsveltosv1beta1.ResourceStatus{
			{ObjectRef: *deplRef, HealthStatus: libsveltosv1beta1.HealthStatusDegraded},
		}

		finalStatuses, pending, err := evaluation.ApplyFlapping(manager, ctx, healthCheck, rawStatuses)
		Expect(err).ToNot(HaveOccurred())
		Expect(finalStatuses).To(Equal(rawStatuses))
		Expect(pending).To(BeNil())
	})

	It("applyFlapping: a new non-Healthy resource is held pending until it crosses the threshold", func() {
		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.HealthCheckSpec{
				Flapping: &libsveltosv1beta1.FlappingPolicy{ConsecutiveEvaluations: 3},
			},
		}

		deplRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}
		rawStatuses := []libsveltosv1beta1.ResourceStatus{
			{ObjectRef: *deplRef, HealthStatus: libsveltosv1beta1.HealthStatusDegraded, Message: "boom"},
		}

		finalStatuses, pending, err := evaluation.ApplyFlapping(manager, ctx, healthCheck, rawStatuses)
		Expect(err).ToNot(HaveOccurred())
		Expect(finalStatuses).To(BeEmpty())
		Expect(pending).To(HaveLen(1))
		Expect(pending[0].ObjectRef).To(Equal(*deplRef))
		Expect(pending[0].Message).To(Equal("boom"))
		Expect(pending[0].ConsecutiveCount).To(Equal(int32(1)))
	})

	It("applyFlapping: pending resource crosses the threshold and moves to the final statuses", func() {
		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.HealthCheckSpec{
				Flapping: &libsveltosv1beta1.FlappingPolicy{ConsecutiveEvaluations: 3},
			},
		}

		deplRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}

		healthCheckReport := &libsveltosv1beta1.HealthCheckReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:      healthCheck.Name,
				Namespace: sveltosNamespace,
			},
		}
		Expect(testEnv.Create(ctx, healthCheckReport)).To(Succeed())
		waitForObject(ctx, testEnv.Client, healthCheckReport)

		healthCheckReport.Status.PendingResourceStatuses = []libsveltosv1beta1.PendingResourceStatus{
			{ObjectRef: *deplRef, HealthStatus: libsveltosv1beta1.HealthStatusDegraded, ConsecutiveCount: 2},
		}
		Expect(testEnv.Status().Update(ctx, healthCheckReport)).To(Succeed())

		rawStatuses := []libsveltosv1beta1.ResourceStatus{
			{ObjectRef: *deplRef, HealthStatus: libsveltosv1beta1.HealthStatusDegraded, Message: "still broken"},
		}

		Eventually(func() bool {
			finalStatuses, pending, err := evaluation.ApplyFlapping(manager, ctx, healthCheck, rawStatuses)
			if err != nil {
				return false
			}
			return reflect.DeepEqual(finalStatuses, rawStatuses) && len(pending) == 0
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("applyFlapping: an already-confirmed resource stays reported without re-earning the threshold", func() {
		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.HealthCheckSpec{
				Flapping: &libsveltosv1beta1.FlappingPolicy{ConsecutiveEvaluations: 3},
			},
		}

		deplRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}

		healthCheckReport := &libsveltosv1beta1.HealthCheckReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:      healthCheck.Name,
				Namespace: sveltosNamespace,
			},
			Spec: libsveltosv1beta1.HealthCheckReportSpec{
				ResourceStatuses: []libsveltosv1beta1.ResourceStatus{
					{ObjectRef: *deplRef, HealthStatus: libsveltosv1beta1.HealthStatusDegraded},
				},
			},
		}
		Expect(testEnv.Create(ctx, healthCheckReport)).To(Succeed())
		waitForObject(ctx, testEnv.Client, healthCheckReport)

		// Status value changes (Degraded -> Progressing) but the resource was already
		// confirmed: it must stay reported on the very first evaluation, no re-debounce.
		rawStatuses := []libsveltosv1beta1.ResourceStatus{
			{ObjectRef: *deplRef, HealthStatus: libsveltosv1beta1.HealthStatusProgressing, Message: "still not healthy"},
		}

		Eventually(func() bool {
			finalStatuses, pending, err := evaluation.ApplyFlapping(manager, ctx, healthCheck, rawStatuses)
			if err != nil {
				return false
			}
			return reflect.DeepEqual(finalStatuses, rawStatuses) && len(pending) == 0
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("applyFlapping: a Healthy evaluation clears any pending count immediately", func() {
		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.HealthCheckSpec{
				Flapping: &libsveltosv1beta1.FlappingPolicy{ConsecutiveEvaluations: 3},
			},
		}

		deplRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}

		healthCheckReport := &libsveltosv1beta1.HealthCheckReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:      healthCheck.Name,
				Namespace: sveltosNamespace,
			},
		}
		Expect(testEnv.Create(ctx, healthCheckReport)).To(Succeed())
		waitForObject(ctx, testEnv.Client, healthCheckReport)

		healthCheckReport.Status.PendingResourceStatuses = []libsveltosv1beta1.PendingResourceStatus{
			{ObjectRef: *deplRef, HealthStatus: libsveltosv1beta1.HealthStatusDegraded, ConsecutiveCount: 2},
		}
		Expect(testEnv.Status().Update(ctx, healthCheckReport)).To(Succeed())

		rawStatuses := []libsveltosv1beta1.ResourceStatus{
			{ObjectRef: *deplRef, HealthStatus: libsveltosv1beta1.HealthStatusHealthy},
		}

		Eventually(func() bool {
			finalStatuses, pending, err := evaluation.ApplyFlapping(manager, ctx, healthCheck, rawStatuses)
			if err != nil {
				return false
			}
			return reflect.DeepEqual(finalStatuses, rawStatuses) && len(pending) == 0
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("applyFlapping: a resource no longer present in rawStatuses is dropped from both confirmed and pending", func() {
		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.HealthCheckSpec{
				Flapping: &libsveltosv1beta1.FlappingPolicy{ConsecutiveEvaluations: 3},
			},
		}

		confirmedRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}
		pendingRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}

		healthCheckReport := &libsveltosv1beta1.HealthCheckReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:      healthCheck.Name,
				Namespace: sveltosNamespace,
			},
			Spec: libsveltosv1beta1.HealthCheckReportSpec{
				ResourceStatuses: []libsveltosv1beta1.ResourceStatus{
					{ObjectRef: *confirmedRef, HealthStatus: libsveltosv1beta1.HealthStatusDegraded},
				},
			},
		}
		Expect(testEnv.Create(ctx, healthCheckReport)).To(Succeed())
		waitForObject(ctx, testEnv.Client, healthCheckReport)

		healthCheckReport.Status.PendingResourceStatuses = []libsveltosv1beta1.PendingResourceStatus{
			{ObjectRef: *pendingRef, HealthStatus: libsveltosv1beta1.HealthStatusDegraded, ConsecutiveCount: 1},
		}
		Expect(testEnv.Status().Update(ctx, healthCheckReport)).To(Succeed())

		Eventually(func() bool {
			finalStatuses, pending, err := evaluation.ApplyFlapping(manager, ctx, healthCheck, nil)
			if err != nil {
				return false
			}
			return len(finalStatuses) == 0 && len(pending) == 0
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("createHealthCheckReport creates healthCheckReport", func() {
		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		namespace := randomString()

		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.HealthCheckSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:     groupApps,
						Version:   apiVersionV1,
						Kind:      kindDeployment,
						Namespace: namespace,
					},
				},
			},
		}

		deplRef := &corev1.ObjectReference{
			Namespace:  namespace,
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}
		statuses := []libsveltosv1beta1.ResourceStatus{
			{ObjectRef: *deplRef, HealthStatus: libsveltosv1beta1.HealthStatusHealthy},
		}
		Expect(evaluation.CreateHealthCheckReport(manager, ctx, healthCheck, statuses, nil)).To(Succeed())

		Eventually(func() bool {
			healthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
			err := testEnv.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: healthCheck.Name},
				healthCheckReport)
			if err != nil {
				return false
			}
			return healthCheckReport.Status.Phase != nil
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("createHealthCheckReport updates healthCheckReport", func() {
		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		namespace := randomString()

		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.HealthCheckSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:     groupApps,
						Version:   apiVersionV1,
						Kind:      kindDeployment,
						Namespace: namespace,
					},
				},
			},
		}

		healthCheckReport := &libsveltosv1beta1.HealthCheckReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:      healthCheck.Name,
				Namespace: sveltosNamespace,
			},
		}

		Expect(testEnv.Create(ctx, healthCheckReport)).To(Succeed())
		waitForObject(ctx, testEnv.Client, healthCheckReport)

		deplRef := &corev1.ObjectReference{
			Namespace:  namespace,
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}
		statuses := []libsveltosv1beta1.ResourceStatus{
			{ObjectRef: *deplRef, HealthStatus: libsveltosv1beta1.HealthStatusHealthy},
		}
		Expect(evaluation.CreateHealthCheckReport(manager, ctx, healthCheck, statuses, nil)).To(Succeed())

		Eventually(func() bool {
			healthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
			err := testEnv.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: healthCheck.Name},
				healthCheckReport)
			if err != nil {
				return false
			}
			return healthCheckReport.Status.Phase != nil &&
				reflect.DeepEqual(healthCheckReport.Spec.ResourceStatuses, statuses)
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("patchHealthCheckReportAgentFailure sets AgentFailureMessage without touching Spec.ResourceStatuses, "+
		"and resets Phase so collectors redeliver it", func() {
		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}

		deplRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}
		statuses := []libsveltosv1beta1.ResourceStatus{
			{ObjectRef: *deplRef, HealthStatus: libsveltosv1beta1.HealthStatusHealthy},
		}
		processed := libsveltosv1beta1.ReportProcessed
		healthCheckReport := &libsveltosv1beta1.HealthCheckReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:      healthCheck.Name,
				Namespace: sveltosNamespace,
			},
			Spec: libsveltosv1beta1.HealthCheckReportSpec{
				ResourceStatuses: statuses,
			},
			Status: libsveltosv1beta1.HealthCheckReportStatus{
				// Already delivered once; collectors gated on Phase == Processed must see
				// this reset once a new failure is recorded.
				Phase: &processed,
			},
		}
		initObjects := []client.Object{healthCheckReport, healthCheck}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		evaluation.PatchHealthCheckReportAgentFailure(manager, ctx, healthCheck, fmt.Errorf("%s", agentFailureTestMessage))

		currentHealthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
		Expect(c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: healthCheck.Name},
			currentHealthCheckReport)).To(Succeed())
		Expect(currentHealthCheckReport.Status.AgentFailureMessage).ToNot(BeNil())
		Expect(*currentHealthCheckReport.Status.AgentFailureMessage).To(Equal(agentFailureTestMessage))
		Expect(currentHealthCheckReport.Spec.ResourceStatuses).To(Equal(statuses))
		Expect(currentHealthCheckReport.Status.Phase).ToNot(BeNil())
		Expect(*currentHealthCheckReport.Status.Phase).To(Equal(libsveltosv1beta1.ReportWaitingForDelivery))
	})

	It("a too large HealthCheckReport creates an empty HealthCheckReport carrying the failure when none exists yet",
		func() {
			healthCheck = &libsveltosv1beta1.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{
					Name: randomString(),
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(&libsveltosv1beta1.HealthCheckReport{}).WithObjects(healthCheck).Build()

			evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
				nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

			manager := evaluation.GetManager()
			Expect(manager).ToNot(BeNil())

			const resourceStatusesCount = 42
			evaluation.PatchHealthCheckReportAgentFailureIfTooLarge(manager, ctx, healthCheck, resourceStatusesCount,
				apierrors.NewRequestEntityTooLargeError("too big"))

			currentHealthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: healthCheck.Name},
				currentHealthCheckReport)).To(Succeed())
			Expect(currentHealthCheckReport.Spec.ResourceStatuses).To(BeEmpty())
			Expect(currentHealthCheckReport.Status.AgentFailureMessage).ToNot(BeNil())
			Expect(*currentHealthCheckReport.Status.AgentFailureMessage).To(
				ContainSubstring("HealthCheckReport with 42 resource statuses"))
			Expect(currentHealthCheckReport.Status.Phase).ToNot(BeNil())
			Expect(*currentHealthCheckReport.Status.Phase).To(Equal(libsveltosv1beta1.ReportWaitingForDelivery))
		})

	It("a too large HealthCheckReport leaves the resource statuses of an existing HealthCheckReport as they were",
		func() {
			healthCheck = &libsveltosv1beta1.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{
					Name: randomString(),
				},
			}
			statuses := []libsveltosv1beta1.ResourceStatus{{
				ObjectRef: corev1.ObjectReference{
					Namespace:  randomString(),
					Name:       randomString(),
					APIVersion: apiVersionAppsV1,
					Kind:       kindDeployment,
				},
				HealthStatus: libsveltosv1beta1.HealthStatusHealthy,
			}}
			healthCheckReport := &libsveltosv1beta1.HealthCheckReport{
				ObjectMeta: metav1.ObjectMeta{
					Name:      healthCheck.Name,
					Namespace: sveltosNamespace,
				},
				Spec: libsveltosv1beta1.HealthCheckReportSpec{
					ResourceStatuses: statuses,
				},
			}
			initObjects := []client.Object{healthCheckReport, healthCheck}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
				WithObjects(initObjects...).Build()

			evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
				nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

			manager := evaluation.GetManager()
			Expect(manager).ToNot(BeNil())

			evaluation.PatchHealthCheckReportAgentFailureIfTooLarge(manager, ctx, healthCheck, 100000,
				apierrors.NewRequestEntityTooLargeError("too big"))

			currentHealthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: healthCheck.Name},
				currentHealthCheckReport)).To(Succeed())
			Expect(currentHealthCheckReport.Spec.ResourceStatuses).To(Equal(statuses))
			Expect(currentHealthCheckReport.Status.AgentFailureMessage).ToNot(BeNil())
			Expect(*currentHealthCheckReport.Status.AgentFailureMessage).To(ContainSubstring("too large to be stored"))
		})

	It("a HealthCheck error that is not about the size does not create a HealthCheckReport", func() {
		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(healthCheck).Build()

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		evaluation.PatchHealthCheckReportAgentFailureIfTooLarge(manager, ctx, healthCheck, 1,
			fmt.Errorf("some other failure"))

		currentHealthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
		err := c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: healthCheck.Name},
			currentHealthCheckReport)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("patchHealthCheckReportAgentFailure is a no-op when HealthCheckReport does not exist yet", func() {
		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(healthCheck).Build()

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		evaluation.PatchHealthCheckReportAgentFailure(manager, ctx, healthCheck, fmt.Errorf("%s", agentFailureTestMessage))

		currentHealthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
		err := c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: healthCheck.Name},
			currentHealthCheckReport)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("patchHealthCheckReportAgentFailure is a no-op when the error message is unchanged", func() {
		// Otherwise a persistently-failing evaluation would reset Phase every single cycle, and
		// the collector would keep refetching and redelivering the same unchanged report forever
		// instead of settling once it's actually been delivered.
		sameMsg := agentFailureTestMessage
		processed := libsveltosv1beta1.ReportProcessed
		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
		healthCheckReport := &libsveltosv1beta1.HealthCheckReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:      healthCheck.Name,
				Namespace: sveltosNamespace,
			},
			Status: libsveltosv1beta1.HealthCheckReportStatus{
				AgentFailureMessage: &sameMsg,
				Phase:               &processed,
			},
		}
		initObjects := []client.Object{healthCheckReport, healthCheck}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		evaluation.PatchHealthCheckReportAgentFailure(manager, ctx, healthCheck, fmt.Errorf("%s", sameMsg))

		currentHealthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
		Expect(c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: healthCheck.Name},
			currentHealthCheckReport)).To(Succeed())
		Expect(currentHealthCheckReport.Status.Phase).ToNot(BeNil())
		Expect(*currentHealthCheckReport.Status.Phase).To(Equal(libsveltosv1beta1.ReportProcessed))
	})

	It("createHealthCheckReport clears AgentFailureMessage on success", func() {
		namespace := randomString()
		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.HealthCheckSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:     groupApps,
						Version:   apiVersionV1,
						Kind:      kindDeployment,
						Namespace: namespace,
					},
				},
			},
		}

		staleMsg := staleAgentFailureMessage
		healthCheckReport := &libsveltosv1beta1.HealthCheckReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:      healthCheck.Name,
				Namespace: sveltosNamespace,
			},
			Status: libsveltosv1beta1.HealthCheckReportStatus{
				AgentFailureMessage: &staleMsg,
			},
		}
		initObjects := []client.Object{healthCheckReport, healthCheck}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		deplRef := &corev1.ObjectReference{
			Namespace:  namespace,
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}
		statuses := []libsveltosv1beta1.ResourceStatus{
			{ObjectRef: *deplRef, HealthStatus: libsveltosv1beta1.HealthStatusHealthy},
		}
		Expect(evaluation.CreateHealthCheckReport(manager, ctx, healthCheck, statuses, nil)).To(Succeed())

		currentHealthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
		Expect(c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: healthCheck.Name},
			currentHealthCheckReport)).To(Succeed())
		Expect(currentHealthCheckReport.Status.AgentFailureMessage).To(BeNil())
		Expect(currentHealthCheckReport.Spec.ResourceStatuses).To(Equal(statuses))
	})

	It("sendHealthCheckReport sends HealthCheckReport to management cluster", func() {
		createNamespace(clusterNamespace)

		healthCheck = &libsveltosv1beta1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.HealthCheckSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:   "",
						Version: apiVersionV1,
						Kind:    kindNamespace,
					},
				},
				// Not used by test
				EvaluateHealth: randomString(),
			},
		}
		Expect(testEnv.Create(ctx, healthCheck)).To(Succeed())
		waitForObject(ctx, testEnv.Client, healthCheck)

		phase := libsveltosv1beta1.ReportDelivering
		healthCheckReport := &libsveltosv1beta1.HealthCheckReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: sveltosNamespace,
				Name:      healthCheck.Name,
			},
			Spec: libsveltosv1beta1.HealthCheckReportSpec{
				HealthCheckName: healthCheck.Name,
			},
			Status: libsveltosv1beta1.HealthCheckReportStatus{
				Phase: &phase,
			},
		}

		Expect(testEnv.Create(ctx, healthCheckReport)).To(Succeed())
		waitForObject(ctx, testEnv.Client, healthCheckReport)

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)
		manager := evaluation.GetManager()

		Expect(evaluation.SendHealthCheckReport(manager, ctx, healthCheck)).To(Succeed())

		// SendHealthCheckReport creates healthCheckReport in manager.clusterNamespace

		// Use Eventually so cache is in sync
		healthCheckReportName := libsveltosv1beta1.GetHealthCheckReportName(healthCheck.Name, clusterName, &clusterType)
		Eventually(func() error {
			currentHealthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
			return testEnv.Get(ctx,
				types.NamespacedName{Namespace: clusterNamespace, Name: healthCheckReportName}, currentHealthCheckReport)
		}, timeout, pollingInterval).Should(BeNil())

		currentHealthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
		Expect(testEnv.Get(ctx,
			types.NamespacedName{Namespace: clusterNamespace, Name: healthCheckReportName}, currentHealthCheckReport)).To(Succeed())
		Expect(currentHealthCheckReport.Spec.ClusterName).To(Equal(clusterName))
		Expect(currentHealthCheckReport.Spec.ClusterNamespace).To(Equal(clusterNamespace))
		Expect(currentHealthCheckReport.Spec.HealthCheckName).To(Equal(healthCheck.Name))
		Expect(currentHealthCheckReport.Spec.ClusterType).To(Equal(clusterType))
		v, ok := currentHealthCheckReport.Labels[libsveltosv1beta1.HealthCheckReportClusterNameLabel]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(clusterName))

		v, ok = currentHealthCheckReport.Labels[libsveltosv1beta1.HealthCheckReportClusterTypeLabel]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(strings.ToLower(string(libsveltosv1beta1.ClusterTypeCapi))))

		v, ok = currentHealthCheckReport.Labels[libsveltosv1beta1.HealthCheckNameLabel]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(healthCheck.Name))

		v, ok = currentHealthCheckReport.Labels[libsveltosv1beta1.HealthCheckReportClusterNameLabel]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(clusterName))

		v, ok = currentHealthCheckReport.Labels[libsveltosv1beta1.HealthCheckReportClusterTypeLabel]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(strings.ToLower(string(clusterType))))
	})

	It("cleanHealthCheckReport marks healthCheckReport as deleted", func() {
		phase := libsveltosv1beta1.ReportDelivering
		healthCheckReport := &libsveltosv1beta1.HealthCheckReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: sveltosNamespace,
				Name:      healthCheck.Name,
				Finalizers: []string{
					libsveltosv1beta1.HealthCheckReportFinalizer,
				},
			},
			Spec: libsveltosv1beta1.HealthCheckReportSpec{
				HealthCheckName: healthCheck.Name,
			},
			Status: libsveltosv1beta1.HealthCheckReportStatus{
				Phase: &phase,
			},
		}

		initObjects := []client.Object{
			healthCheckReport,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		Expect(evaluation.CleanHealthCheckReport(manager, ctx, healthCheckReport.Name)).To(Succeed())

		err := c.Get(ctx, types.NamespacedName{Name: healthCheckReport.Name, Namespace: sveltosNamespace},
			healthCheckReport)
		Expect(err).To(BeNil())
		Expect(healthCheckReport.DeletionTimestamp.IsZero()).To(BeFalse())

		phase = libsveltosv1beta1.ReportWaitingForDelivery
		Expect(healthCheckReport.Status.Phase).ToNot(BeNil())
		Expect(*healthCheckReport.Status.Phase).To(Equal(phase))
	})

	It("buildListForHealthChecks only considers HealthChecks listed in the per-cluster ConfigMap in agentless mode",
		func() {
			healthCheckForThisCluster := &libsveltosv1beta1.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{
					Name: randomString(),
				},
				Spec: libsveltosv1beta1.HealthCheckSpec{
					ResourceSelectors: []libsveltosv1beta1.ResourceSelector{pods},
				},
			}

			healthCheckForAnotherCluster := &libsveltosv1beta1.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{
					Name: randomString(),
				},
				Spec: libsveltosv1beta1.HealthCheckSpec{
					ResourceSelectors: []libsveltosv1beta1.ResourceSelector{kubeadmconfigs},
				},
			}

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: clusterNamespace,
					Name:      mgmtagent.GetConfigMapName(clusterName, clusterType),
				},
				Data: map[string]string{
					mgmtagent.GetKeyForHealthCheck(randomString(), healthCheckForThisCluster.Name): healthCheckForThisCluster.Name,
				},
			}

			initObjects := []client.Object{
				healthCheckForThisCluster, healthCheckForAnotherCluster, configMap,
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()

			evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
				nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

			manager := evaluation.GetManager()
			Expect(manager).ToNot(BeNil())
			evaluation.SetIsInMgmtCluster(true)

			gvks, err := evaluation.BuildListForHealthChecks(manager, ctx)
			Expect(err).To(BeNil())

			podsGVK := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}
			kubeadmconfigsGVK := schema.GroupVersionKind{
				Group: kubeadmconfigs.Group, Version: kubeadmconfigs.Version, Kind: kubeadmconfigs.Kind,
			}

			By("the GVK referenced by the HealthCheck meant for this cluster is included")
			Expect(gvks[evaluation.NewWatchKey(podsGVK, "")]).To(BeTrue())

			By("the GVK referenced only by another cluster's HealthCheck is not included")
			Expect(gvks[evaluation.NewWatchKey(kubeadmconfigsGVK, "")]).To(BeFalse())
		})
})
