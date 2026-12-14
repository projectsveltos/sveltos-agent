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
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/projectsveltos/sveltos-agent/controllers"
	"github.com/projectsveltos/sveltos-agent/pkg/app"
)

const (
	timeout         = 20 * time.Second
	pollingInterval = 100 * time.Millisecond

	testEventReason  = "Sveltos"
	testEventAction  = "HealthCheck"
	testEventMessage = "HealthCheck hc status is Degraded"
	testDeployment   = "web"
)

func newTestDeployment(ns string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("apps/v1")
	u.SetKind("Deployment")
	u.SetNamespace(ns)
	u.SetName(testDeployment)
	u.SetUID("1234")
	return u
}

var _ = Describe("newEventRecorder", func() {
	It("writes the Event to the cluster of the client, in the namespace of the resource", func() {
		scheme, err := controllers.InitScheme()
		Expect(err).To(BeNil())

		ctx, cancel := context.WithCancel(context.TODO())
		defer cancel()

		managedCluster := fake.NewClientset()
		recorder, err := app.NewEventRecorder(ctx, managedCluster, scheme)
		Expect(err).To(BeNil())

		// The resource is in the managed cluster, in a namespace the management cluster does not have
		recorder.Eventf(newTestDeployment(testNamespaceA), nil, corev1.EventTypeWarning, testEventReason,
			testEventAction, "%s", testEventMessage)

		Eventually(func() int {
			list, listErr := managedCluster.EventsV1().Events(testNamespaceA).List(ctx, metav1.ListOptions{})
			Expect(listErr).To(BeNil())
			return len(list.Items)
		}, timeout, pollingInterval).Should(Equal(1))

		list, err := managedCluster.EventsV1().Events(testNamespaceA).List(ctx, metav1.ListOptions{})
		Expect(err).To(BeNil())
		Expect(list.Items[0].Reason).To(Equal(testEventReason))
		Expect(list.Items[0].Type).To(Equal(corev1.EventTypeWarning))
		Expect(list.Items[0].Note).To(Equal(testEventMessage))
		Expect(list.Items[0].Regarding.Kind).To(Equal("Deployment"))
		Expect(list.Items[0].Regarding.Namespace).To(Equal(testNamespaceA))
		Expect(list.Items[0].Regarding.Name).To(Equal(testDeployment))

		// Nothing is written to any other namespace
		other, err := managedCluster.EventsV1().Events(testNamespaceB).List(ctx, metav1.ListOptions{})
		Expect(err).To(BeNil())
		Expect(other.Items).To(BeEmpty())
	})

	It("can still be called after the context is done", func() {
		scheme, err := controllers.InitScheme()
		Expect(err).To(BeNil())

		ctx, cancel := context.WithCancel(context.TODO())

		managedCluster := fake.NewClientset()
		recorder, err := app.NewEventRecorder(ctx, managedCluster, scheme)
		Expect(err).To(BeNil())

		cancel()

		// A worker being stopped can still have an evaluation running. The Event is dropped, nothing panics.
		Expect(func() {
			const calls = 100
			for i := 0; i < calls; i++ {
				recorder.Eventf(newTestDeployment(testNamespaceA), nil, corev1.EventTypeWarning, testEventReason,
					testEventAction, "%s", testEventMessage)
			}
		}).ToNot(Panic())
	})
})
