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

package evaluation

import (
	"fmt"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/restmapper"
)

// remoteRESTMapper resolves a kind, in a given version, to the REST resource serving it.
type remoteRESTMapper interface {
	RESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error)
}

// groupVersionDiscoverer is what groupVersionMapper needs from a discovery client.
type groupVersionDiscoverer interface {
	ServerResourcesForGroupVersion(groupVersion string) (*metav1.APIResourceList, error)
}

// groupVersionMapper resolves REST mappings of a managed cluster asking the cluster only for the
// group versions it is asked about, and keeps just those in memory.
//
// The discovery mapper of client-go (restmapper.DeferredDiscoveryRESTMapper) downloads and keeps
// every resource of every group of the cluster, and so it grows with the number of CRDs in the
// cluster. sveltos-agent watches only a few kinds, so that would be a copy of the whole API of each
// managed cluster to resolve a handful of names. With one manager per managed cluster, the cost is
// paid by every cluster served by the process.
//
// A group version which is not known yet is fetched when first needed, which covers kinds asked
// for long after the manager started. A kind which is missing from a group version already known
// is looked up again in the cluster, which covers a CRD installed after the manager started. Each
// of these is a single request for a single group version.
type groupVersionMapper struct {
	discovery groupVersionDiscoverer

	// mu protects all fields below
	mu sync.RWMutex
	// resources holds, for each group version fetched so far, what the cluster serves in it
	resources map[schema.GroupVersion][]metav1.APIResource
	// mapper is built from resources, and replaced every time resources changes
	mapper meta.RESTMapper
	// generation counts the times the cluster was asked for a group version
	generation uint64
	// fetchedAt is, for each group version, the generation after the last time the cluster was
	// asked for it. Callers which found a kind missing at the same time use it to ask the cluster
	// once, not once each.
	fetchedAt map[schema.GroupVersion]uint64
}

func newGroupVersionMapper(discovery groupVersionDiscoverer) *groupVersionMapper {
	return &groupVersionMapper{
		discovery: discovery,
		resources: make(map[schema.GroupVersion][]metav1.APIResource),
		mapper:    restmapper.NewDiscoveryRESTMapper(nil),
		fetchedAt: make(map[schema.GroupVersion]uint64),
	}
}

// RESTMapping returns the REST mapping of gk in the given version. The version must be set, as
// only that group version is fetched from the cluster. If the mapping is not known, the group
// version is fetched (again, if already known) and the lookup is retried once.
func (g *groupVersionMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	if len(versions) != 1 || versions[0] == "" {
		return nil, fmt.Errorf("a single version is required to map %s, got %v", gk.String(), versions)
	}
	groupVersion := schema.GroupVersion{Group: gk.Group, Version: versions[0]}

	mapping, generation, err := g.lookup(gk, groupVersion.Version)
	if err == nil || !meta.IsNoMatchError(err) {
		return mapping, err
	}

	if refreshErr := g.refresh(groupVersion, generation, err); refreshErr != nil {
		return nil, refreshErr
	}

	mapping, _, err = g.lookup(gk, groupVersion.Version)
	return mapping, err
}

// lookup returns the mapping known for gk, and the generation the lookup was made at.
func (g *groupVersionMapper) lookup(gk schema.GroupKind, version string) (*meta.RESTMapping, uint64, error) {
	g.mu.RLock()
	mapper := g.mapper
	generation := g.generation
	g.mu.RUnlock()

	mapping, err := mapper.RESTMapping(gk, version)
	return mapping, generation, err
}

// refresh fetches groupVersion from the cluster, unless another caller did it after the lookup
// which made this one necessary (seenGeneration is the generation of that lookup). noMatchErr is
// what the lookup returned: it is handed back if the cluster does not serve the group version at
// all (for example, its CRD is not installed), so callers see a no match error in that case as
// they would from any mapper.
func (g *groupVersionMapper) refresh(groupVersion schema.GroupVersion, seenGeneration uint64, noMatchErr error) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.fetchedAt[groupVersion] > seenGeneration {
		return nil
	}

	resourceList, err := g.discovery.ServerResourcesForGroupVersion(groupVersion.String())
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to discover %s: %w", groupVersion.String(), err)
	}

	if apierrors.IsNotFound(err) {
		delete(g.resources, groupVersion)
	} else {
		g.resources[groupVersion] = resourceList.APIResources
	}
	g.rebuildMapper()
	g.generation++
	g.fetchedAt[groupVersion] = g.generation

	if apierrors.IsNotFound(err) {
		return noMatchErr
	}
	return nil
}

// Reset forgets everything known about the cluster: a group version is fetched again the next time it
// is needed. It is called when a CustomResourceDefinition changes, so that a kind which is no longer
// served stops being mapped.
func (g *groupVersionMapper) Reset() {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.resources = make(map[schema.GroupVersion][]metav1.APIResource)
	g.rebuildMapper()
	// Callers which found a kind missing before the reset must not skip the fetch it requires
	g.generation++
	g.fetchedAt = make(map[schema.GroupVersion]uint64)
}

// rebuildMapper creates the mapper from the group versions fetched so far. The caller must hold
// the write lock.
func (g *groupVersionMapper) rebuildMapper() {
	groups := make(map[string]*restmapper.APIGroupResources)
	for groupVersion, apiResources := range g.resources {
		group, ok := groups[groupVersion.Group]
		if !ok {
			group = &restmapper.APIGroupResources{
				Group:              metav1.APIGroup{Name: groupVersion.Group},
				VersionedResources: make(map[string][]metav1.APIResource),
			}
			groups[groupVersion.Group] = group
		}

		version := metav1.GroupVersionForDiscovery{GroupVersion: groupVersion.String(), Version: groupVersion.Version}
		if len(group.Group.Versions) == 0 {
			// Any version can be the preferred one: callers always ask for a specific version
			group.Group.PreferredVersion = version
		}
		group.Group.Versions = append(group.Group.Versions, version)
		group.VersionedResources[groupVersion.Version] = apiResources
	}

	groupResources := make([]*restmapper.APIGroupResources, 0, len(groups))
	for _, group := range groups {
		groupResources = append(groupResources, group)
	}

	g.mapper = restmapper.NewDiscoveryRESTMapper(groupResources)
}
