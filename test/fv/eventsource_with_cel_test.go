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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
)

var _ = Describe("Events with CEL", func() {
	const (
		namePrefix = "event-cel"
	)

	var configMap = `apiVersion: v1
kind: ConfigMap
metadata:
  name: %s
  namespace: default
  labels:
    owner: admin
data:
  key: value1
`

	It("Evaluate eventSource with CEL rules", Label("FV"), func() {
		By("Creating a ConfigMap")
		configMapName := namePrefix + randomString()
		u, err := k8s_utils.GetUnstructured([]byte(fmt.Sprintf(configMap, configMapName)))
		Expect(err).To(BeNil())
		Expect(k8sClient.Create(context.TODO(), u)).To(Succeed())

		// Rule 1: Wrong label value
		rule1 := libsveltosv1beta1.CELRule{
			Name: "wrong-owner",
			Rule: `resource.metadata.labels.owner == "user"`,
		}

		// Rule 2: Wrong namespace
		rule2 := libsveltosv1beta1.CELRule{
			Name: "wrong-namespace",
			Rule: `resource.metadata.namespace == "foo"`,
		}

		eventSource := libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: namePrefix + randomString(),
				Annotations: map[string]string{
					labelDeployedBySveltos: labelValueOk,
				},
			},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:       "",
						Version:     apiVersionV1,
						Kind:        kindConfigMap,
						EvaluateCEL: []libsveltosv1beta1.CELRule{rule1, rule2},
					},
				},
			},
		}

		By(fmt.Sprintf("Creating eventSource %s", eventSource.Name))
		Expect(k8sClient.Create(context.TODO(), &eventSource)).To(Succeed())

		// wait for eventReport to be created
		Eventually(func() error {
			eventReport := &libsveltosv1beta1.EventReport{}
			return k8sClient.Get(context.TODO(),
				types.NamespacedName{Namespace: sveltosNamespace, Name: eventSource.Name},
				eventReport)
		}, timeout, pollingInterval).Should(BeNil())

		// verify configmap is not a match
		Consistently(func() bool {
			eventReport := &libsveltosv1beta1.EventReport{}
			err := k8sClient.Get(context.TODO(),
				types.NamespacedName{Namespace: sveltosNamespace, Name: eventSource.Name},
				eventReport)
			if err != nil {
				return false
			}
			if len(eventReport.Spec.MatchingResources) == 0 {
				return true
			}
			return false
		}, time.Minute, pollingInterval).Should(BeTrue())

		// Rule 3: Correct data
		rule3 := libsveltosv1beta1.CELRule{
			Name: "correct-owner",
			Rule: `has(resource.data) && resource.data["key"] == "value1"`,
		}

		By(fmt.Sprintf("Adding new CEL rule that matches ConfigMap %s", configMapName))
		currentEventSource := &libsveltosv1beta1.EventSource{}
		Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: eventSource.Name},
			currentEventSource)).To(Succeed())
		currentEventSource.Spec.ResourceSelectors = []libsveltosv1beta1.ResourceSelector{
			{
				Group:       "",
				Version:     apiVersionV1,
				Kind:        kindConfigMap,
				EvaluateCEL: []libsveltosv1beta1.CELRule{rule1, rule2, rule3},
			},
		}

		Expect(k8sClient.Update(context.TODO(), currentEventSource)).To(Succeed())

		By("Verifying EventReport has match for ConfigMap")
		verifyEventReport(kindConfigMap, u.GetNamespace(), u.GetName(), eventSource.Name)

		By(fmt.Sprintf("Deleting EventSource %s", eventSource.Name))
		Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: eventSource.Name}, &eventSource))
		Expect(k8sClient.Delete(context.TODO(), &eventSource)).To(Succeed())

		By("Verifying EventReport is marked for deletion")
		Eventually(func() bool {
			eventReport := &libsveltosv1beta1.EventReport{}
			err := k8sClient.Get(context.TODO(),
				types.NamespacedName{Namespace: sveltosNamespace, Name: eventSource.Name}, eventReport)
			if err != nil {
				return apierrors.IsNotFound(err)
			}
			return !eventReport.DeletionTimestamp.IsZero()
		}, timeout, pollingInterval).Should(BeTrue())

		By("Deleting ConfigMap")
		currentCM := &corev1.ConfigMap{}
		Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Namespace: u.GetNamespace(), Name: u.GetName()},
			currentCM)).To(Succeed())
		Expect(k8sClient.Delete(context.TODO(), currentCM))
	})
})
