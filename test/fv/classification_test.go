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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
)

var _ = Describe("Classification", func() {
	var key1, key2 string
	var value1 string
	const (
		namePrefix = "classify-"
	)

	BeforeEach(func() {
		key1 = randomString()
		value1 = randomString()
		key2 = randomString()
	})

	AfterEach(func() {
		req1, _ := labels.NewRequirement(key1, selection.Equals, []string{value1})
		req2, _ := labels.NewRequirement(key2, selection.Exists, []string{})

		selector := labels.NewSelector().Add(*req1).Add(*req2)
		listOptions := []client.ListOption{
			client.MatchingLabelsSelector{
				Selector: selector,
			},
		}

		namespaceList := &corev1.NamespaceList{}
		Expect(k8sClient.List(context.TODO(), namespaceList, listOptions...)).To(Succeed())

		for i := range namespaceList.Items {
			Expect(k8sClient.Delete(context.TODO(), &namespaceList.Items[i])).To(Succeed())
		}
	})

	It("React to classifier and deployed resources", Label("FV"), func() {
		classifier := libsveltosv1beta1.Classifier{
			ObjectMeta: metav1.ObjectMeta{
				Name: namePrefix + randomString(),
				Annotations: map[string]string{
					labelDeployedBySveltos: labelValueOk,
				},
			},
			Spec: libsveltosv1beta1.ClassifierSpec{
				ClassifierLabels: []libsveltosv1beta1.ClassifierLabel{
					{Key: randomString(), Value: randomString()},
				},
				DeployedResourceConstraint: &libsveltosv1beta1.DeployedResourceConstraint{
					ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
						{
							Group:   "",
							Version: apiVersionV1,
							Kind:    "Namespace",
							LabelFilters: []libsveltosv1beta1.LabelFilter{
								{Key: key1, Value: value1, Operation: libsveltosv1beta1.OperationEqual},
								{Key: key2, Operation: libsveltosv1beta1.OperationHas},
							},
						},
					},
				},
			},
		}

		By(fmt.Sprintf("Creating Classifier %s. Watches Namespace resources to classify", classifier.Name))
		Expect(k8sClient.Create(context.TODO(), &classifier)).To(Succeed())

		By("Verifying Cluster is currently not a match")
		Eventually(func() bool {
			classifierReport := &libsveltosv1beta1.ClassifierReport{}
			err := k8sClient.Get(context.TODO(),
				types.NamespacedName{Namespace: sveltosNamespace, Name: classifier.Name}, classifierReport)
			return err == nil && !classifierReport.Spec.Match
		}, timeout, pollingInterval).Should(BeTrue())

		By("Creating enough namespaces with proper labels for cluster to match Classifier")
		tmpNs := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
				Labels: map[string]string{
					key1: value1,
					key2: randomString(),
				},
			},
		}
		Expect(k8sClient.Create(context.TODO(), tmpNs)).To(Succeed())

		By("Verifying Cluster is currently a match")
		Eventually(func() bool {
			classifierReport := &libsveltosv1beta1.ClassifierReport{}
			err := k8sClient.Get(context.TODO(),
				types.NamespacedName{Namespace: sveltosNamespace, Name: classifier.Name}, classifierReport)
			return err == nil && classifierReport.Spec.Match
		}, timeout, pollingInterval).Should(BeTrue())

		By(fmt.Sprintf("Deleting Classifier %s", classifier.Name))
		currentClassifier := &libsveltosv1beta1.Classifier{}
		Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: classifier.Name}, currentClassifier)).To(Succeed())
		Expect(k8sClient.Delete(context.TODO(), currentClassifier)).To(Succeed())

		By("Verifying ClassifierReport is gone")
		Eventually(func() bool {
			classifierReport := &libsveltosv1beta1.ClassifierReport{}
			err := k8sClient.Get(context.TODO(),
				types.NamespacedName{Namespace: sveltosNamespace, Name: classifier.Name}, classifierReport)
			return err != nil && apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("Classify cluster based on cluster version", Label("FV"), func() {
		classifier := libsveltosv1beta1.Classifier{
			ObjectMeta: metav1.ObjectMeta{
				Name: namePrefix + randomString(),
				Annotations: map[string]string{
					labelDeployedBySveltos: labelValueOk,
				},
			},
			Spec: libsveltosv1beta1.ClassifierSpec{
				ClassifierLabels: []libsveltosv1beta1.ClassifierLabel{
					{Key: randomString(), Value: randomString()},
				},
				KubernetesVersionConstraints: []libsveltosv1beta1.KubernetesVersionConstraint{
					{
						Version:    "v1.34.0",
						Comparison: string(libsveltosv1beta1.ComparisonLessThanOrEqualTo),
					},
				},
			},
		}

		By(fmt.Sprintf("Creating Classifier %s. Watches Kubernetes version to classify", classifier.Name))
		Expect(k8sClient.Create(context.TODO(), &classifier)).To(Succeed())

		By("Verifying Cluster is currently not a match")
		Eventually(func() bool {
			classifierReport := &libsveltosv1beta1.ClassifierReport{}
			err := k8sClient.Get(context.TODO(),
				types.NamespacedName{Namespace: sveltosNamespace, Name: classifier.Name}, classifierReport)
			return err == nil && !classifierReport.Spec.Match
		}, timeout, pollingInterval).Should(BeTrue())

		By("Change Classifier to match current cluster version")
		currentClassifier := &libsveltosv1beta1.Classifier{}
		Expect(k8sClient.Get(context.TODO(),
			types.NamespacedName{Name: classifier.Name},
			currentClassifier)).To(Succeed())
		currentClassifier.Spec.KubernetesVersionConstraints = []libsveltosv1beta1.KubernetesVersionConstraint{
			{
				Version:    "v1.35.0",
				Comparison: string(libsveltosv1beta1.ComparisonGreaterThanOrEqualTo),
			},
		}
		Expect(k8sClient.Update(context.TODO(), currentClassifier)).To(Succeed())

		By("Verifying Cluster is currently a match")
		Eventually(func() bool {
			classifierReport := &libsveltosv1beta1.ClassifierReport{}
			err := k8sClient.Get(context.TODO(),
				types.NamespacedName{Namespace: sveltosNamespace, Name: classifier.Name}, classifierReport)
			return err == nil && classifierReport.Spec.Match
		}, timeout, pollingInterval).Should(BeTrue())

		By(fmt.Sprintf("Deleting Classifier %s", classifier.Name))
		Expect(k8sClient.Get(context.TODO(), types.NamespacedName{Name: classifier.Name}, currentClassifier)).To(Succeed())
		Expect(k8sClient.Delete(context.TODO(), currentClassifier)).To(Succeed())

		By("Verifying ClassifierReport is gone")
		Eventually(func() bool {
			classifierReport := &libsveltosv1beta1.ClassifierReport{}
			err := k8sClient.Get(context.TODO(),
				types.NamespacedName{Namespace: sveltosNamespace, Name: classifier.Name}, classifierReport)
			return err != nil && apierrors.IsNotFound(err)
		}, timeout, pollingInterval).Should(BeTrue())
	})
})
