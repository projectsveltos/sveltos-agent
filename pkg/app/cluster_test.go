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

package app_test

import (
	"reflect"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/sveltos-agent/controllers"
	"github.com/projectsveltos/sveltos-agent/pkg/app"
)

const (
	testClusterName      = "cluster-1"
	testOtherClusterName = "cluster-2"
	testClusterTypeLabel = "sveltos"
)

var _ = Describe("getReportMode", func() {
	It("sends reports by default", func() {
		mode, sendReports := app.GetReportMode("")
		Expect(mode).To(Equal(controllers.SendReports))
		Expect(sendReports).To(BeTrue())
	})

	It("does not send reports when asked not to", func() {
		mode, sendReports := app.GetReportMode(app.NoReports)
		Expect(mode).To(Equal(controllers.DoNotSendReports))
		Expect(sendReports).To(BeFalse())
	})
})

var _ = Describe("agentlessCacheObjects", func() {
	It("restricts the cache to the namespace and the labels of the cluster", func() {
		ref := app.ClusterRef{Namespace: testNamespaceA, Name: testClusterName, Type: libsveltosv1beta1.ClusterTypeSveltos}
		objects := app.AgentlessCacheObjects(ref)

		healthCheckReport := findByObject(objects, &libsveltosv1beta1.HealthCheckReport{})
		Expect(healthCheckReport.Namespaces).To(HaveKey(testNamespaceA))
		Expect(healthCheckReport.Namespaces).To(HaveLen(1))
		selector := healthCheckReport.Namespaces[testNamespaceA].LabelSelector
		Expect(selector.Matches(labels.Set(map[string]string{
			libsveltosv1beta1.HealthCheckReportClusterNameLabel: testClusterName,
			libsveltosv1beta1.HealthCheckReportClusterTypeLabel: testClusterTypeLabel,
		}))).To(BeTrue())
		Expect(selector.Matches(labels.Set(map[string]string{
			libsveltosv1beta1.HealthCheckReportClusterNameLabel: testOtherClusterName,
			libsveltosv1beta1.HealthCheckReportClusterTypeLabel: testClusterTypeLabel,
		}))).To(BeFalse())

		eventReport := findByObject(objects, &libsveltosv1beta1.EventReport{})
		Expect(eventReport.Namespaces).To(HaveKey(testNamespaceA))
		selector = eventReport.Namespaces[testNamespaceA].LabelSelector
		Expect(selector.Matches(labels.Set(map[string]string{
			libsveltosv1beta1.EventReportClusterNameLabel: testClusterName,
			libsveltosv1beta1.EventReportClusterTypeLabel: testClusterTypeLabel,
		}))).To(BeTrue())

		configMap := findByObject(objects, &corev1.ConfigMap{})
		Expect(configMap.Namespaces).To(HaveKey(testNamespaceA))
		Expect(configMap.Namespaces[testNamespaceA].FieldSelector).ToNot(BeNil())
	})

	It("gives two clusters of a group different caches", func() {
		first := app.AgentlessCacheObjects(app.ClusterRef{Namespace: testNamespaceA, Name: testClusterName,
			Type: libsveltosv1beta1.ClusterTypeSveltos})
		second := app.AgentlessCacheObjects(app.ClusterRef{Namespace: testNamespaceA, Name: testOtherClusterName,
			Type: libsveltosv1beta1.ClusterTypeSveltos})

		firstSelector := findByObject(first, &libsveltosv1beta1.EventReport{}).
			Namespaces[testNamespaceA].LabelSelector
		secondSelector := findByObject(second, &libsveltosv1beta1.EventReport{}).
			Namespaces[testNamespaceA].LabelSelector
		Expect(firstSelector.String()).ToNot(Equal(secondSelector.String()))
	})
})

var _ = Describe("getWorkerCtrlOptions", func() {
	It("switches off what the process serves once and skips the controller name validation", func() {
		ref := app.ClusterRef{Namespace: testNamespaceA, Name: testClusterName, Type: libsveltosv1beta1.ClusterTypeSveltos}
		options := app.GetWorkerCtrlOptions(runtime.NewScheme(), ref)

		Expect(options.Metrics.BindAddress).To(Equal("0"))
		Expect(options.HealthProbeBindAddress).To(Equal("0"))
		Expect(options.Controller.SkipNameValidation).ToNot(BeNil())
		Expect(*options.Controller.SkipNameValidation).To(BeTrue())
		Expect(options.Cache.ByObject).ToNot(BeEmpty())
	})
})

// findByObject returns the cache options of the kind of object, whatever the map key instance is.
func findByObject(objects map[client.Object]cache.ByObject, kind client.Object) cache.ByObject {
	for o, v := range objects {
		if reflect.TypeOf(o) == reflect.TypeOf(kind) {
			return v
		}
	}
	Fail("object not found in the cache options")
	return cache.ByObject{}
}

var _ = Describe("Configuration a worker uses to reach the management cluster", func() {
	It("does not use compression, and leaves the configuration it was given alone", func() {
		original := &rest.Config{Host: "https://management:6443"}

		workerConfig := app.WorkerMgmtConfig(original)

		Expect(workerConfig.DisableCompression).To(BeTrue())
		Expect(workerConfig.Host).To(Equal(original.Host))
		Expect(original.DisableCompression).To(BeFalse())
	})
})
