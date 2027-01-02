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
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/projectsveltos/sveltos-agent/pkg/app"
)

var _ = Describe("Check whether a CustomResourceDefinition is installed", func() {
	const crdName = "classifiers.lib.projectsveltos.io"

	var scheme *runtime.Scheme

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(apiextensionsv1.AddToScheme(scheme)).To(Succeed())
	})

	It("reports a CRD that is installed", func() {
		crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: crdName}}
		reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(crd).Build()

		present, err := app.IsCRDPresent(context.TODO(), reader, crdName)
		Expect(err).To(BeNil())
		Expect(present).To(BeTrue())
	})

	It("reports a CRD that is not installed", func() {
		reader := fake.NewClientBuilder().WithScheme(scheme).Build()

		present, err := app.IsCRDPresent(context.TODO(), reader, crdName)
		Expect(err).To(BeNil())
		Expect(present).To(BeFalse())
	})

	It("returns an error that is not a missing CRD", func() {
		reader := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object,
				...client.GetOption) error {

				return errors.New("API server not reachable")
			},
		}).Build()

		_, err := app.IsCRDPresent(context.TODO(), reader, crdName)
		Expect(err).ToNot(BeNil())
	})
})
