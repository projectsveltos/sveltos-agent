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
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/klog/v2/textlogger"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
	"github.com/projectsveltos/sveltos-agent/controllers"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
	"github.com/projectsveltos/sveltos-agent/pkg/scope"
)

var _ = Describe("Controllers: reloader controller", func() {
	var watcherCtx context.Context
	var cancel context.CancelFunc

	BeforeEach(func() {
		watcherCtx, cancel = context.WithCancel(context.Background())
		evaluation.InitializeManager(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Config, testEnv.Client, testEnv.Client, randomString(), randomString(),
			randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, int64(3), false, false, false, true, nil, nil)
	})

	AfterEach(func() {
		reloaders := &libsveltosv1beta1.ReloaderList{}
		Expect(testEnv.List(context.TODO(), reloaders)).To(Succeed())

		for i := range reloaders.Items {
			Expect(testEnv.Delete(context.TODO(), &reloaders.Items[i]))
		}

		cancel()
	})

	It("updateMaps updates map of Reloader using DeployedResourceConstraints verion as criteria", func() {
		reloader := getReloader()

		reloader.Spec = libsveltosv1beta1.ReloaderSpec{
			ReloaderInfo: []libsveltosv1beta1.ReloaderInfo{
				{
					Namespace: randomString(),
					Name:      randomString(),
					Kind:      kindDeployment,
				},
				{
					Namespace: randomString(),
					Name:      randomString(),
					Kind:      "StatefulSet",
				},
				{
					Namespace: randomString(),
					Name:      randomString(),
					Kind:      "DaemonSet",
				},
			},
		}

		Expect(testEnv.Create(watcherCtx, reloader)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, reloader)).To(Succeed())

		reconciler := &controllers.ReloaderReconciler{
			LocalClient:     testEnv.Client,
			IsInMgmtCluster: false,
			Scheme:          scheme,
			Mux:             sync.RWMutex{},
			GVKReloaders:    make(map[schema.GroupVersionKind]*libsveltosset.Set),
		}

		controllers.ReloaderUpdateMaps(reconciler, reloader)

		for i := range reloader.Spec.ReloaderInfo {
			gvk := schema.GroupVersionKind{
				// Deployment/StatefulSet/DaemonSet are all appsv1
				Group:   appsv1.SchemeGroupVersion.Group,
				Version: appsv1.SchemeGroupVersion.Version,
				Kind:    reloader.Spec.ReloaderInfo[i].Kind,
			}

			v, ok := reconciler.GVKReloaders[gvk]
			Expect(ok).To(BeTrue())
			Expect(v.Len()).To(Equal(1))
			items := reconciler.GVKReloaders[gvk].Items()
			Expect(items[0].Name).To(Equal(reloader.Name))
		}
	})

	It("reconcileDelete remove reloader from GVKReloaders map", func() {
		reloader := getReloader()
		Expect(testEnv.Create(watcherCtx, reloader)).To(Succeed())
		Expect(waitForObject(watcherCtx, testEnv.Client, reloader)).To(Succeed())

		gvk := schema.GroupVersionKind{
			Group:   appsv1.SchemeGroupVersion.Group,
			Version: appsv1.SchemeGroupVersion.Version,
			Kind:    kindDeployment,
		}

		reconciler := &controllers.ReloaderReconciler{
			LocalClient:     testEnv.Client,
			IsInMgmtCluster: false,
			Scheme:          scheme,
			Mux:             sync.RWMutex{},
			GVKReloaders:    make(map[schema.GroupVersionKind]*libsveltosset.Set),
		}

		policyRef := controllers.GetKeyFromObject(scheme, reloader)
		reconciler.GVKReloaders[gvk] = &libsveltosset.Set{}
		reconciler.GVKReloaders[gvk].Insert(policyRef)

		reloaderScope, err := scope.NewReloaderScope(scope.ReloaderScopeParams{
			Client:   testEnv.Client,
			Logger:   textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			Reloader: reloader,
		})
		Expect(err).To(BeNil())

		controllers.ReloaderReconcileDelete(reconciler, reloaderScope,
			textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))))
		Expect(reconciler.GVKReloaders[gvk].Len()).To(Equal(0))
	})

	It("Adds finalizer", func() {
		reloader := getReloader()

		initObjects := []client.Object{
			reloader,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()

		reconciler := &controllers.ReloaderReconciler{
			LocalClient:     c,
			IsInMgmtCluster: false,
			Scheme:          scheme,
			Mux:             sync.RWMutex{},
			GVKReloaders:    make(map[schema.GroupVersionKind]*libsveltosset.Set),
		}

		reloaderName := client.ObjectKey{
			Name: reloader.Name,
		}
		_, err := reconciler.Reconcile(context.TODO(), ctrl.Request{
			NamespacedName: reloaderName,
		})
		Expect(err).ToNot(HaveOccurred())

		currentReloader := &libsveltosv1beta1.Reloader{}
		err = c.Get(context.TODO(), reloaderName, currentReloader)
		Expect(err).ToNot(HaveOccurred())
		Expect(
			controllerutil.ContainsFinalizer(
				currentReloader,
				libsveltosv1beta1.ReloaderFinalizer,
			),
		).Should(BeTrue())
	})

	It("pullModeNamespaceScopingActive is false in agentless mode", func() {
		// IsInMgmtCluster alone is enough to deny this, regardless of evaluation's own
		// NamespaceScopingActive: see the reconciler-level tests below for that half, exercised
		// where evaluation's test-only state setters are actually usable (pkg/evaluation's own
		// test suite, not this package's).
		reconciler := &controllers.ReloaderReconciler{IsInMgmtCluster: true}
		Expect(controllers.ReloaderPullModeNamespaceScopingActive(reconciler)).To(BeFalse())
	})
})
