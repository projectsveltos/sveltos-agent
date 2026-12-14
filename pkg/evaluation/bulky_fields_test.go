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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

const (
	lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"
	revisionAnnotation    = "deployment.kubernetes.io/revision"
)

var _ = Describe("Informer cache: removing bulky fields", func() {
	var obj *unstructured.Unstructured

	BeforeEach(func() {
		obj = &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": map[string]interface{}{
				"name":      "web",
				"namespace": "default",
				"labels":    map[string]interface{}{"env": "prod"},
				"managedFields": []interface{}{
					map[string]interface{}{"manager": "kubectl-client-side-apply"},
				},
				"annotations": map[string]interface{}{
					lastAppliedAnnotation: `{"apiVersion":"apps/v1","kind":"Deployment"}`,
					revisionAnnotation:    "3",
				},
			},
			"spec": map[string]interface{}{"replicas": int64(2)},
		}}
	})

	It("removes last-applied-configuration and managedFields and keeps the other annotations", func() {
		evaluation.RemoveBulkyFields(obj)

		annotations := obj.GetAnnotations()
		Expect(annotations).ToNot(HaveKey(lastAppliedAnnotation))
		Expect(annotations).To(HaveKeyWithValue(revisionAnnotation, "3"))

		_, found, err := unstructured.NestedFieldNoCopy(obj.Object, "metadata", "managedFields")
		Expect(err).To(BeNil())
		Expect(found).To(BeFalse())
	})

	It("leaves the rest of the object untouched", func() {
		original := obj.DeepCopy()
		evaluation.RemoveBulkyFields(obj)

		Expect(obj.GetName()).To(Equal(original.GetName()))
		Expect(obj.GetNamespace()).To(Equal(original.GetNamespace()))
		Expect(obj.GetLabels()).To(Equal(original.GetLabels()))
		Expect(obj.Object["spec"]).To(Equal(original.Object["spec"]))
	})

	It("drops the annotations field when last-applied-configuration was the only annotation", func() {
		obj.SetAnnotations(map[string]string{lastAppliedAnnotation: "{}"})

		evaluation.RemoveBulkyFields(obj)

		_, found, err := unstructured.NestedFieldNoCopy(obj.Object, "metadata", "annotations")
		Expect(err).To(BeNil())
		Expect(found).To(BeFalse())
	})

	It("does nothing to an object without annotations and managedFields", func() {
		unstructured.RemoveNestedField(obj.Object, "metadata", "annotations")
		unstructured.RemoveNestedField(obj.Object, "metadata", "managedFields")
		original := obj.DeepCopy()

		evaluation.RemoveBulkyFields(obj)

		Expect(obj).To(Equal(original))
	})
})
