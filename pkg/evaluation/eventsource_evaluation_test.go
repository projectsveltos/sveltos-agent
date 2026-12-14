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
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	lua "github.com/yuin/gopher-lua"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2/textlogger"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/deployer"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
	sveltoslua "github.com/projectsveltos/libsveltos/lib/lua"
	"github.com/projectsveltos/libsveltos/lib/mgmtagent"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

var (
	// returns true for deployments with availableReplicas less than requested replicas
	degradedDeploymentLuaScript = `
function evaluate()
	hs = {}
	hs.matching = false
	hs.message = ""
    if obj.status ~= nil then
        if obj.status.availableReplicas ~= nil then
			if obj.status.availableReplicas == obj.spec.replicas then
				hs.matching = false
				hs.message = "Available replicas matches requested replicas"
			end
        	if obj.status.availableReplicas ~= obj.spec.replicas then
				hs.matching = true
				hs.message = "Available replicas does not match requested replicas"
            end
        end
	end
    return hs
end
`

	// Needs in order:
	// - replicas (spec)
	// - availableReplicas (status)
	// - readyReplicas (status)
	// - replicas (status)
	deploymentTemplate = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: nginx-deployment
  namespace: default
  labels:
    app: nginx
spec:
  replicas: %d
  selector:
    matchLabels:
      app: nginx
  template:
    metadata:
      labels:
        app: nginx
    spec:
      containers:
      - name: nginx
        image: nginx:1.14.2
        ports:
        - containerPort: 80
status:
  availableReplicas: %d
  readyReplicas: %d
  replicas: %d`
)

var _ = Describe("Manager: eventSource evaluation", func() {
	var eventSource *libsveltosv1beta1.EventSource
	var clusterNamespace string
	var clusterName string
	var clusterType libsveltosv1beta1.ClusterType
	var logger logr.Logger
	var eventSourceLuaPool *sync.Pool

	BeforeEach(func() {
		evaluation.Reset()
		clusterNamespace = randomString()
		clusterName = randomString()
		clusterType = libsveltosv1beta1.ClusterTypeCapi
		logger = textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))

		eventSourceLuaPool = func() *sync.Pool {
			return &sync.Pool{
				New: func() interface{} {
					l := lua.NewState(lua.Options{})
					// Pre-load your custom modules
					sveltoslua.LoadModulesAndRegisterMethods(l)
					return l
				},
			}
		}()
	})

	AfterEach(func() {
		if eventSource != nil {
			err := testEnv.Delete(ctx, eventSource)
			if err != nil {
				Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}
		}
	})

	It("isMatchForEventSource: evaluates deployment as match", func() {
		evaluation.InitializeManagerWithSkip(ctx, logger,
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		replicas := 3
		depl, err := k8s_utils.GetUnstructured([]byte(fmt.Sprintf(deploymentTemplate, replicas, 1, 1, 1)))
		Expect(err).To(BeNil())

		luaLState := eventSourceLuaPool.Get().(*lua.LState)
		sveltoslua.LoadModulesAndRegisterMethods(luaLState)
		Expect(luaLState.DoString(degradedDeploymentLuaScript)).To(Succeed())

		var isMatch bool
		isMatch, err = evaluation.IsMatchForEventSource(manager, depl, luaLState,
			logger)
		Expect(err).To(BeNil())
		Expect(isMatch).To(BeTrue())
	})

	It("isMatchForEventSource: evaluates deployment as non match", func() {
		evaluation.InitializeManagerWithSkip(ctx, logger,
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		replicas := 3
		depl, err := k8s_utils.GetUnstructured([]byte(fmt.Sprintf(deploymentTemplate, replicas,
			replicas, replicas, replicas)))
		Expect(err).To(BeNil())

		luaLState := eventSourceLuaPool.Get().(*lua.LState)
		sveltoslua.LoadModulesAndRegisterMethods(luaLState)
		Expect(luaLState.DoString(degradedDeploymentLuaScript)).To(Succeed())

		var isMatch bool
		isMatch, err = evaluation.IsMatchForEventSource(manager, depl, luaLState,
			logger)
		Expect(err).To(BeNil())
		Expect(isMatch).To(BeFalse()) // Not a match because availableReplicas = replicas
	})

	It("fetchEventSourceResources: fetches all resources mathing label selectors", func() {
		namespaces := make([]string, 0)

		namespace := randomString()
		labels := map[string]string{
			randomString(): randomString(),
			randomString(): randomString(),
		}
		labelFilters := make([]libsveltosv1beta1.LabelFilter, 0)
		for k := range labels {
			labelFilters = append(labelFilters, libsveltosv1beta1.LabelFilter{
				Key: k, Operation: libsveltosv1beta1.OperationEqual, Value: labels[k],
			})
		}

		By("Create namespace")
		createNamespace(namespace)

		namespaces = append(namespaces, namespace)
		matchingServices := 3
		By(fmt.Sprintf("Creating %d services in the correct namespace with proper labels", matchingServices))
		for i := 0; i < matchingServices; i++ {
			service := getService()
			service.Namespace = namespace
			service.Labels = labels
			Expect(testEnv.Create(ctx, service)).To(Succeed())
		}

		By(fmt.Sprintf("Creating %d services in the incorrect namespace with proper labels", matchingServices))
		for i := 0; i < matchingServices; i++ {
			service := getService()
			randomNamespace := namespace + randomString()
			createNamespace(randomNamespace)
			service.Namespace = randomNamespace
			namespaces = append(namespaces, randomNamespace)
			service.Labels = labels
			Expect(testEnv.Create(ctx, service)).To(Succeed())
		}

		By(fmt.Sprintf("Creating %d services in the correct namespace with wrong labels", matchingServices))
		for i := 0; i < matchingServices; i++ {
			service := getService()
			service.Namespace = namespace
			service.Labels = map[string]string{randomString(): randomString()}
			Expect(testEnv.Create(ctx, service)).To(Succeed())
			waitForObject(ctx, testEnv.Client, service)
		}

		evaluation.InitializeManagerWithSkip(ctx, logger,
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		eventSource = &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:        "",
						Version:      apiVersionV1,
						Kind:         kindService,
						Namespace:    namespace,
						LabelFilters: labelFilters,
					},
				},
			},
		}

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		gvk := &schema.GroupVersionKind{
			Group:   "",
			Version: apiVersionV1,
			Kind:    kindService,
		}

		Expect(evaluation.StartWatcher(manager, ctx, evaluation.NewWatchKey(*gvk, ""))).To(Succeed())

		Eventually(func() bool {
			services, err := evaluation.FetchResourcesMatchingEventSource(manager, ctx, eventSource,
				logger)
			if err != nil {
				return false
			}
			return len(services) == matchingServices
		}, timeout, pollingInterval).Should(BeTrue())

		By("Deleting all created namespaces")
		for i := range namespaces {
			ns := &corev1.Namespace{}
			Expect(testEnv.Get(ctx, types.NamespacedName{Name: namespaces[i]}, ns)).To(Succeed())
			Expect(testEnv.Delete(ctx, ns)).To(Succeed())
		}
	})

	It("getEventMatchingResources: returns resources matching an EventSource", func() {
		namespace := randomString()
		createNamespace(namespace)

		By("Creating a deployment in healthy state")
		healthyDepl := getDeployment(1, 1)
		healthyDepl.Namespace = namespace
		Expect(testEnv.Create(ctx, healthyDepl)).To(Succeed())
		waitForObject(ctx, testEnv.Client, healthyDepl)

		healthyDepl.Status.AvailableReplicas = 1
		healthyDepl.Status.ReadyReplicas = 1
		healthyDepl.Status.Replicas = 1
		Expect(testEnv.Status().Update(ctx, healthyDepl)).To(Succeed())

		By("Creating a deployment in progressing state")
		progressingDepl := getDeployment(2, 1)
		progressingDepl.Namespace = namespace
		Expect(testEnv.Create(ctx, progressingDepl)).To(Succeed())
		waitForObject(ctx, testEnv.Client, progressingDepl)
		progressingDepl.Status.AvailableReplicas = 1
		progressingDepl.Status.ReadyReplicas = 1
		progressingDepl.Status.Replicas = 1
		Expect(testEnv.Status().Update(ctx, progressingDepl)).To(Succeed())

		randomNs := namespace + randomString()
		createNamespace(randomNs)

		By("Creating a deployment in different namespace")
		healthyNonMatchingDepl := getDeployment(1, 1)
		healthyNonMatchingDepl.Namespace = randomNs
		Expect(testEnv.Create(ctx, healthyNonMatchingDepl)).To(Succeed())
		waitForObject(ctx, testEnv.Client, healthyNonMatchingDepl)

		By("Creating an EventSource matching the Deployments")
		eventSource = &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:     groupApps,
						Version:   apiVersionV1,
						Kind:      kindDeployment,
						Namespace: namespace,
						Evaluate:  degradedDeploymentLuaScript,
					},
				},
				CollectResources: true,
			},
		}

		evaluation.InitializeManagerWithSkip(ctx, logger,
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		gvk := &schema.GroupVersionKind{
			Group:   groupApps,
			Version: apiVersionV1,
			Kind:    kindDeployment,
		}

		Expect(evaluation.StartWatcher(manager, ctx, evaluation.NewWatchKey(*gvk, ""))).To(Succeed())

		Eventually(func() bool {
			matchingResources, collectedResources, err :=
				evaluation.GetEventMatchingResources(manager, ctx, eventSource,
					logger)
			if err != nil {
				return false
			}
			return len(matchingResources) == 1 &&
				matchingResources[0].Name == progressingDepl.Name &&
				collectedResources != nil &&
				len(collectedResources) == 1
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("fetchResourcesMatchingResourceSelector selects a specific resource", func() {
		evaluation.InitializeManagerWithSkip(ctx, logger,
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		namespace := randomString()
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}
		Expect(testEnv.Create(ctx, ns)).To(Succeed())
		waitForObject(ctx, testEnv, ns)

		serviceAccount := &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      randomString(),
			},
		}
		Expect(testEnv.Create(ctx, serviceAccount)).To(Succeed())
		waitForObject(ctx, testEnv, serviceAccount)

		eventSource = &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:     "",
						Version:   apiVersionV1,
						Kind:      kindServiceAccount,
						Namespace: namespace,
						Name:      serviceAccount.Name,
					},
				},
			},
		}

		gvk := &schema.GroupVersionKind{
			Group:   "",
			Version: apiVersionV1,
			Kind:    kindServiceAccount,
		}

		Expect(evaluation.StartWatcher(manager, ctx, evaluation.NewWatchKey(*gvk, ""))).To(Succeed())

		Eventually(func() bool {
			resources, err := evaluation.FetchResourcesMatchingResourceSelector(manager,
				ctx, &eventSource.Spec.ResourceSelectors[0],
				"", "", "", logger)
			if err != nil {
				return false
			}
			return len(resources) == 1 &&
				resources[0].GetNamespace() == serviceAccount.Namespace &&
				resources[0].GetName() == serviceAccount.Name
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("fetchResourcesMatchingResourceSelector excludes a deleting resource unless ResourceSelector.IncludeDeletingResources is set", func() {
		evaluation.InitializeManagerWithSkip(ctx, logger,
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		namespace := randomString()
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}
		Expect(testEnv.Create(ctx, ns)).To(Succeed())
		waitForObject(ctx, testEnv, ns)

		serviceAccount := &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:  namespace,
				Name:       randomString(),
				Finalizers: []string{"projectsveltos.io/test-finalizer"},
			},
		}
		Expect(testEnv.Create(ctx, serviceAccount)).To(Succeed())
		waitForObject(ctx, testEnv, serviceAccount)

		// The finalizer keeps the ServiceAccount around with a deletionTimestamp set,
		// instead of removing it, mimicking a resource that is still being deleted.
		Expect(testEnv.Delete(ctx, serviceAccount)).To(Succeed())

		rs := &libsveltosv1beta1.ResourceSelector{
			Group:     "",
			Version:   apiVersionV1,
			Kind:      kindServiceAccount,
			Namespace: namespace,
			Name:      serviceAccount.Name,
		}

		gvk := &schema.GroupVersionKind{
			Group:   "",
			Version: apiVersionV1,
			Kind:    kindServiceAccount,
		}

		Expect(evaluation.StartWatcher(manager, ctx, evaluation.NewWatchKey(*gvk, ""))).To(Succeed())

		Eventually(func() bool {
			currentServiceAccount := &corev1.ServiceAccount{}
			err := testEnv.Get(ctx,
				types.NamespacedName{Namespace: namespace, Name: serviceAccount.Name}, currentServiceAccount)
			return err == nil && !currentServiceAccount.DeletionTimestamp.IsZero()
		}, timeout, pollingInterval).Should(BeTrue())

		Eventually(func() bool {
			resources, err := evaluation.FetchResourcesMatchingResourceSelector(manager,
				ctx, rs, "", "", "", logger)
			if err != nil {
				return false
			}
			return len(resources) == 0
		}, timeout, pollingInterval).Should(BeTrue())

		rsIncludingDeleting := rs.DeepCopy()
		rsIncludingDeleting.IncludeDeletingResources = true

		Eventually(func() bool {
			resources, err := evaluation.FetchResourcesMatchingResourceSelector(manager,
				ctx, rsIncludingDeleting, "", "", "", logger)
			if err != nil {
				return false
			}
			return len(resources) == 1 && resources[0].GetName() == serviceAccount.Name
		}, timeout, pollingInterval).Should(BeTrue())

		// Clean up: remove the finalizer so envtest can actually delete the object.
		Expect(testEnv.Get(ctx,
			types.NamespacedName{Namespace: namespace, Name: serviceAccount.Name}, serviceAccount)).To(Succeed())
		serviceAccount.Finalizers = nil
		Expect(testEnv.Update(ctx, serviceAccount)).To(Succeed())
	})

	It("fetchResourcesMatchingResourceSelector returns error when informer not synced", func() {
		evaluation.InitializeManagerWithSkip(ctx, logger,
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		// Call without StartWatcher: factory is initialized (factoryStarted=true) but
		// the ConfigMap informer has never been started or synced. Must return an error
		// so no empty EventReport is written during the post-restart initialization window.
		rs := &libsveltosv1beta1.ResourceSelector{
			Group:   "",
			Version: apiVersionV1,
			Kind:    kindConfigMap,
		}

		resources, err := evaluation.FetchResourcesMatchingResourceSelector(manager,
			ctx, rs, "", "", "", logger)
		Expect(err).To(HaveOccurred())
		Expect(resources).To(BeNil())

		// Evaluating must not create an informer: only startWatcher does. An informer created
		// here would be started by an unrelated watcher, without the transform startWatcher sets.
		gvk := schema.GroupVersionKind{Group: rs.Group, Version: rs.Version, Kind: rs.Kind}
		_, found := evaluation.GetKeyInformer(evaluation.NewWatchKey(gvk, ""))
		Expect(found).To(BeFalse())
	})

	It("fetchResourcesMatchingResourceSelector returns an explicit error for a namespace outside --watch-namespaces",
		func() {
			evaluation.InitializeManagerWithSkip(ctx, logger,
				testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

			manager := evaluation.GetManager()
			Expect(manager).ToNot(BeNil())
			evaluation.SetScopedNamespaces([]string{randomString()})

			// A namespace that is not one of the configured --watch-namespaces must fail loudly,
			// not silently return zero resources: watchKeysForResourceSelector refuses to watch
			// it at all (it would 403 forever and wedge the whole manager's watch rebuild), so
			// this has to be reported as a real error instead of a false empty match.
			rs := &libsveltosv1beta1.ResourceSelector{
				Group:     "",
				Version:   apiVersionV1,
				Kind:      kindConfigMap,
				Namespace: randomString(),
			}

			resources, err := evaluation.FetchResourcesMatchingResourceSelector(manager,
				ctx, rs, "", "", "", logger)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("not one of the configured --watch-namespaces"))
			Expect(resources).To(BeNil())
		})

	It("createEventReport creates eventReport", func() {
		evaluation.InitializeManagerWithSkip(ctx, logger,
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		namespace := randomString()

		eventSource = &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:     groupApps,
						Version:   apiVersionV1,
						Kind:      kindDeployment,
						Namespace: namespace,
					},
				},
			},
		}

		deplRef := &corev1.ObjectReference{
			Namespace:  namespace,
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}
		matchingResources := []corev1.ObjectReference{*deplRef}

		Expect(evaluation.CreateEventReport(manager, ctx, eventSource, matchingResources,
			nil, nil)).To(Succeed())

		Eventually(func() bool {
			eventReport := &libsveltosv1beta1.EventReport{}
			err := testEnv.Get(ctx,
				types.NamespacedName{Namespace: sveltosNamespace, Name: eventSource.Name},
				eventReport)
			if err != nil {
				return false
			}
			return eventReport.Status.Phase != nil
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("createEventReport updates eventReport", func() {
		evaluation.InitializeManagerWithSkip(ctx, logger,
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		namespace := randomString()

		eventSource = &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:     groupApps,
						Version:   apiVersionV1,
						Kind:      kindDeployment,
						Namespace: namespace,
					},
				},
			},
		}

		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:      eventSource.Name,
				Namespace: sveltosNamespace,
			},
		}

		Expect(testEnv.Create(ctx, eventReport)).To(Succeed())
		waitForObject(ctx, testEnv.Client, eventReport)

		deplRef := &corev1.ObjectReference{
			Namespace:  namespace,
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}
		matchingResources := []corev1.ObjectReference{*deplRef}
		Expect(evaluation.CreateEventReport(manager, ctx, eventSource, matchingResources,
			nil, nil)).To(Succeed())

		Eventually(func() bool {
			eventReport := &libsveltosv1beta1.EventReport{}
			err := testEnv.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: eventSource.Name},
				eventReport)
			if err != nil {
				return false
			}
			return eventReport.Status.Phase != nil &&
				reflect.DeepEqual(eventReport.Spec.MatchingResources, matchingResources)
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("patchEventReportAgentFailure sets AgentFailureMessage without touching Spec.MatchingResources, "+
		"and resets Phase so collectors redeliver it", func() {
		eventSource = &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}

		deplRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}
		matchingResources := []corev1.ObjectReference{*deplRef}
		processed := libsveltosv1beta1.ReportProcessed
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:      eventSource.Name,
				Namespace: sveltosNamespace,
			},
			Spec: libsveltosv1beta1.EventReportSpec{
				MatchingResources: matchingResources,
			},
			Status: libsveltosv1beta1.EventReportStatus{
				// Already delivered once; collectors gated on Phase == Processed must see
				// this reset once a new failure is recorded.
				Phase: &processed,
			},
		}
		initObjects := []client.Object{eventReport, eventSource}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		evaluation.InitializeManagerWithSkip(ctx, logger,
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		evaluation.PatchEventReportAgentFailure(manager, ctx, eventSource.Name, fmt.Errorf("%s", agentFailureTestMessage))

		currentEventReport := &libsveltosv1beta1.EventReport{}
		Expect(c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: eventSource.Name},
			currentEventReport)).To(Succeed())
		Expect(currentEventReport.Status.AgentFailureMessage).ToNot(BeNil())
		Expect(*currentEventReport.Status.AgentFailureMessage).To(Equal(agentFailureTestMessage))
		// Spec is untouched: event-manager's hasMatchingResources keeps acting on the last
		// known-good result instead of a false empty match.
		Expect(currentEventReport.Spec.MatchingResources).To(Equal(matchingResources))
		Expect(currentEventReport.Status.Phase).ToNot(BeNil())
		Expect(*currentEventReport.Status.Phase).To(Equal(libsveltosv1beta1.ReportWaitingForDelivery))
	})

	It("isRequestTooLarge recognizes the apiserver and gRPC size limit errors only", func() {
		Expect(evaluation.IsRequestTooLarge(apierrors.NewRequestEntityTooLargeError("too big"))).To(BeTrue())
		Expect(evaluation.IsRequestTooLarge(fmt.Errorf("wrapped: %w",
			apierrors.NewRequestEntityTooLargeError("too big")))).To(BeTrue())
		Expect(evaluation.IsRequestTooLarge(apierrors.NewInternalError(
			fmt.Errorf("rpc error: code = ResourceExhausted desc = " +
				"trying to send message larger than max (3116282 vs. 2097152)")))).To(BeTrue())

		Expect(evaluation.IsRequestTooLarge(nil)).To(BeFalse())
		Expect(evaluation.IsRequestTooLarge(apierrors.NewConflict(
			schema.GroupResource{Resource: "eventreports"}, "name", fmt.Errorf("conflict")))).To(BeFalse())
		Expect(evaluation.IsRequestTooLarge(fmt.Errorf("context deadline exceeded"))).To(BeFalse())
	})

	It("evaluateEventSourceInstance records a too large EventReport in the status and leaves the spec as it was",
		func() {
			eventSource = &libsveltosv1beta1.EventSource{
				ObjectMeta: metav1.ObjectMeta{
					Name: randomString(),
				},
			}

			matchingResources := []corev1.ObjectReference{{
				Namespace:  randomString(),
				Name:       randomString(),
				APIVersion: apiVersionAppsV1,
				Kind:       kindDeployment,
			}}
			processed := libsveltosv1beta1.ReportProcessed
			eventReport := &libsveltosv1beta1.EventReport{
				ObjectMeta: metav1.ObjectMeta{
					Name:      eventSource.Name,
					Namespace: sveltosNamespace,
				},
				Spec: libsveltosv1beta1.EventReportSpec{
					MatchingResources: matchingResources,
				},
				Status: libsveltosv1beta1.EventReportStatus{
					Phase: &processed,
				},
			}
			initObjects := []client.Object{eventReport, eventSource}

			// The EventSource now matches nothing, so the report has to change. The apiserver
			// refuses to store the EventReport spec.
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
				WithObjects(initObjects...).
				WithInterceptorFuncs(interceptor.Funcs{
					Update: func(ctx context.Context, cl client.WithWatch, obj client.Object,
						opts ...client.UpdateOption) error {

						if _, ok := obj.(*libsveltosv1beta1.EventReport); ok {
							return apierrors.NewRequestEntityTooLargeError("too big")
						}
						return cl.Update(ctx, obj, opts...)
					},
				}).Build()

			evaluation.InitializeManagerWithSkip(ctx, logger,
				nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

			manager := evaluation.GetManager()
			Expect(manager).ToNot(BeNil())

			err := evaluation.EvaluateEventSourceInstance(manager, ctx, eventSource.Name)
			Expect(err).ToNot(BeNil())
			// The caller relies on this to not re-queue the EventSource
			Expect(evaluation.IsRequestTooLarge(err)).To(BeTrue())

			currentEventReport := &libsveltosv1beta1.EventReport{}
			Expect(c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: eventSource.Name},
				currentEventReport)).To(Succeed())
			Expect(currentEventReport.Status.AgentFailureMessage).ToNot(BeNil())
			Expect(*currentEventReport.Status.AgentFailureMessage).To(ContainSubstring("too large to be stored"))
			Expect(currentEventReport.Spec.MatchingResources).To(Equal(matchingResources))
		})

	It("a too large EventReport creates an empty EventReport carrying the failure when none exists yet", func() {
		eventSource = &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&libsveltosv1beta1.EventReport{}).
			WithObjects(eventSource).Build()

		evaluation.InitializeManagerWithSkip(ctx, logger,
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		const matchingResourcesCount = 42
		evaluation.PatchEventReportAgentFailureIfTooLarge(manager, ctx, eventSource.Name, matchingResourcesCount,
			apierrors.NewRequestEntityTooLargeError("too big"))

		currentEventReport := &libsveltosv1beta1.EventReport{}
		Expect(c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: eventSource.Name},
			currentEventReport)).To(Succeed())
		Expect(currentEventReport.Spec.MatchingResources).To(BeEmpty())
		Expect(currentEventReport.Status.AgentFailureMessage).ToNot(BeNil())
		Expect(*currentEventReport.Status.AgentFailureMessage).To(ContainSubstring("EventReport with 42 matching resources"))
		Expect(currentEventReport.Status.Phase).ToNot(BeNil())
		Expect(*currentEventReport.Status.Phase).To(Equal(libsveltosv1beta1.ReportWaitingForDelivery))
	})

	It("an error that is not about the size does not create an EventReport", func() {
		eventSource = &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(eventSource).Build()

		evaluation.InitializeManagerWithSkip(ctx, logger,
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		evaluation.PatchEventReportAgentFailureIfTooLarge(manager, ctx, eventSource.Name, 1,
			fmt.Errorf("some other failure"))

		currentEventReport := &libsveltosv1beta1.EventReport{}
		err := c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: eventSource.Name},
			currentEventReport)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("createEventReport clears AgentFailureMessage even when the matching resources are unchanged", func() {
		eventSource = &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}

		matchingResources := []corev1.ObjectReference{{
			Namespace:  randomString(),
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}}
		staleMsg := staleAgentFailureMessage
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:      eventSource.Name,
				Namespace: sveltosNamespace,
			},
			Spec: libsveltosv1beta1.EventReportSpec{
				MatchingResources: matchingResources,
			},
			Status: libsveltosv1beta1.EventReportStatus{
				AgentFailureMessage: &staleMsg,
			},
		}
		initObjects := []client.Object{eventReport, eventSource}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		evaluation.InitializeManagerWithSkip(ctx, logger,
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		// Same matching resources as the ones already stored
		Expect(evaluation.CreateEventReport(manager, ctx, eventSource, matchingResources, nil, nil)).To(Succeed())

		currentEventReport := &libsveltosv1beta1.EventReport{}
		Expect(c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: eventSource.Name},
			currentEventReport)).To(Succeed())
		Expect(currentEventReport.Status.AgentFailureMessage).To(BeNil())
		Expect(currentEventReport.Spec.MatchingResources).To(Equal(matchingResources))
	})

	It("patchEventReportAgentFailure is a no-op when EventReport does not exist yet", func() {
		eventSource = &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(eventSource).Build()

		evaluation.InitializeManagerWithSkip(ctx, logger,
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		evaluation.PatchEventReportAgentFailure(manager, ctx, eventSource.Name, fmt.Errorf("%s", agentFailureTestMessage))

		currentEventReport := &libsveltosv1beta1.EventReport{}
		err := c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: eventSource.Name},
			currentEventReport)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("patchEventReportAgentFailure is a no-op when the error message is unchanged", func() {
		// Otherwise a persistently-failing evaluation would reset Phase every single cycle, and
		// event-manager's/sveltos-applier's own collector would keep refetching and redelivering
		// the same unchanged report forever instead of settling once it's actually been delivered.
		sameMsg := agentFailureTestMessage
		processed := libsveltosv1beta1.ReportProcessed
		eventSource = &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:      eventSource.Name,
				Namespace: sveltosNamespace,
			},
			Status: libsveltosv1beta1.EventReportStatus{
				AgentFailureMessage: &sameMsg,
				Phase:               &processed,
			},
		}
		initObjects := []client.Object{eventReport, eventSource}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		evaluation.InitializeManagerWithSkip(ctx, logger,
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		evaluation.PatchEventReportAgentFailure(manager, ctx, eventSource.Name, fmt.Errorf("%s", sameMsg))

		currentEventReport := &libsveltosv1beta1.EventReport{}
		Expect(c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: eventSource.Name},
			currentEventReport)).To(Succeed())
		Expect(currentEventReport.Status.Phase).ToNot(BeNil())
		Expect(*currentEventReport.Status.Phase).To(Equal(libsveltosv1beta1.ReportProcessed))
	})

	It("createEventReport clears AgentFailureMessage on success", func() {
		namespace := randomString()
		eventSource = &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:     groupApps,
						Version:   apiVersionV1,
						Kind:      kindDeployment,
						Namespace: namespace,
					},
				},
			},
		}

		staleMsg := staleAgentFailureMessage
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Name:      eventSource.Name,
				Namespace: sveltosNamespace,
			},
			Status: libsveltosv1beta1.EventReportStatus{
				AgentFailureMessage: &staleMsg,
			},
		}
		initObjects := []client.Object{eventReport, eventSource}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		evaluation.InitializeManagerWithSkip(ctx, logger,
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		deplRef := &corev1.ObjectReference{
			Namespace:  namespace,
			Name:       randomString(),
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
		}
		matchingResources := []corev1.ObjectReference{*deplRef}
		Expect(evaluation.CreateEventReport(manager, ctx, eventSource, matchingResources,
			nil, nil)).To(Succeed())

		currentEventReport := &libsveltosv1beta1.EventReport{}
		Expect(c.Get(ctx, types.NamespacedName{Namespace: sveltosNamespace, Name: eventSource.Name},
			currentEventReport)).To(Succeed())
		Expect(currentEventReport.Status.AgentFailureMessage).To(BeNil())
		Expect(currentEventReport.Spec.MatchingResources).To(Equal(matchingResources))
	})

	It("sendEventReport sends EventReport to management cluster", func() {
		createNamespace(clusterNamespace)

		eventSource = &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:   "",
						Version: apiVersionV1,
						Kind:    kindNamespace,
					},
				},
			},
		}
		Expect(testEnv.Create(ctx, eventSource)).To(Succeed())
		waitForObject(ctx, testEnv.Client, eventSource)

		phase := libsveltosv1beta1.ReportDelivering
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: sveltosNamespace,
				Name:      eventSource.Name,
			},
			Spec: libsveltosv1beta1.EventReportSpec{
				EventSourceName: eventSource.Name,
			},
			Status: libsveltosv1beta1.EventReportStatus{
				Phase: &phase,
			},
		}

		Expect(testEnv.Create(ctx, eventReport)).To(Succeed())
		waitForObject(ctx, testEnv.Client, eventReport)

		evaluation.InitializeManagerWithSkip(ctx, logger,
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)
		manager := evaluation.GetManager()

		Expect(evaluation.SendEventReport(manager, ctx, eventSource)).To(Succeed())

		// SendEventReport creates eventReport in manager.clusterNamespace

		// Use Eventually so cache is in sync
		eventReportName := libsveltosv1beta1.GetEventReportName(eventSource.Name, clusterName, &clusterType)
		Eventually(func() error {
			currentEventReport := &libsveltosv1beta1.EventReport{}
			return testEnv.Get(ctx,
				types.NamespacedName{Namespace: clusterNamespace, Name: eventReportName}, currentEventReport)
		}, timeout, pollingInterval).Should(BeNil())

		currentEventReport := &libsveltosv1beta1.EventReport{}
		Expect(testEnv.Get(ctx,
			types.NamespacedName{Namespace: clusterNamespace, Name: eventReportName}, currentEventReport)).To(Succeed())
		Expect(currentEventReport.Spec.ClusterName).To(Equal(clusterName))
		Expect(currentEventReport.Spec.ClusterNamespace).To(Equal(clusterNamespace))
		Expect(currentEventReport.Spec.EventSourceName).To(Equal(eventSource.Name))
		Expect(currentEventReport.Spec.ClusterType).To(Equal(clusterType))
		v, ok := currentEventReport.Labels[libsveltosv1beta1.EventReportClusterTypeLabel]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(strings.ToLower(string(libsveltosv1beta1.ClusterTypeCapi))))

		v, ok = currentEventReport.Labels[libsveltosv1beta1.EventSourceNameLabel]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(eventSource.Name))

		v, ok = currentEventReport.Labels[libsveltosv1beta1.EventReportClusterNameLabel]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(clusterName))

		v, ok = currentEventReport.Labels[libsveltosv1beta1.EventReportClusterTypeLabel]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(strings.ToLower(string(clusterType))))
	})

	It("cleanEventReport marks eventReport as deleted", func() {
		phase := libsveltosv1beta1.ReportDelivering
		eventReport := &libsveltosv1beta1.EventReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: sveltosNamespace,
				Name:      eventSource.Name,
				Finalizers: []string{
					libsveltosv1beta1.EventReportFinalizer,
				},
			},
			Spec: libsveltosv1beta1.EventReportSpec{
				EventSourceName: eventSource.Name,
			},
			Status: libsveltosv1beta1.EventReportStatus{
				Phase: &phase,
			},
		}

		initObjects := []client.Object{
			eventReport,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(initObjects...).
			WithObjects(initObjects...).Build()

		evaluation.InitializeManagerWithSkip(ctx, logger,
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		Expect(evaluation.CleanEventReport(manager, ctx, eventReport.Name)).To(Succeed())

		err := c.Get(ctx,
			types.NamespacedName{Name: eventReport.Name, Namespace: sveltosNamespace},
			eventReport)
		Expect(err).To(BeNil())
		Expect(eventReport.DeletionTimestamp.IsZero()).To(BeFalse())

		phase = libsveltosv1beta1.ReportWaitingForDelivery
		Expect(eventReport.Status.Phase).ToNot(BeNil())
		Expect(*eventReport.Status.Phase).To(Equal(phase))
	})

	It("MarshalSliceOfUnstructured", func() {
		key := randomString()
		value := randomString()

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
		Expect(testEnv.Create(ctx, ns)).To(Succeed())
		waitForObject(ctx, testEnv.Client, ns)

		depl1 := getDeployment(3, 3)
		depl1.Namespace = ns.Name
		depl1.Labels = map[string]string{key: value}
		Expect(testEnv.Create(ctx, depl1)).To(Succeed())
		waitForObject(ctx, testEnv.Client, depl1)

		depl2 := getDeployment(3, 3)
		depl2.Namespace = ns.Name
		depl2.Labels = map[string]string{key: value}
		Expect(testEnv.Create(ctx, depl2)).To(Succeed())
		waitForObject(ctx, testEnv.Client, depl2)

		eventSource = &libsveltosv1beta1.EventSource{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.EventSourceSpec{
				ResourceSelectors: []libsveltosv1beta1.ResourceSelector{
					{
						Group:   groupApps,
						Version: apiVersionV1,
						Kind:    kindDeployment,
						LabelFilters: []libsveltosv1beta1.LabelFilter{
							{Key: key, Operation: libsveltosv1beta1.OperationEqual, Value: value},
						},
						Namespace: ns.Name,
					},
				},
				CollectResources: true,
			},
		}

		evaluation.InitializeManagerWithSkip(ctx, logger,
			testEnv.Config, testEnv.Client, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		gvk := &schema.GroupVersionKind{
			Group:   groupApps,
			Version: apiVersionV1,
			Kind:    kindDeployment,
		}

		Expect(evaluation.StartWatcher(manager, ctx, evaluation.NewWatchKey(*gvk, ""))).To(Succeed())

		Eventually(func() bool {
			_, collectedRespurce, err := evaluation.GetEventMatchingResources(manager, ctx, eventSource,
				logger)
			if err != nil {
				return false
			}
			return len(collectedRespurce) == 2
		}, timeout, pollingInterval).Should(BeTrue())

		_, collectedRespurce, err := evaluation.GetEventMatchingResources(manager, ctx, eventSource,
			logger)
		Expect(err).To(BeNil())
		Expect(collectedRespurce).ToNot(BeNil())
		Expect(len(collectedRespurce)).To(Equal(2))
		var result []byte
		result, err = evaluation.MarshalSliceOfUnstructured(manager, collectedRespurce)
		Expect(err).To(BeNil())
		Expect(result).ToNot(BeNil())

		elements, err := deployer.CustomSplit(string(result))
		Expect(err).To(BeNil())
		Expect(len(elements)).ToNot(BeZero())

		foundDepl1 := false
		foundDepl2 := false
		for i := range elements {
			if elements[i] == "" {
				continue
			}

			var policy *unstructured.Unstructured
			policy, err = k8s_utils.GetUnstructured([]byte(elements[i]))
			Expect(err).To(BeNil())

			if policy.GetNamespace() == depl1.Namespace && policy.GetName() == depl1.Name {
				foundDepl1 = true
			}

			if policy.GetNamespace() == depl2.Namespace && policy.GetName() == depl2.Name {
				foundDepl2 = true
			}
		}
		Expect(foundDepl1).To(BeTrue())
		Expect(foundDepl2).To(BeTrue())
	})

	It("buildListForEventSources only considers EventSources listed in the per-cluster ConfigMap in agentless mode",
		func() {
			eventSourceForThisCluster := &libsveltosv1beta1.EventSource{
				ObjectMeta: metav1.ObjectMeta{
					Name: randomString(),
				},
				Spec: libsveltosv1beta1.EventSourceSpec{
					ResourceSelectors: []libsveltosv1beta1.ResourceSelector{pods},
				},
			}

			eventSourceForAnotherCluster := &libsveltosv1beta1.EventSource{
				ObjectMeta: metav1.ObjectMeta{
					Name: randomString(),
				},
				Spec: libsveltosv1beta1.EventSourceSpec{
					ResourceSelectors: []libsveltosv1beta1.ResourceSelector{kubeadmconfigs},
				},
			}

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: clusterNamespace,
					Name:      mgmtagent.GetConfigMapName(clusterName, clusterType),
				},
				Data: map[string]string{
					mgmtagent.GetKeyForEventSource(randomString(), eventSourceForThisCluster.Name): eventSourceForThisCluster.Name,
				},
			}

			initObjects := []client.Object{
				eventSourceForThisCluster, eventSourceForAnotherCluster, configMap,
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()

			evaluation.InitializeManagerWithSkip(ctx, logger,
				nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

			manager := evaluation.GetManager()
			Expect(manager).ToNot(BeNil())
			evaluation.SetIsInMgmtCluster(true)

			gvks, err := evaluation.BuildListForEventSources(manager, ctx)
			Expect(err).To(BeNil())

			podsGVK := schema.GroupVersionKind{Group: pods.Group, Version: pods.Version, Kind: pods.Kind}
			kubeadmconfigsGVK := schema.GroupVersionKind{
				Group: kubeadmconfigs.Group, Version: kubeadmconfigs.Version, Kind: kubeadmconfigs.Kind,
			}

			By("the GVK referenced by the EventSource meant for this cluster is included")
			Expect(gvks[evaluation.NewWatchKey(podsGVK, "")]).To(BeTrue())

			By("the GVK referenced only by another cluster's EventSource is not included")
			Expect(gvks[evaluation.NewWatchKey(kubeadmconfigsGVK, "")]).To(BeFalse())
		})
})
