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
	"errors"
	"fmt"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

// fakeClusterDiscovery serves the group versions it is given and counts the requests made for
// each of them, as a cluster would see them.
type fakeClusterDiscovery struct {
	mu       sync.Mutex
	served   map[string][]metav1.APIResource
	requests map[string]int
	failWith error
}

func newFakeClusterDiscovery() *fakeClusterDiscovery {
	return &fakeClusterDiscovery{
		served:   make(map[string][]metav1.APIResource),
		requests: make(map[string]int),
	}
}

func (f *fakeClusterDiscovery) serve(groupVersion string, resources ...metav1.APIResource) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.served[groupVersion] = append(f.served[groupVersion], resources...)
}

func (f *fakeClusterDiscovery) requestsFor(groupVersion string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[groupVersion]
}

func (f *fakeClusterDiscovery) totalRequests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := 0
	for _, count := range f.requests {
		total += count
	}
	return total
}

func (f *fakeClusterDiscovery) ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.requests[groupVersion]++
	if f.failWith != nil {
		return nil, f.failWith
	}

	resources, ok := f.served[groupVersion]
	if !ok {
		return nil, apierrors.NewNotFound(schema.GroupResource{}, groupVersion)
	}
	return &metav1.APIResourceList{GroupVersion: groupVersion, APIResources: resources}, nil
}

func resource(plural, kind string, namespaced bool) metav1.APIResource {
	return metav1.APIResource{Name: plural, SingularName: kind, Kind: kind, Namespaced: namespaced}
}

var _ = Describe("Mapper of the managed cluster", func() {
	const (
		appsGroup     = "apps"
		exampleGroup  = "example.com"
		version       = "v1"
		apps          = appsGroup + "/" + version
		core          = version
		widgets       = exampleGroup + "/" + version
		widgetKind    = "Widget"
		gadgetKind    = "Gadget"
		deploymentKnd = "Deployment"
		configMapKnd  = "ConfigMap"
	)

	var cluster *fakeClusterDiscovery
	var mapper evaluation.RemoteRESTMapper

	deployment := schema.GroupKind{Group: appsGroup, Kind: deploymentKnd}
	configMap := schema.GroupKind{Group: "", Kind: configMapKnd}
	widget := schema.GroupKind{Group: exampleGroup, Kind: widgetKind}

	BeforeEach(func() {
		cluster = newFakeClusterDiscovery()
		cluster.serve(apps, resource("deployments", deploymentKnd, true), resource("deployments/status", deploymentKnd, true))
		cluster.serve(core, resource("configmaps", configMapKnd, true), resource("namespaces", kindNamespace, false))
		mapper = evaluation.NewGroupVersionMapper(cluster)
	})

	It("asks the cluster only for the group version of the kind", func() {
		mapping, err := mapper.RESTMapping(deployment, version)
		Expect(err).To(BeNil())
		Expect(mapping.Resource).To(Equal(schema.GroupVersionResource{Group: appsGroup, Version: version, Resource: "deployments"}))
		Expect(mapping.Scope.Name()).To(Equal(meta.RESTScopeNameNamespace))

		Expect(cluster.requestsFor(apps)).To(Equal(1))
		Expect(cluster.totalRequests()).To(Equal(1))
	})

	It("does not ask the cluster again for a kind it already knows", func() {
		_, err := mapper.RESTMapping(deployment, version)
		Expect(err).To(BeNil())

		for i := 0; i < 5; i++ {
			_, err = mapper.RESTMapping(deployment, version)
			Expect(err).To(BeNil())
		}
		Expect(cluster.totalRequests()).To(Equal(1))
	})

	It("maps the scope of cluster scoped kinds", func() {
		mapping, err := mapper.RESTMapping(schema.GroupKind{Kind: kindNamespace}, version)
		Expect(err).To(BeNil())
		Expect(mapping.Scope.Name()).To(Equal(meta.RESTScopeNameRoot))
	})

	It("maps a kind asked for long after the others, keeping what it knew", func() {
		_, err := mapper.RESTMapping(deployment, version)
		Expect(err).To(BeNil())

		// Later, something else is asked to be watched: one more request, for its group version only
		mapping, err := mapper.RESTMapping(configMap, version)
		Expect(err).To(BeNil())
		Expect(mapping.Resource.Resource).To(Equal("configmaps"))
		Expect(cluster.requestsFor(core)).To(Equal(1))
		Expect(cluster.requestsFor(apps)).To(Equal(1))

		// and what was known before is still known, without asking again
		_, err = mapper.RESTMapping(deployment, version)
		Expect(err).To(BeNil())
		Expect(cluster.totalRequests()).To(Equal(2))
	})

	It("keeps only what was asked for", func() {
		cluster.serve(widgets, resource("widgets", widgetKind, true))
		_, err := mapper.RESTMapping(deployment, version)
		Expect(err).To(BeNil())

		Expect(cluster.requestsFor(widgets)).To(Equal(0))
		Expect(cluster.requestsFor(core)).To(Equal(0))
	})

	It("returns a no match error, looking in the cluster each time, for a kind which is not served", func() {
		_, err := mapper.RESTMapping(widget, version)
		Expect(err).ToNot(BeNil())
		Expect(errors.Is(err, &meta.NoKindMatchError{})).To(BeTrue())
		Expect(cluster.requestsFor(widgets)).To(Equal(1))

		// The CRD could have been installed in the meantime, so the cluster is asked again
		_, err = mapper.RESTMapping(widget, version)
		Expect(errors.Is(err, &meta.NoKindMatchError{})).To(BeTrue())
		Expect(cluster.requestsFor(widgets)).To(Equal(2))
	})

	It("finds a kind whose CRD was installed after the mapper was used", func() {
		_, err := mapper.RESTMapping(widget, version)
		Expect(errors.Is(err, &meta.NoKindMatchError{})).To(BeTrue())

		cluster.serve(widgets, resource("widgets", widgetKind, true))

		mapping, err := mapper.RESTMapping(widget, version)
		Expect(err).To(BeNil())
		Expect(mapping.Resource.Resource).To(Equal("widgets"))
	})

	It("finds a kind added to a group version the mapper already knows", func() {
		cluster.serve(widgets, resource("widgets", widgetKind, true))
		_, err := mapper.RESTMapping(widget, version)
		Expect(err).To(BeNil())

		gadget := schema.GroupKind{Group: exampleGroup, Kind: gadgetKind}
		_, err = mapper.RESTMapping(gadget, version)
		Expect(errors.Is(err, &meta.NoKindMatchError{})).To(BeTrue())

		// A second CRD of the same group and version is installed
		cluster.serve(widgets, resource("gadgets", gadgetKind, false))

		mapping, err := mapper.RESTMapping(gadget, version)
		Expect(err).To(BeNil())
		Expect(mapping.Resource.Resource).To(Equal("gadgets"))

		// and the one known before is still there
		_, err = mapper.RESTMapping(widget, version)
		Expect(err).To(BeNil())
	})

	It("keeps the versions of a group apart", func() {
		cluster.serve(exampleGroup+"/v1alpha1", resource("oldwidgets", widgetKind, true))
		cluster.serve(widgets, resource("widgets", widgetKind, true))

		mapping, err := mapper.RESTMapping(widget, "v1alpha1")
		Expect(err).To(BeNil())
		Expect(mapping.Resource.Resource).To(Equal("oldwidgets"))

		mapping, err = mapper.RESTMapping(widget, version)
		Expect(err).To(BeNil())
		Expect(mapping.Resource.Resource).To(Equal("widgets"))
	})

	It("forgets a group version which is no longer served", func() {
		cluster.serve(widgets, resource("widgets", widgetKind, true))
		_, err := mapper.RESTMapping(widget, version)
		Expect(err).To(BeNil())

		// The last CRD of the group is deleted, and a kind missing from the group version is asked for
		cluster.mu.Lock()
		delete(cluster.served, widgets)
		cluster.mu.Unlock()

		_, err = mapper.RESTMapping(schema.GroupKind{Group: exampleGroup, Kind: gadgetKind}, version)
		Expect(errors.Is(err, &meta.NoKindMatchError{})).To(BeTrue())

		_, err = mapper.RESTMapping(widget, version)
		Expect(errors.Is(err, &meta.NoKindMatchError{})).To(BeTrue())
	})

	It("returns other errors of the cluster, and asks again the next time", func() {
		cluster.failWith = apierrors.NewServiceUnavailable("cluster not reachable")

		_, err := mapper.RESTMapping(deployment, version)
		Expect(err).ToNot(BeNil())
		Expect(meta.IsNoMatchError(err)).To(BeFalse())
		Expect(apierrors.IsServiceUnavailable(err)).To(BeTrue())

		cluster.mu.Lock()
		cluster.failWith = nil
		cluster.mu.Unlock()

		mapping, err := mapper.RESTMapping(deployment, version)
		Expect(err).To(BeNil())
		Expect(mapping.Resource.Resource).To(Equal("deployments"))
	})

	It("requires a version", func() {
		_, err := mapper.RESTMapping(deployment)
		Expect(err).ToNot(BeNil())
		_, err = mapper.RESTMapping(deployment, "")
		Expect(err).ToNot(BeNil())
		Expect(cluster.totalRequests()).To(Equal(0))
	})

	It("is safe to use from several goroutines, asking the cluster once for each group version", func() {
		const callers = 50
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(i int) {
				defer GinkgoRecover()
				defer wg.Done()
				gk := deployment
				if i%2 == 1 {
					gk = configMap
				}
				_, err := mapper.RESTMapping(gk, version)
				Expect(err).To(BeNil(), fmt.Sprintf("caller %d", i))
			}(i)
		}
		wg.Wait()

		Expect(cluster.requestsFor(apps)).To(Equal(1))
		Expect(cluster.requestsFor(core)).To(Equal(1))
	})
})

var _ = Describe("Mapper of the managed cluster: reset", func() {
	const (
		exampleGroup = "example.com"
		version      = "v1"
		widgets      = exampleGroup + "/" + version
		widgetKind   = "Widget"
	)

	widget := schema.GroupKind{Group: exampleGroup, Kind: widgetKind}

	newResettable := func(cluster *fakeClusterDiscovery) (evaluation.RemoteRESTMapper, func()) {
		mapper := evaluation.NewGroupVersionMapper(cluster)
		resettable, ok := mapper.(interface{ Reset() })
		Expect(ok).To(BeTrue(), "the mapper can be reset, so a CustomResourceDefinition change is taken into account")
		return mapper, resettable.Reset
	}

	It("stops mapping a kind the cluster no longer serves", func() {
		cluster := newFakeClusterDiscovery()
		cluster.serve(widgets, resource("widgets", widgetKind, true))
		mapper, reset := newResettable(cluster)

		_, err := mapper.RESTMapping(widget, version)
		Expect(err).To(BeNil())

		// The CustomResourceDefinition is deleted
		cluster.mu.Lock()
		delete(cluster.served, widgets)
		cluster.mu.Unlock()
		reset()

		_, err = mapper.RESTMapping(widget, version)
		Expect(meta.IsNoMatchError(err)).To(BeTrue())
	})

	It("fetches again what it needs after a reset, and only that", func() {
		cluster := newFakeClusterDiscovery()
		cluster.serve(widgets, resource("widgets", widgetKind, true))
		cluster.serve("v1", resource("configmaps", "ConfigMap", true))
		mapper, reset := newResettable(cluster)

		_, err := mapper.RESTMapping(widget, version)
		Expect(err).To(BeNil())
		Expect(cluster.totalRequests()).To(Equal(1))

		reset()
		Expect(cluster.totalRequests()).To(Equal(1), "a reset does not contact the cluster")

		_, err = mapper.RESTMapping(widget, version)
		Expect(err).To(BeNil())
		Expect(cluster.requestsFor(widgets)).To(Equal(2))
		Expect(cluster.requestsFor("v1")).To(BeZero(), "a group version nobody asked for is not fetched")
	})

	It("sees a kind installed after a reset", func() {
		cluster := newFakeClusterDiscovery()
		mapper, reset := newResettable(cluster)

		_, err := mapper.RESTMapping(widget, version)
		Expect(meta.IsNoMatchError(err)).To(BeTrue())

		cluster.serve(widgets, resource("widgets", widgetKind, true))
		reset()

		mapping, err := mapper.RESTMapping(widget, version)
		Expect(err).To(BeNil())
		Expect(mapping.Resource.Resource).To(Equal("widgets"))
	})
})
