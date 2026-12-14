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
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2/textlogger"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
	"github.com/projectsveltos/sveltos-agent/controllers"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
	"github.com/projectsveltos/sveltos-agent/pkg/scope"
)

var _ = Describe("Controllers: classifier controller", func() {
	var watcherCtx context.Context
	var cancel context.CancelFunc

	BeforeEach(func() {
		watcherCtx, cancel = context.WithCancel(context.Background())
		evaluation.InitializeManager(watcherCtx,
			textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))), testEnv.Config, testEnv.Config,
			testEnv.Client, testEnv.Client, randomString(), randomString(), randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeCapi, int64(3), false, false, false, true, nil, nil)
	})

	AfterEach(func() {
		classifiers := &libsveltosv1beta1.ClassifierList{}
		Expect(testEnv.List(context.TODO(), classifiers)).To(Succeed())

		for i := range classifiers.Items {
			classifiers.Items[i].Finalizers = nil
			Expect(testEnv.Update(context.TODO(), &classifiers.Items[i])).To(Succeed())
			Expect(testEnv.Delete(context.TODO(), &classifiers.Items[i]))
		}

		cancel()
	})

	It("updateMaps updates map of Classifier using Kubernets verion as criteria", func() {
		classifier := getClassifierWithKubernetesConstraints()

		// Use Eventually so cache is in sync
		Eventually(func() bool {
			err := testEnv.Create(watcherCtx, classifier)
			if err != nil {
				Expect(meta.IsNoMatchError(err)).To(BeTrue())
				return false
			}
			return true
		}, timeout, pollingInterval).Should(BeTrue())

		Expect(waitForObject(watcherCtx, testEnv.Client, classifier)).To(Succeed())

		reconciler := &controllers.ClassifierReconciler{
			LocalClient:        testEnv.Client,
			Scheme:             scheme,
			Mux:                sync.RWMutex{},
			GVKClassifiers:     make(map[schema.GroupVersionKind]*libsveltosset.Set),
			VersionClassifiers: libsveltosset.Set{},
		}

		controllers.ClassifierUpdateMaps(reconciler, classifier)
		Expect(reconciler.VersionClassifiers.Len()).To(Equal(1))
		items := reconciler.VersionClassifiers.Items()
		Expect(items[0].Name).To(Equal(classifier.Name))
		Expect(len(reconciler.GVKClassifiers)).To(Equal(0))
	})

	It("updateMaps updates map of Classifier using DeployedResourceConstraints verion as criteria", func() {
		classifier := getClassifierWithResourceConstraints()
		Expect(len(classifier.Spec.DeployedResourceConstraint.ResourceSelectors) > 0).To(BeTrue())
		Expect(testEnv.Create(watcherCtx, classifier)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, classifier)).To(Succeed())

		reconciler := &controllers.ClassifierReconciler{
			LocalClient:        testEnv.Client,
			Scheme:             scheme,
			Mux:                sync.RWMutex{},
			GVKClassifiers:     make(map[schema.GroupVersionKind]*libsveltosset.Set),
			VersionClassifiers: libsveltosset.Set{},
		}

		controllers.ClassifierUpdateMaps(reconciler, classifier)
		Expect(reconciler.VersionClassifiers.Len()).To(Equal(0))
		Expect(len(reconciler.GVKClassifiers)).To(
			Equal(len(classifier.Spec.DeployedResourceConstraint.ResourceSelectors)))

		for i := range classifier.Spec.DeployedResourceConstraint.ResourceSelectors {
			rs := &classifier.Spec.DeployedResourceConstraint.ResourceSelectors[i]
			gvk := schema.GroupVersionKind{
				Group:   rs.Group,
				Version: rs.Version,
				Kind:    rs.Kind,
			}
			v, ok := reconciler.GVKClassifiers[gvk]
			Expect(ok).To(BeTrue())
			Expect(v.Len()).To(Equal(1))
			items := reconciler.GVKClassifiers[gvk].Items()
			Expect(items[0].Name).To(Equal(classifier.Name))
		}
	})

	It("reconcileDelete remove classifier from VersionClassifiers map", func() {
		classifier := getClassifierWithKubernetesConstraints()
		Expect(testEnv.Create(watcherCtx, classifier)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, classifier)).To(Succeed())

		reconciler := &controllers.ClassifierReconciler{
			LocalClient:        testEnv.Client,
			Scheme:             scheme,
			Mux:                sync.RWMutex{},
			GVKClassifiers:     make(map[schema.GroupVersionKind]*libsveltosset.Set),
			VersionClassifiers: libsveltosset.Set{},
		}

		policyRef := controllers.GetKeyFromObject(scheme, classifier)
		reconciler.VersionClassifiers.Insert(policyRef)

		classifierScope, err := scope.NewClassifierScope(scope.ClassifierScopeParams{
			Client:     testEnv.Client,
			Logger:     textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			Classifier: classifier,
		})
		Expect(err).To(BeNil())

		controllers.ClassifierReconcileDelete(reconciler, classifierScope,
			textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))))
		Expect(reconciler.VersionClassifiers.Len()).To(Equal(0))
	})

	It("reconcileDelete remove classifier from GVKClassifiers map", func() {
		classifier := getClassifierWithResourceConstraints()
		Expect(len(classifier.Spec.DeployedResourceConstraint.ResourceSelectors) > 0).To(BeTrue())
		Expect(testEnv.Create(watcherCtx, classifier)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, classifier)).To(Succeed())

		reconciler := &controllers.ClassifierReconciler{
			LocalClient:        testEnv.Client,
			Scheme:             scheme,
			Mux:                sync.RWMutex{},
			GVKClassifiers:     make(map[schema.GroupVersionKind]*libsveltosset.Set),
			VersionClassifiers: libsveltosset.Set{},
		}

		for i := range classifier.Spec.DeployedResourceConstraint.ResourceSelectors {
			rs := classifier.Spec.DeployedResourceConstraint.ResourceSelectors[i]
			gvk := schema.GroupVersionKind{
				Group:   rs.Group,
				Version: rs.Version,
				Kind:    rs.Kind,
			}

			policyRef := controllers.GetKeyFromObject(scheme, classifier)
			reconciler.GVKClassifiers[gvk] = &libsveltosset.Set{}
			reconciler.GVKClassifiers[gvk].Insert(policyRef)
		}

		classifierScope, err := scope.NewClassifierScope(scope.ClassifierScopeParams{
			Client:     testEnv.Client,
			Logger:     textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			Classifier: classifier,
		})
		Expect(err).To(BeNil())

		controllers.ClassifierReconcileDelete(reconciler, classifierScope,
			textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))))
		Expect(reconciler.VersionClassifiers.Len()).To(Equal(0))

		for i := range classifier.Spec.DeployedResourceConstraint.ResourceSelectors {
			rs := classifier.Spec.DeployedResourceConstraint.ResourceSelectors[i]
			gvk := schema.GroupVersionKind{
				Group:   rs.Group,
				Version: rs.Version,
				Kind:    rs.Kind,
			}
			Expect(reconciler.GVKClassifiers[gvk].Len()).To(Equal(0))
		}
	})

	It("reconcileNormal adds its own finalizer and leaves the one of classifier-manager alone", func() {
		classifier := getClassifierWithKubernetesConstraints()
		classifier.Finalizers = []string{libsveltosv1beta1.ClassifierFinalizer}
		Expect(testEnv.Create(watcherCtx, classifier)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, classifier)).To(Succeed())

		reconciler := getClassifierReconciler(false)
		classifierScope := getClassifierScope(classifier)

		Expect(controllers.ClassifierReconcileNormal(reconciler, watcherCtx, classifierScope,
			textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))))).To(Succeed())
		Expect(classifierScope.Close(watcherCtx)).To(Succeed())

		Eventually(func() bool {
			currentClassifier := &libsveltosv1beta1.Classifier{}
			err := testEnv.Get(watcherCtx, types.NamespacedName{Name: classifier.Name}, currentClassifier)
			if err != nil {
				return false
			}
			return controllerutil.ContainsFinalizer(currentClassifier, controllers.ClassifierFinalizer) &&
				controllerutil.ContainsFinalizer(currentClassifier, libsveltosv1beta1.ClassifierFinalizer)
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("reconcileNormal does not add any finalizer when running in the management cluster", func() {
		classifier := getClassifierWithKubernetesConstraints()
		Expect(testEnv.Create(watcherCtx, classifier)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, classifier)).To(Succeed())

		reconciler := getClassifierReconciler(true)
		classifierScope := getClassifierScope(classifier)

		Expect(controllers.ClassifierReconcileNormal(reconciler, watcherCtx, classifierScope,
			textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))))).To(Succeed())

		Expect(classifier.Finalizers).To(BeEmpty())
	})

	It("reconcileDelete removes its own finalizer and leaves the one of classifier-manager alone", func() {
		classifier := getClassifierWithKubernetesConstraints()
		classifier.Finalizers = []string{libsveltosv1beta1.ClassifierFinalizer, controllers.ClassifierFinalizer}
		Expect(testEnv.Create(watcherCtx, classifier)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, classifier)).To(Succeed())

		reconciler := getClassifierReconciler(false)
		classifierScope := getClassifierScope(classifier)

		controllers.ClassifierReconcileDelete(reconciler, classifierScope,
			textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))))
		Expect(classifierScope.Close(watcherCtx)).To(Succeed())

		Eventually(func() bool {
			currentClassifier := &libsveltosv1beta1.Classifier{}
			err := testEnv.Get(watcherCtx, types.NamespacedName{Name: classifier.Name}, currentClassifier)
			if err != nil {
				return false
			}
			return !controllerutil.ContainsFinalizer(currentClassifier, controllers.ClassifierFinalizer) &&
				controllerutil.ContainsFinalizer(currentClassifier, libsveltosv1beta1.ClassifierFinalizer)
		}, timeout, pollingInterval).Should(BeTrue())
	})
})

func getClassifierReconciler(isInMgmtCluster bool) *controllers.ClassifierReconciler {
	return &controllers.ClassifierReconciler{
		LocalClient:        testEnv.Client,
		Scheme:             scheme,
		IsInMgmtCluster:    isInMgmtCluster,
		Mux:                sync.RWMutex{},
		GVKClassifiers:     make(map[schema.GroupVersionKind]*libsveltosset.Set),
		VersionClassifiers: libsveltosset.Set{},
	}
}

func getClassifierScope(classifier *libsveltosv1beta1.Classifier) *scope.ClassifierScope {
	classifierScope, err := scope.NewClassifierScope(scope.ClassifierScopeParams{
		Client:     testEnv.Client,
		Logger:     textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
		Classifier: classifier,
	})
	Expect(err).To(BeNil())
	return classifierScope
}
