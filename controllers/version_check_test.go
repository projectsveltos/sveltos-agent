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

package controllers_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/klog/v2/textlogger"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/sveltos-agent/controllers"
)

var _ = Describe("Controllers: node controller", func() {
	var watcherCtx context.Context
	var cancel context.CancelFunc

	BeforeEach(func() {
		watcherCtx, cancel = context.WithCancel(context.Background())
	})

	AfterEach(func() {
		classifiers := &libsveltosv1beta1.ClassifierList{}
		Expect(testEnv.List(context.TODO(), classifiers)).To(Succeed())

		for i := range classifiers.Items {
			Expect(testEnv.Delete(context.TODO(), &classifiers.Items[i]))
		}

		cancel()
	})

	It("findClassifierUsingKubernetesVersion returns classifiers using Kubernetes version", func() {
		classifier1 := getClassifierWithKubernetesConstraints()
		Expect(testEnv.Create(watcherCtx, classifier1)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, classifier1)).To(Succeed())

		classifier2 := getClassifierWithResourceConstraints()
		Expect(testEnv.Create(watcherCtx, classifier2)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, classifier2)).To(Succeed())

		localClient := testEnv.Client
		logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))

		classifiers, err := controllers.FindClassifierUsingKubernetesVersion(watcherCtx, localClient,
			logger)
		Expect(err).To(BeNil())
		Expect(classifiers).ToNot(BeNil())
		Expect(classifiers).To(ContainElement(classifier1.Name))
		Expect(classifiers).ToNot(ContainElement(classifier2.Name))
	})
})
