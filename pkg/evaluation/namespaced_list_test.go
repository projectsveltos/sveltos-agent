/*
Copyright 2026. projectsveltos.io. All rights reserved.
*/

package evaluation_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

// When a tenant admin creates an EventSource/HealthCheck, sveltos-agent lists resources impersonating the tenant
// admin ServiceAccount. If the ResourceSelector has a namespace, the request must be for that namespace only: the
// authorization of a cluster wide request, even filtered by a field selector, needs cluster wide permissions.
var _ = Describe("List resources in the namespace of the ResourceSelector", func() {
	var (
		namespacedMapping    *meta.RESTMapping
		clusterScopedMapping *meta.RESTMapping
	)

	BeforeEach(func() {
		namespacedMapping = &meta.RESTMapping{Scope: meta.RESTScopeNamespace}
		clusterScopedMapping = &meta.RESTMapping{Scope: meta.RESTScopeRoot}
	})

	Context("shouldListInNamespace", func() {
		It("returns true when ResourceSelector has a namespace and the kind is namespaced", func() {
			resourceSelector := &libsveltosv1beta1.ResourceSelector{Namespace: randomString()}
			Expect(evaluation.ShouldListInNamespace(resourceSelector, namespacedMapping)).To(BeTrue())
		})

		It("returns false when ResourceSelector has no namespace", func() {
			Expect(evaluation.ShouldListInNamespace(&libsveltosv1beta1.ResourceSelector{}, namespacedMapping)).To(BeFalse())
		})

		It("returns false when the kind is cluster scoped, even if ResourceSelector has a namespace", func() {
			resourceSelector := &libsveltosv1beta1.ResourceSelector{Namespace: randomString()}
			Expect(evaluation.ShouldListInNamespace(resourceSelector, clusterScopedMapping)).To(BeFalse())
		})
	})

	Context("getResourceInterface", func() {
		var (
			configMaps = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
			client     *dynamicfake.FakeDynamicClient
		)

		BeforeEach(func() {
			client = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
				map[schema.GroupVersionResource]string{configMaps: "ConfigMapList"})
		})

		It("lists in the namespace when listInNamespace is true", func() {
			namespace := randomString()
			_, err := evaluation.GetResourceInterface(client, configMaps, namespace, true).
				List(context.TODO(), metav1.ListOptions{})
			Expect(err).To(BeNil())

			Expect(client.Actions()).To(HaveLen(1))
			Expect(client.Actions()[0].GetNamespace()).To(Equal(namespace))
		})

		It("lists in the whole cluster when listInNamespace is false", func() {
			_, err := evaluation.GetResourceInterface(client, configMaps, randomString(), false).
				List(context.TODO(), metav1.ListOptions{})
			Expect(err).To(BeNil())

			Expect(client.Actions()).To(HaveLen(1))
			Expect(client.Actions()[0].GetNamespace()).To(BeEmpty())
		})
	})
})
