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
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2/textlogger"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

var (
	pods = libsveltosv1beta1.ResourceSelector{
		Group:   "",
		Version: apiVersionV1,
		Kind:    kindPod,
	}

	kubeadmconfigs = libsveltosv1beta1.ResourceSelector{
		Group:   "bootstrap.cluster.x-k8s.io",
		Version: apiVersionV1Beta1,
		Kind:    "Kubeadmconfig",
	}

	classifiers = libsveltosv1beta1.ResourceSelector{
		Group:   groupLibSveltos,
		Version: apiVersionV1Beta1,
		Kind:    "Classifier",
	}

	debuggingConfigurations = libsveltosv1beta1.ResourceSelector{
		Group:   groupLibSveltos,
		Version: apiVersionV1Beta1,
		Kind:    "DebuggingConfiguration",
	}

	// namespaces is cluster-scoped (unlike everything else in this file), used to exercise the
	// cluster-scoped-skip path in updateWatchers.
	namespaceGVK = schema.GroupVersionKind{Group: "", Version: apiVersionV1, Kind: "Namespace"}
)

const (
	scopedNamespaceFoo = "foo"
	scopedNamespaceBar = "bar"
)

var _ = Describe("Manager: watchers", func() {
	var watcherCtx context.Context
	var cancel context.CancelFunc

	BeforeEach(func() {
		By("reset manager")
		evaluation.Reset()
		watcherCtx, cancel = context.WithCancel(context.Background())
	})

	AfterEach(func() {
		classifiers := &libsveltosv1beta1.ClassifierList{}
		Expect(testEnv.List(ctx, classifiers)).To(Succeed())

		for i := range classifiers.Items {
			Expect(testEnv.Delete(ctx, &classifiers.Items[i]))
		}

		cancel()
	})

	It("buildList: builds list of resources to watch", func() {
		classifier := getClassifierWithKubernetesConstraints(lowerVersion, libsveltosv1beta1.ComparisonEqual)
		classifier.Spec.DeployedResourceConstraint = &libsveltosv1beta1.DeployedResourceConstraint{
			ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
				pods,
				kubeadmconfigs,
			},
		}
		classifier.Spec.ClassifierLabels = []libsveltosv1beta1.ClassifierLabel{
			{Key: randomString(), Value: randomString()},
		}

		// Use Eventually so cache is in sync
		Eventually(func() bool {
			err := testEnv.Create(watcherCtx, classifier)
			if err != nil {
				Expect(meta.IsNoMatchError(err)).To(BeTrue())
				return false
			}
			return true
		}, timeout, pollingInterval).Should(BeTrue())

		Eventually(func() error {
			currentClassifier := &libsveltosv1beta1.Classifier{}
			return testEnv.Get(ctx,
				client.ObjectKey{Name: classifier.Name}, currentClassifier)
		}, timeout, pollingInterval).Should(BeNil())

		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeCapi, 10)
		manager := evaluation.GetManager()
		keys, err := evaluation.BuildList(manager, ctx)
		Expect(err).To(BeNil())
		Expect(len(keys)).To(Equal(2))
		for i := range classifier.Spec.DeployedResourceConstraint.ResourceSelectors {
			rs := classifier.Spec.DeployedResourceConstraint.ResourceSelectors[i]
			gvk := schema.GroupVersionKind{
				Group:   rs.Group,
				Version: rs.Version,
				Kind:    rs.Kind,
			}
			// Namespace scoping isn't configured in this test, so every key is cluster-wide.
			Expect(keys[evaluation.NewWatchKey(gvk, "")]).To(BeTrue())
		}
	})

	It("buildSortedList creates a sorted list", func() {
		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeSveltos, 10)
		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())
		gvk1 := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}
		gvk2 := schema.GroupVersionKind{Group: kubeadmconfigs.Group, Version: kubeadmconfigs.Version, Kind: kubeadmconfigs.Kind}
		keysMap := map[evaluation.WatchKey]bool{
			evaluation.NewWatchKey(gvk2, ""): true,
			evaluation.NewWatchKey(gvk1, ""): true,
		}
		sortedList := evaluation.BuildSortedList(manager, keysMap)
		Expect(len(sortedList)).To(Equal(2))
	})

	It("gvkInstalled returns true if resource is installed, false otherwise", func() {
		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeSveltos, 10)
		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())
		gvk1 := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}
		gvk2 := schema.GroupVersionKind{Group: kubeadmconfigs.Group, Version: kubeadmconfigs.Version, Kind: kubeadmconfigs.Kind}
		apiResources := map[schema.GroupVersionKind]evaluation.InstalledResource{
			gvk2: evaluation.NewInstalledResource(true),
			gvk1: evaluation.NewInstalledResource(true),
		}

		Expect(evaluation.GvkInstalled(manager, &gvk1, apiResources)).To(BeTrue())
		Expect(evaluation.GvkInstalled(manager, &gvk2, apiResources)).To(BeTrue())

		gvk3 := schema.GroupVersionKind{
			Group:   groupLibSveltos,
			Version: apiVersionV1Beta1,
			Kind:    "debuggingconfigurations",
		}
		Expect(evaluation.GvkInstalled(manager, &gvk3, apiResources)).To(BeFalse())
	})

	It("gvkNamespaced reports whether a GVK is namespace-scoped", func() {
		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeSveltos, 10)
		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())
		gvk1 := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}
		apiResources := map[schema.GroupVersionKind]evaluation.InstalledResource{
			gvk1:         evaluation.NewInstalledResource(true),
			namespaceGVK: evaluation.NewInstalledResource(false),
		}

		Expect(evaluation.GvkNamespaced(manager, &gvk1, apiResources)).To(BeTrue())
		Expect(evaluation.GvkNamespaced(manager, &namespaceGVK, apiResources)).To(BeFalse())

		unknown := schema.GroupVersionKind{Group: "unknown.example.com", Version: apiVersionV1, Kind: "Widget"}
		Expect(evaluation.GvkNamespaced(manager, &unknown, apiResources)).To(BeFalse())
	})

	It("getInstalledResources returns list of installed api-resources, with their scope", func() {
		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeSveltos, 10)
		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())
		resources, err := evaluation.GetInstalledResources(manager)
		Expect(err).To(BeNil())
		Expect(resources).ToNot(BeEmpty())

		gvk := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}
		Expect(evaluation.GvkInstalled(manager, &gvk, resources)).To(BeTrue())
		Expect(evaluation.GvkNamespaced(manager, &gvk, resources)).To(BeTrue())

		gvk = schema.GroupVersionKind{Group: classifiers.Group, Version: classifiers.Version, Kind: classifiers.Kind}
		Expect(evaluation.GvkInstalled(manager, &gvk, resources)).To(BeTrue())

		Expect(evaluation.GvkInstalled(manager, &namespaceGVK, resources)).To(BeTrue())
		Expect(evaluation.GvkNamespaced(manager, &namespaceGVK, resources)).To(BeFalse())
	})

	It("startWatcher starts a watcher when resource is installed", func() {
		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeSveltos, 10)
		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		Eventually(evaluation.IsFactoryStarted(), timeout, pollingInterval).Should(BeTrue())

		gvk := &schema.GroupVersionKind{Group: classifiers.Group, Version: classifiers.Version, Kind: classifiers.Kind}
		key := evaluation.NewWatchKey(*gvk, "")
		Expect(evaluation.StartWatcher(manager, ctx, key)).To(BeNil())

		watchers := evaluation.GetWatchers()
		Expect(watchers).ToNot(BeNil())
		Expect(len(watchers)).To(Equal(1))
		_, ok := watchers[key]
		Expect(ok).To(BeTrue())
	})

	It("updateWatchers does not hold up the manager when a watched resource can never be listed", func() {
		// A credential that can discover the API but is not allowed to list Pods: the informer
		// for Pods can never sync. updateWatchers runs with the manager lock held, so waiting
		// for that informer would freeze everything else the manager does.
		forbiddenConfig := rest.CopyConfig(testEnv.Config)
		forbiddenConfig.Impersonate = rest.ImpersonationConfig{
			UserName: randomString(),
			Groups:   []string{"system:authenticated"},
		}

		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			forbiddenConfig, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeCapi, 10)
		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())
		Eventually(evaluation.IsFactoryStarted(), timeout, pollingInterval).Should(BeTrue())

		gvk := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}
		key := evaluation.NewWatchKey(gvk, "")

		updated := make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			updated <- evaluation.UpdateWatchers(manager, watcherCtx, []evaluation.WatchKey{key})
		}()
		var err error
		Eventually(updated, timeout, pollingInterval).Should(Receive(&err))
		Expect(err).To(BeNil())

		informer, ok := evaluation.GetKeyInformer(key)
		Expect(ok).To(BeTrue())
		Expect(informer.Informer().HasSynced()).To(BeFalse())

		// The manager still accepts work
		queued := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			manager.EvaluateClassifier(randomString())
			close(queued)
		}()
		Eventually(queued, timeout, pollingInterval).Should(BeClosed())
	})

	It("stopWatcher stops the informer and startWatcher can start it again", func() {
		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeSveltos, 10)
		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())
		Eventually(evaluation.IsFactoryStarted(), timeout, pollingInterval).Should(BeTrue())

		gvk := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}
		key := evaluation.NewWatchKey(gvk, "")
		Expect(evaluation.StartWatcher(manager, watcherCtx, key)).To(Succeed())

		informer, ok := evaluation.GetKeyInformer(key)
		Expect(ok).To(BeTrue())
		Eventually(informer.Informer().HasSynced, timeout, pollingInterval).Should(BeTrue())

		evaluation.StopWatcher(manager, key)

		Eventually(informer.Informer().IsStopped, timeout, pollingInterval).Should(BeTrue())
		_, ok = evaluation.GetKeyInformer(key)
		Expect(ok).To(BeFalse())
		Expect(evaluation.GetWatchers()).ToNot(HaveKey(key))

		Expect(evaluation.StartWatcher(manager, watcherCtx, key)).To(Succeed())
		newInformer, ok := evaluation.GetKeyInformer(key)
		Expect(ok).To(BeTrue())
		Expect(newInformer.Informer().IsStopped()).To(BeFalse())
		Eventually(newInformer.Informer().HasSynced, timeout, pollingInterval).Should(BeTrue())
	})

	It("updateWatchers stops the watcher of a resource that is not to be watched anymore", func() {
		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeCapi, 10)
		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())
		Eventually(evaluation.IsFactoryStarted(), timeout, pollingInterval).Should(BeTrue())

		gvk := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}
		key := evaluation.NewWatchKey(gvk, "")
		Expect(evaluation.UpdateWatchers(manager, watcherCtx, []evaluation.WatchKey{key})).To(Succeed())
		informer, ok := evaluation.GetKeyInformer(key)
		Expect(ok).To(BeTrue())

		// Watching a different resource now. Pods are not needed anymore: UpdateWatchers
		// compares against the list stored by the previous call, so mimic buildResourceToWatch
		otherKey := evaluation.NewWatchKey(schema.GroupVersionKind{Group: classifiers.Group,
			Version: classifiers.Version, Kind: classifiers.Kind}, "")
		evaluation.SetResourcesToWatch([]evaluation.WatchKey{key})
		Expect(evaluation.UpdateWatchers(manager, watcherCtx, []evaluation.WatchKey{otherKey})).To(Succeed())

		Eventually(informer.Informer().IsStopped, timeout, pollingInterval).Should(BeTrue())
		_, ok = evaluation.GetKeyInformer(key)
		Expect(ok).To(BeFalse())
		_, ok = evaluation.GetKeyInformer(otherKey)
		Expect(ok).To(BeTrue())
	})

	It("updateWatchers starts new watchers", func() {
		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeCapi, 10)
		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())
		gvk := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}
		key := evaluation.NewWatchKey(gvk, "")
		resourceToWatch := []evaluation.WatchKey{key}

		Expect(evaluation.UpdateWatchers(manager, ctx, resourceToWatch)).To(Succeed())
		watchers := evaluation.GetWatchers()
		Expect(watchers).ToNot(BeNil())
		Expect(len(watchers)).To(Equal(1))
		_, ok := watchers[key]
		Expect(ok).To(BeTrue())
	})

	It("updateWatchers stores resources to watch which are not installed yet", func() {
		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeCapi, 10)
		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())
		gvk1 := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}
		gvk2 := schema.GroupVersionKind{Group: debuggingConfigurations.Group,
			Version: debuggingConfigurations.Version, Kind: debuggingConfigurations.Kind}
		key1 := evaluation.NewWatchKey(gvk1, "")
		resourceToWatch := []evaluation.WatchKey{key1, evaluation.NewWatchKey(gvk2, "")}

		Expect(evaluation.UpdateWatchers(manager, ctx, resourceToWatch)).To(Succeed())
		watchers := evaluation.GetWatchers()
		Expect(watchers).ToNot(BeNil())
		Expect(len(watchers)).To(Equal(1))
		_, ok := watchers[key1]
		Expect(ok).To(BeTrue())

		unknown := evaluation.GetUnknownResourcesToWatch()
		Expect(len(unknown)).To(Equal(1))
		Expect(unknown[0].Kind).To(Equal(debuggingConfigurations.Kind))
	})

	It("updateWatchers skips a namespace-scoped key for a cluster-scoped GVK", func() {
		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeCapi, 10)
		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		// Namespace is installed (it's a core type) but cluster-scoped: a namespace-scoped key
		// for it can never be satisfied by a genuinely restricted credential, so it must be
		// skipped rather than attempted -- see "graceful adaptation" in the design doc.
		key := evaluation.NewWatchKey(namespaceGVK, "some-namespace")
		resourceToWatch := []evaluation.WatchKey{key}

		Expect(evaluation.UpdateWatchers(manager, ctx, resourceToWatch)).To(Succeed())

		watchers := evaluation.GetWatchers()
		Expect(len(watchers)).To(Equal(0))

		// Not "not installed yet" either -- Namespace is installed, just the wrong scope for
		// this key.
		unknown := evaluation.GetUnknownResourcesToWatch()
		Expect(len(unknown)).To(Equal(0))
	})

	It("watchKeysForResourceSelector returns a single cluster-wide key when scoping is inactive", func() {
		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeCapi, 10)
		manager := evaluation.GetManager()

		gvk := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}

		// Even with an explicit selector namespace, scoping being inactive means a single
		// cluster-wide key: the watch registry has never used ResourceSelector.Namespace.
		keys := evaluation.WatchKeysForResourceSelector(manager, gvk, "some-namespace")
		Expect(keys).To(ConsistOf(evaluation.NewWatchKey(gvk, "")))
	})

	It("watchKeysForResourceSelector returns one key for an explicit selector namespace within scope", func() {
		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeCapi, 10)
		manager := evaluation.GetManager()
		evaluation.SetScopedNamespaces([]string{scopedNamespaceFoo, scopedNamespaceBar})

		gvk := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}

		keys := evaluation.WatchKeysForResourceSelector(manager, gvk, scopedNamespaceFoo)
		Expect(keys).To(ConsistOf(evaluation.NewWatchKey(gvk, scopedNamespaceFoo)))
	})

	It("watchKeysForResourceSelector returns no keys for an explicit selector namespace outside scope", func() {
		// Watching it anyway would 403 forever and wedge cache.WaitForCacheSync inside
		// startWatcher, freezing every other policy type's watch rebuild too -- see
		// watchKeysForResourceSelector's own doc comment.
		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeCapi, 10)
		manager := evaluation.GetManager()
		evaluation.SetScopedNamespaces([]string{scopedNamespaceFoo, scopedNamespaceBar})

		gvk := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}

		keys := evaluation.WatchKeysForResourceSelector(manager, gvk, "some-namespace")
		Expect(keys).To(BeEmpty())
	})

	It("watchKeysForResourceSelector fans out across scopedNamespaces for an empty selector namespace when active", func() {
		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeCapi, 10)
		manager := evaluation.GetManager()
		evaluation.SetScopedNamespaces([]string{scopedNamespaceFoo, scopedNamespaceBar})

		gvk := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}

		keys := evaluation.WatchKeysForResourceSelector(manager, gvk, "")
		Expect(keys).To(ConsistOf(
			evaluation.NewWatchKey(gvk, scopedNamespaceFoo),
			evaluation.NewWatchKey(gvk, scopedNamespaceBar),
		))
	})

	It("watchKeysForResourceSelector falls back to a single cluster-wide key when the scope "+
		"names namespaces but is not active", func() {
		// Regression guard: the scope being active is the only thing allowed to decide "active or
		// not" here. The namespaces it names alone (without also checking it is active) previously
		// let a namespaced ResourceSelector get genuinely namespace-scoped keys even while the
		// restriction was switched off.
		evaluation.InitializeManagerWithSkip(watcherCtx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, randomString(), randomString(),
			libsveltosv1beta1.ClusterTypeCapi, 10)
		manager := evaluation.GetManager()
		scope := evaluation.SetScopedNamespaces([]string{scopedNamespaceFoo, scopedNamespaceBar})
		scope.SetActive(false)

		gvk := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}

		keys := evaluation.WatchKeysForResourceSelector(manager, gvk, "")
		Expect(keys).To(ConsistOf(evaluation.NewWatchKey(gvk, "")))
	})
})
