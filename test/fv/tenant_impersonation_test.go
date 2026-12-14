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

package fv_test

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/roles"
)

const (
	// luaHealthyScript reports every resource as Healthy
	luaHealthyScript = `
function evaluate()
	local statuses = {}
	for _, resource in ipairs(resources) do
	  table.insert(statuses, {resource=resource, status = "Healthy"})
	end

	local hs = {}
	if #statuses > 0 then
	  hs.resources = statuses
	end
	return hs
end
`

	// sveltos-agent evaluates an EventSource/HealthCheck often, so a result that does not show up in this
	// window is not going to show up
	noMatchWindow = 40 * time.Second
)

var configMapRules = []rbacv1.PolicyRule{
	{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get", "list", "watch"}},
}

// A tenant admin creates an EventSource/HealthCheck: sveltos-agent fetches the resources impersonating the
// ServiceAccount representing the tenant admin in the managed cluster. A RoleRequest can ask for this
// ServiceAccount to be created in a namespace other than the Sveltos one. event-manager/healthcheck-manager
// then set the namespace in an annotation on the object they deploy in the managed cluster.
//
// The ServiceAccount is the only identity granted permission to list ConfigMaps. Impersonating any other
// identity, including a ServiceAccount that does not exist, gets Forbidden: so resources are found only if
// sveltos-agent impersonates the right ServiceAccount. The ServiceAccount is tested with cluster wide permissions
// (ClusterRoleBinding) and with permissions limited to the namespace of the ConfigMap (RoleBinding): when the
// ResourceSelector has a namespace, sveltos-agent lists resources in that namespace only, so the latter is enough.
var _ = Describe("Tenant admin ServiceAccount in a namespace other than the Sveltos one", Label("FV"), func() {
	var (
		tenantNamespace    string // namespace of the tenant admin ServiceAccount in the management cluster
		tenantName         string // name of the tenant admin ServiceAccount in the management cluster
		saNamespace        string // namespace, in the managed cluster, where the ServiceAccount is created
		configMapNamespace string // namespace of the ConfigMap the ServiceAccount can read
		serviceAccount     *corev1.ServiceAccount
		configMap          *corev1.ConfigMap
		toDelete           []client.Object // RBAC resources created by the test
	)

	BeforeEach(func() {
		tenantNamespace = randomString()
		tenantName = randomString()
		saNamespace = randomString()
		configMapNamespace = randomString()

		for _, name := range []string{saNamespace, configMapNamespace} {
			By(fmt.Sprintf("Creating namespace %s", name))
			Expect(k8sClient.Create(context.TODO(),
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
		}

		// This is the ServiceAccount a RoleRequest creates in the managed cluster
		serviceAccount = &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: saNamespace,
				Name:      roles.GetServiceAccountNameInManagedCluster(tenantNamespace, tenantName),
			},
		}
		By(fmt.Sprintf("Creating ServiceAccount %s/%s", serviceAccount.Namespace, serviceAccount.Name))
		Expect(k8sClient.Create(context.TODO(), serviceAccount)).To(Succeed())

		configMap = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: configMapNamespace, Name: randomString()},
			Data:       map[string]string{randomString(): randomString()},
		}
		Expect(k8sClient.Create(context.TODO(), configMap)).To(Succeed())
	})

	AfterEach(func() {
		for _, obj := range toDelete {
			Expect(client.IgnoreNotFound(k8sClient.Delete(context.TODO(), obj))).To(Succeed())
		}
		toDelete = nil
		for _, name := range []string{saNamespace, configMapNamespace} {
			ns := &corev1.Namespace{}
			if err := k8sClient.Get(context.TODO(), types.NamespacedName{Name: name}, ns); err == nil {
				Expect(k8sClient.Delete(context.TODO(), ns)).To(Succeed())
			}
		}
	})

	getSubjects := func() []rbacv1.Subject {
		return []rbacv1.Subject{
			{Kind: rbacv1.ServiceAccountKind, Namespace: serviceAccount.Namespace, Name: serviceAccount.Name},
		}
	}

	// grantClusterWide allows the ServiceAccount to list ConfigMaps in the whole cluster
	grantClusterWide := func() {
		clusterRole := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: randomString()},
			Rules:      configMapRules,
		}
		clusterRoleBinding := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: randomString()},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: clusterRole.Name},
			Subjects:   getSubjects(),
		}
		toDelete = append(toDelete, clusterRoleBinding, clusterRole)

		By(fmt.Sprintf("Allowing ServiceAccount to list ConfigMaps in the whole cluster (ClusterRole %s)", clusterRole.Name))
		Expect(k8sClient.Create(context.TODO(), clusterRole)).To(Succeed())
		Expect(k8sClient.Create(context.TODO(), clusterRoleBinding)).To(Succeed())
	}

	// grantInNamespace allows the ServiceAccount to list ConfigMaps in the namespace of the ConfigMap only
	grantInNamespace := func() {
		role := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Namespace: configMapNamespace, Name: randomString()},
			Rules:      configMapRules,
		}
		roleBinding := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: configMapNamespace, Name: randomString()},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
			Subjects:   getSubjects(),
		}
		toDelete = append(toDelete, roleBinding, role)

		By(fmt.Sprintf("Allowing ServiceAccount to list ConfigMaps in namespace %s only (Role %s)", configMapNamespace, role.Name))
		Expect(k8sClient.Create(context.TODO(), role)).To(Succeed())
		Expect(k8sClient.Create(context.TODO(), roleBinding)).To(Succeed())
	}

	// getObjectMeta returns the metadata of an EventSource/HealthCheck created by the tenant admin. If
	// withNamespaceAnnotation is true, the namespace of the ServiceAccount is set as event-manager/
	// healthcheck-manager do.
	getObjectMeta := func(withNamespaceAnnotation bool) metav1.ObjectMeta {
		annotations := map[string]string{labelDeployedBySveltos: labelValueOk}
		if withNamespaceAnnotation {
			annotations[libsveltosv1beta1.ManagedClusterServiceAccountNamespaceAnnotation] = saNamespace
		}
		return metav1.ObjectMeta{
			Name: "tenant-" + randomString(),
			Labels: map[string]string{
				libsveltosv1beta1.ServiceAccountNamespaceLabel: tenantNamespace,
				libsveltosv1beta1.ServiceAccountNameLabel:      tenantName,
			},
			Annotations: annotations,
		}
	}

	getResourceSelector := func() libsveltosv1beta1.ResourceSelector {
		return libsveltosv1beta1.ResourceSelector{
			Group: "", Version: apiVersionV1, Kind: kindConfigMap, Namespace: configMapNamespace,
		}
	}

	verifyEventSource := func() {
		withAnnotation := &libsveltosv1beta1.EventSource{
			ObjectMeta: getObjectMeta(true),
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{getResourceSelector()},
			},
		}
		// No annotation: sveltos-agent looks for the ServiceAccount in the Sveltos namespace, where it does not exist
		withoutAnnotation := &libsveltosv1beta1.EventSource{
			ObjectMeta: getObjectMeta(false),
			Spec:       withAnnotation.Spec,
		}

		for _, eventSource := range []*libsveltosv1beta1.EventSource{withAnnotation, withoutAnnotation} {
			By(fmt.Sprintf("Creating EventSource %s", eventSource.Name))
			Expect(k8sClient.Create(context.TODO(), eventSource)).To(Succeed())
		}
		DeferCleanup(func() {
			for _, eventSource := range []*libsveltosv1beta1.EventSource{withAnnotation, withoutAnnotation} {
				Expect(client.IgnoreNotFound(k8sClient.Delete(context.TODO(), eventSource))).To(Succeed())
			}
		})

		By("Verifying EventReport has the ConfigMap when the annotation is set")
		verifyEventReport(kindConfigMap, configMap.Namespace, configMap.Name, withAnnotation.Name)

		By("Verifying EventReport has no match when the annotation is not set")
		Consistently(func() bool {
			return eventReportHasMatch(kindConfigMap, configMap.Namespace, configMap.Name, withoutAnnotation.Name)
		}, noMatchWindow, pollingInterval).Should(BeFalse())
	}

	verifyHealthCheck := func() {
		withAnnotation := &libsveltosv1beta1.HealthCheck{
			ObjectMeta: getObjectMeta(true),
			Spec: libsveltosv1beta1.HealthCheckSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{getResourceSelector()},
				EvaluateHealth:    luaHealthyScript,
			},
		}
		withoutAnnotation := &libsveltosv1beta1.HealthCheck{
			ObjectMeta: getObjectMeta(false),
			Spec:       withAnnotation.Spec,
		}

		for _, healthCheck := range []*libsveltosv1beta1.HealthCheck{withAnnotation, withoutAnnotation} {
			By(fmt.Sprintf("Creating HealthCheck %s", healthCheck.Name))
			Expect(k8sClient.Create(context.TODO(), healthCheck)).To(Succeed())
		}
		DeferCleanup(func() {
			for _, healthCheck := range []*libsveltosv1beta1.HealthCheck{withAnnotation, withoutAnnotation} {
				Expect(client.IgnoreNotFound(k8sClient.Delete(context.TODO(), healthCheck))).To(Succeed())
			}
		})

		By("Verifying HealthCheckReport has the ConfigMap when the annotation is set")
		verifyHealthCheckReport(configMap.Namespace, configMap.Name, withAnnotation.Name,
			libsveltosv1beta1.HealthStatusHealthy)

		By("Verifying HealthCheckReport has no ConfigMap when the annotation is not set")
		Consistently(func() bool {
			return healthCheckReportHasResource(configMap.Namespace, configMap.Name, withoutAnnotation.Name)
		}, noMatchWindow, pollingInterval).Should(BeFalse())
	}

	Context("ServiceAccount with permissions in the whole cluster", func() {
		BeforeEach(func() {
			grantClusterWide()
		})

		It("EventSource: sveltos-agent impersonates the ServiceAccount in the namespace set in the annotation",
			verifyEventSource)

		It("HealthCheck: sveltos-agent impersonates the ServiceAccount in the namespace set in the annotation",
			verifyHealthCheck)
	})

	Context("ServiceAccount with permissions in the namespace of the resources only", func() {
		BeforeEach(func() {
			grantInNamespace()
		})

		It("EventSource: sveltos-agent impersonates the ServiceAccount in the namespace set in the annotation",
			verifyEventSource)

		It("HealthCheck: sveltos-agent impersonates the ServiceAccount in the namespace set in the annotation",
			verifyHealthCheck)
	})
})

// eventReportHasMatch returns true if the EventReport for eventSourceName lists the resource as matching
func eventReportHasMatch(resourceKind, resourceNamespace, resourceName, eventSourceName string) bool {
	eventReport := &libsveltosv1beta1.EventReport{}
	err := k8sClient.Get(context.TODO(),
		types.NamespacedName{Namespace: sveltosNamespace, Name: eventSourceName}, eventReport)
	if err != nil {
		return false
	}
	for i := range eventReport.Spec.MatchingResources {
		resource := &eventReport.Spec.MatchingResources[i]
		if resource.Kind == resourceKind && resource.Namespace == resourceNamespace && resource.Name == resourceName {
			return true
		}
	}
	return false
}

// healthCheckReportHasResource returns true if the HealthCheckReport for healthCheckName has a status for the resource
func healthCheckReportHasResource(resourceNamespace, resourceName, healthCheckName string) bool {
	healthCheckReport := &libsveltosv1beta1.HealthCheckReport{}
	err := k8sClient.Get(context.TODO(),
		types.NamespacedName{Namespace: sveltosNamespace, Name: healthCheckName}, healthCheckReport)
	if err != nil {
		return false
	}
	for i := range healthCheckReport.Spec.ResourceStatuses {
		objectRef := &healthCheckReport.Spec.ResourceStatuses[i].ObjectRef
		if objectRef.Namespace == resourceNamespace && objectRef.Name == resourceName {
			return true
		}
	}
	return false
}
