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
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/tools/cache"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
)

// watchKey identifies one watch: a GVK plus the namespace it's scoped to. Namespace is empty
// for a cluster-wide watch -- today's only kind, and still the only kind used whenever
// namespace-scoped watch mode is not configured or not active (see namespaceScopingActive
// and watchKeysForResourceSelector).
type watchKey struct {
	gvk       schema.GroupVersionKind
	namespace string
}

func (k watchKey) String() string {
	if k.namespace == "" {
		return k.gvk.String()
	}
	return fmt.Sprintf("%s/%s", k.namespace, k.gvk.String())
}

// resourceSelectorNamespaceOutOfScope reports whether selectorNamespace is explicitly set and
// namespace-scoped watch mode is active, but selectorNamespace is not one of the configured
// --watch-namespaces. A cluster-wide/"match anywhere" selector (selectorNamespace == "") is never
// out of scope this way: watchKeysForResourceSelector already confines that case to
// scopedNamespaces itself, it never has a specific namespace to be wrong about.
func (m *manager) resourceSelectorNamespaceOutOfScope(selectorNamespace string) bool {
	if !m.namespaceScopingActive() || selectorNamespace == "" {
		return false
	}
	return !m.watchScope.Includes(selectorNamespace)
}

// watchKeysForResourceSelector returns the watchKey(s) gvk should be watched under, given the
// owning ResourceSelector's own Namespace field (selectorNamespace).
//
//   - Namespace scoping not active (see namespaceScopingActive): a single cluster-wide key,
//     same as before this feature existed. selectorNamespace is ignored entirely -- the watch
//     registry has never used ResourceSelector.Namespace, only evaluation/listing does.
//   - Active, selectorNamespace already set but outside the configured --watch-namespaces: no
//     keys at all. Watching it anyway would 403 forever (the whole point of scoping is that the
//     credential can't see outside scopedNamespaces), wedging cache.WaitForCacheSync inside
//     startWatcher forever and, with it, m.mu -- freezing every other policy type's watch rebuild
//     too, not just this one. See getDcInformers for where evaluation surfaces this as a real
//     error instead of silently returning no resources.
//   - Active, selectorNamespace already set and in scope: a single key for that namespace.
//   - Active, selectorNamespace empty ("match anywhere" for a namespaced kind, or the only
//     valid value for a cluster-scoped one): one key per configured scopedNamespaces, in place
//     of the cluster-wide watch that would otherwise be needed -- and that a genuinely scoped
//     credential may not have RBAC for. Whether gvk itself turns out to be cluster-scoped isn't
//     decided here: that needs real discovery data, not a guess from the selector alone (a
//     ResourceSelector can't tell "cluster-scoped" and "namespaced, match anywhere" apart just
//     from an empty Namespace). See updateWatchers for where cluster-scoped keys actually get
//     skipped.
func (m *manager) watchKeysForResourceSelector(gvk schema.GroupVersionKind, selectorNamespace string) []watchKey {
	if !m.namespaceScopingActive() {
		return []watchKey{{gvk: gvk}}
	}

	if selectorNamespace != "" {
		if m.resourceSelectorNamespaceOutOfScope(selectorNamespace) {
			m.log.V(logs.LogInfo).Info(fmt.Sprintf(
				"resourceSelector namespace %q is not one of the configured --watch-namespaces, "+
					"skipping watch for %s", selectorNamespace, gvk.String()))
			return nil
		}
		return []watchKey{{gvk: gvk, namespace: selectorNamespace}}
	}

	namespaces := m.watchScope.Namespaces()
	keys := make([]watchKey, 0, len(namespaces))
	for _, ns := range namespaces {
		keys = append(keys, watchKey{gvk: gvk, namespace: ns})
	}
	return keys
}

func (m *manager) buildResourceToWatch(ctx context.Context) {
	// 1. Define the core logic as a reusable function
	//    It returns true if a rebuild was attempted (regardless of success).
	rebuildIfRequested := func() {
		request := atomic.LoadUint32(&m.rebuildResourceToWatch)
		if request != 0 {
			atomic.StoreUint32(&m.rebuildResourceToWatch, 0)
			keysMap, err := m.buildList(ctx)
			if err != nil {
				m.log.Error(err, "failed to rebuild list of resources to watch")
				atomic.StoreUint32(&m.rebuildResourceToWatch, 1)
				return
			}

			tmpResourceToWatch := m.buildSortedList(keysMap)

			m.mu.Lock()
			if reflect.DeepEqual(tmpResourceToWatch, m.resourcesToWatch) {
				m.log.V(logs.LogInfo).Info("list of resources to watch has not changed")
			} else {
				m.log.V(logs.LogInfo).Info("list of resources to watch has changed")
				// Updates watchers
				err = m.updateWatchers(ctx, tmpResourceToWatch)
				if err != nil {
					m.log.Error(err, "failed to update watchers")
					atomic.StoreUint32(&m.rebuildResourceToWatch, 1) // Re-set on failure
				} else {
					m.resourcesToWatch = tmpResourceToWatch
				}
			}
			m.mu.Unlock()
		}
	}

	rebuildIfRequested()

	ticker := time.NewTicker(m.interval)
	defer ticker.Stop() // Clean up the ticker resources

	for {
		select {
		case <-ctx.Done():
			// Exit immediately if the context is canceled.
			m.log.V(logs.LogInfo).Info("Context canceled. Exiting watcher.")
			return

		case <-ticker.C:
			// The ticker has fired, now run the logic again (Scheduled Runs)
			rebuildIfRequested()
		}
	}
}

func (m *manager) buildList(ctx context.Context) (map[watchKey]bool, error) {
	resources, err := m.buildListForClassifiers(ctx)
	if err != nil {
		return nil, err
	}

	tmpResources, err := m.buildListForHealthChecks(ctx)
	if err != nil {
		return nil, err
	}
	for k := range tmpResources {
		resources[k] = true
	}

	tmpResources, err = m.buildListForEventSources(ctx)
	if err != nil {
		return nil, err
	}
	for k := range tmpResources {
		resources[k] = true
	}

	tmpResources, err = m.buildListForReloaders(ctx)
	if err != nil {
		return nil, err
	}
	for k := range tmpResources {
		resources[k] = true
	}

	if m.enableNatsWatcher {
		// The NATS configuration Secret always lives in m.sveltosNamespace (see
		// startWatcherOnSecret's doc comment) -- scoped unconditionally, not gated by
		// namespaceScopingActive.
		resources[watchKey{gvk: *getSecretGVK(), namespace: m.sveltosNamespace}] = true
	}

	return resources, nil
}

func (m *manager) buildListForClassifiers(ctx context.Context) (map[watchKey]bool, error) {
	resources := make(map[watchKey]bool)

	classifiers := &libsveltosv1beta1.ClassifierList{}
	err := m.localClient.List(ctx, classifiers)
	if err != nil {
		if meta.IsNoMatchError(err) {
			return resources, nil
		}
		return nil, err
	}

	for i := range classifiers.Items {
		classifier := &classifiers.Items[i]
		if !classifier.DeletionTimestamp.IsZero() {
			continue
		}
		resources = m.addGVKsForClassifier(classifier, resources)
	}

	return resources, nil
}

func (m *manager) buildListForHealthChecks(ctx context.Context) (map[watchKey]bool, error) {
	resources := make(map[watchKey]bool)

	// In agentless mode, not all HealthChecks in the management cluster are meant for
	// this cluster. Only those listed in the per-cluster ConfigMap are (see shouldIgnore
	// in the HealthCheckReconciler for the equivalent filtering done at reconcile time).
	var currentHealthChecks map[string]bool
	if m.isInMgmtCluster {
		var err error
		currentHealthChecks, err = m.getCurrentHealthChecks(ctx)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, err
			}
			currentHealthChecks = map[string]bool{}
		}
	}

	healthChecks := &libsveltosv1beta1.HealthCheckList{}
	err := m.localClient.List(ctx, healthChecks)
	if err != nil {
		if meta.IsNoMatchError(err) {
			return resources, nil
		}
		return nil, err
	}

	for i := range healthChecks.Items {
		healthCheck := &healthChecks.Items[i]
		if !healthCheck.DeletionTimestamp.IsZero() {
			continue
		}
		if m.isInMgmtCluster && !currentHealthChecks[healthCheck.Name] {
			continue
		}
		resources = m.addGVKsForHealthCheck(healthCheck, resources)
	}

	return resources, nil
}

func (m *manager) buildListForEventSources(ctx context.Context) (map[watchKey]bool, error) {
	resources := make(map[watchKey]bool)

	// In agentless mode, not all EventSources in the management cluster are meant for
	// this cluster. Only those listed in the per-cluster ConfigMap are (see shouldIgnore
	// in the EventSourceReconciler for the equivalent filtering done at reconcile time).
	var currentEventSources map[string]bool
	if m.isInMgmtCluster {
		var err error
		currentEventSources, err = m.getCurrentEventSources(ctx)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, err
			}
			currentEventSources = map[string]bool{}
		}
	}

	eventSources := &libsveltosv1beta1.EventSourceList{}
	err := m.localClient.List(ctx, eventSources)
	if err != nil {
		if meta.IsNoMatchError(err) {
			return resources, nil
		}
		return nil, err
	}

	for i := range eventSources.Items {
		eventSource := &eventSources.Items[i]
		if !eventSource.DeletionTimestamp.IsZero() {
			continue
		}
		if m.isInMgmtCluster && !currentEventSources[eventSource.Name] {
			continue
		}
		resources = m.addGVKsForEventSource(eventSource, resources)
	}

	return resources, nil
}

func (m *manager) buildListForReloaders(ctx context.Context) (map[watchKey]bool, error) {
	resources := make(map[watchKey]bool)

	// In agentless mode, not all Reloaders in the management cluster are meant for
	// this cluster. Only those listed in the per-cluster ConfigMap are (see shouldIgnore
	// in the ReloaderReconciler for the equivalent filtering done at reconcile time).
	var currentReloaders map[string]bool
	if m.isInMgmtCluster {
		var err error
		currentReloaders, err = m.getCurrentReloaders(ctx)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, err
			}
			currentReloaders = map[string]bool{}
		}
	}

	reloaders := &libsveltosv1beta1.ReloaderList{}
	err := m.localClient.List(ctx, reloaders)
	if err != nil {
		if meta.IsNoMatchError(err) {
			return resources, nil
		}
		return nil, err
	}

	// activeNamespaces collects the distinct namespaces this cluster's active Reloaders'
	// ReloaderInfo entries actually target, used below to scope the ConfigMap/Secret watch.
	activeNamespaces := make(map[string]bool)
	for i := range reloaders.Items {
		reloader := &reloaders.Items[i]
		if !reloader.DeletionTimestamp.IsZero() {
			continue
		}
		if m.isInMgmtCluster && !currentReloaders[reloader.Name] {
			continue
		}
		resources = m.addGVKsForReloader(reloader, resources)
		for j := range reloader.Spec.ReloaderInfo {
			activeNamespaces[reloader.Spec.ReloaderInfo[j].Namespace] = true
		}
	}

	// In agentless mode, ConfigMap and Secret changes must be watched in the managed cluster
	// via remoteFactory: the controller-runtime manager watches only the management cluster,
	// so there is no local alternative there at all.
	//
	// Outside agentless mode, ConfigMap/Secret mount-change detection is normally handled by
	// ReloaderReconciler's own cluster-wide controller-runtime watch (see SetupWithManager),
	// instead of this per-namespace path. The one exception is namespace-scoped watch mode
	// (m.namespaceScopingActive; today only reachable in pull mode, as decided by the watch scope
	// factory, see the app package). There, the whole point is avoiding a cluster-wide ConfigMap/Secret watch,
	// so ReloaderReconciler skips its own watch and this per-namespace path takes over instead,
	// the same way agentless mode already works, just against the local cluster (m.remoteClient
	// is mgr.GetClient() outside agentless mode, i.e. this process's own cluster; see the app package).
	//
	// Scoped to activeNamespaces, not scopedNamespaces/namespaceScopingActive, as a starting
	// point: a Pod can only mount a ConfigMap/Secret from its own namespace, so the only
	// namespaces that could ever matter here are the ones the active Reloaders' own target
	// resources already live in -- data Sveltos already has, not the customer-configured
	// --watch-namespaces list. That makes this graceful adaptation (correct, and strictly
	// narrower than a blanket cluster-wide watch, regardless of whether namespace-scoped watch
	// mode is configured or active at all), not the scoped feature -- ships unconditionally,
	// same as the cluster-scoped-skip in updateWatchers.
	//
	// When namespace scoping is actually active, though, activeNamespaces still has to be
	// intersected with scopedNamespaces before use: a Reloader's own ReloaderInfo can name any
	// namespace regardless of --watch-namespaces (Sveltos doesn't validate that relationship
	// when the Reloader is created), and a scoped credential has no RBAC outside the granted
	// list. Handing such a namespace to startWatcher wouldn't just fail that one watch: the
	// resulting List call 403s, the informer's Reflector retries it forever, and
	// cache.WaitForCacheSync blocks on that forever too, all while updateWatchers holds m.mu,
	// wedging every other policy type's watch rebuild along with it. Skipping it here keeps the
	// failure to exactly the Reloader that asked for something outside its own credential, a
	// self-explanatory RBAC error later when it can't do its actual job, not a global stall.
	if m.isInMgmtCluster || m.namespaceScopingActive() {
		for ns := range activeNamespaces {
			if m.namespaceScopingActive() {
				if !m.watchScope.Includes(ns) {
					m.log.V(logs.LogInfo).Info(fmt.Sprintf(
						"namespace %q is outside the configured --watch-namespaces list, "+
							"skipping ConfigMap/Secret watch for it", ns))
					continue
				}
			}
			resources[watchKey{gvk: *getConfigMapGVK(), namespace: ns}] = true
			resources[watchKey{gvk: *getSecretGVK(), namespace: ns}] = true
		}
	}

	return resources, nil
}

func (m *manager) addGVKsForClassifier(classifier *libsveltosv1beta1.Classifier,
	resources map[watchKey]bool) map[watchKey]bool {

	if classifier.Spec.DeployedResourceConstraint == nil {
		return resources
	}

	for i := range classifier.Spec.DeployedResourceConstraint.ResourceSelectors {
		rs := &classifier.Spec.DeployedResourceConstraint.ResourceSelectors[i]
		gvk := schema.GroupVersionKind{
			Group:   rs.Group,
			Kind:    rs.Kind,
			Version: rs.Version,
		}
		for _, key := range m.watchKeysForResourceSelector(gvk, rs.Namespace) {
			resources[key] = true
		}
	}

	return resources
}

func (m *manager) addGVKsForHealthCheck(healthCheck *libsveltosv1beta1.HealthCheck,
	resources map[watchKey]bool) map[watchKey]bool {

	for i := range healthCheck.Spec.ResourceSelectors {
		rs := &healthCheck.Spec.ResourceSelectors[i]
		gvk := schema.GroupVersionKind{
			Group:   rs.Group,
			Kind:    rs.Kind,
			Version: rs.Version,
		}
		for _, key := range m.watchKeysForResourceSelector(gvk, rs.Namespace) {
			resources[key] = true
		}
	}
	return resources
}

func (m *manager) addGVKsForEventSource(eventSource *libsveltosv1beta1.EventSource,
	resources map[watchKey]bool) map[watchKey]bool {

	for i := range eventSource.Spec.ResourceSelectors {
		rs := &eventSource.Spec.ResourceSelectors[i]
		gvk := schema.GroupVersionKind{
			Group:   rs.Group,
			Kind:    rs.Kind,
			Version: rs.Version,
		}
		for _, key := range m.watchKeysForResourceSelector(gvk, rs.Namespace) {
			resources[key] = true
		}
	}
	return resources
}

func (m *manager) addGVKsForReloader(reloader *libsveltosv1beta1.Reloader,
	resources map[watchKey]bool) map[watchKey]bool {

	for i := range reloader.Spec.ReloaderInfo {
		resource := &reloader.Spec.ReloaderInfo[i]
		gvk := schema.GroupVersionKind{
			// Deployment/StatefulSet/DaemonSet are all appsv1
			Group:   appsv1.SchemeGroupVersion.Group,
			Version: appsv1.SchemeGroupVersion.Version,
			Kind:    resource.Kind,
		}
		// Unlike Classifier/HealthCheck/EventSource's ResourceSelector, resource.Namespace is
		// always set (required field) -- so this always takes the single-explicit-namespace
		// branch of watchKeysForResourceSelector when scoping is active, never the fan-out one.
		for _, key := range m.watchKeysForResourceSelector(gvk, resource.Namespace) {
			resources[key] = true
		}
	}

	return resources
}

func (m *manager) buildSortedList(keysMap map[watchKey]bool) []watchKey {
	keys := make([]watchKey, len(keysMap))
	i := 0
	for k := range keysMap {
		keys[i] = k
		i++
	}

	// Sort to get deterministic test order
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].gvk.Group != keys[j].gvk.Group {
			return keys[i].gvk.Group < keys[j].gvk.Group
		}
		if keys[i].gvk.Version != keys[j].gvk.Version {
			return keys[i].gvk.Version < keys[j].gvk.Version
		}
		if keys[i].gvk.Kind != keys[j].gvk.Kind {
			return keys[i].gvk.Kind < keys[j].gvk.Kind
		}
		return keys[i].namespace < keys[j].namespace
	})

	return keys
}

func (m *manager) updateWatchers(ctx context.Context, resourceToWatch []watchKey) error {
	m.log.V(logs.LogDebug).Info("update watchers")

	apiResources, err := m.getInstalledResources()
	if err != nil {
		m.log.Error(err, "failed to get api-resources")
		return err
	}

	currentResourcesToWatch := make(map[watchKey]bool)
	for i := range resourceToWatch {
		key := resourceToWatch[i]
		currentResourcesToWatch[key] = true

		if !m.gvkInstalled(&key.gvk, apiResources) {
			m.log.V(logs.LogDebug).Info(fmt.Sprintf("%s not installed yet", key.gvk.String()))
			m.unknownResourcesToWatch = append(m.unknownResourcesToWatch, key.gvk)
			continue
		}

		if key.namespace != "" && !m.gvkNamespaced(&key.gvk, apiResources) {
			// Graceful adaptation, ships unconditionally (not gated by the scope being active,
			// see namespaceScopingActive's callers elsewhere): a namespace-scoped credential
			// cannot list a cluster-scoped resource either way, so don't attempt a watch
			// that would just 403 and error-loop.
			m.log.V(logs.LogInfo).Info(fmt.Sprintf(
				"%s is cluster-scoped, skipping namespace-scoped watch for namespace %q",
				key.gvk.String(), key.namespace))
			continue
		}

		m.log.V(logs.LogDebug).Info(fmt.Sprintf("start watcher for %s", key.String()))
		// Start watcher and invoke the registered method to react when an instance of this
		// gvk is added/deleted/modified
		if err := m.startWatcher(ctx, key); err != nil {
			return err
		}
	}

	// Cancel all watchers we are not interested in anymore
	for i := range m.resourcesToWatch {
		key := m.resourcesToWatch[i]
		if _, ok := currentResourcesToWatch[key]; !ok {
			m.stopWatcher(key)
		}
	}

	return nil
}

// installedResource records whether a GVK is currently installed in the managed cluster and,
// if so, whether it's namespace-scoped -- needed by updateWatchers to skip a namespace-scoped
// watch on a cluster-scoped GVK instead of attempting one that can only 403.
type installedResource struct {
	namespaced bool
}

// getInstalledResources fetches all installed api resources
func (m *manager) getInstalledResources() (map[schema.GroupVersionKind]installedResource, error) {
	discoveryClient, err := discovery.NewDiscoveryClientForConfig(m.remoteConfig)
	if err != nil {
		return nil, err
	}

	_, resourceList, err := discoveryClient.ServerGroupsAndResources()
	if err != nil {
		if !discovery.IsGroupDiscoveryFailedError(err) {
			return nil, err
		}
		// Log the error but continue with partial results
		m.log.V(logs.LogInfo).Error(err, "Warning. Continuing with partial discovery results.")
	}

	gvks := make(map[schema.GroupVersionKind]installedResource)

	for i := range resourceList {
		for j := range resourceList[i].APIResources {
			resource := resourceList[i].APIResources[j]
			// resource.Group and resource.Version are empty
			// see: https://github.com/kubernetes/client-go/issues/1071
			// get those from resourceList[i].GroupVersion
			group := resource.Group
			version := resource.Version
			groupVersionInfo := strings.Split(resourceList[i].GroupVersion, "/")
			//nolint: mnd // groupVersion is group/version
			if len(groupVersionInfo) == 2 {
				group = groupVersionInfo[0]
				version = groupVersionInfo[1]
			} else if len(groupVersionInfo) == 1 {
				group = ""
				version = groupVersionInfo[0]
			}
			gvk := schema.GroupVersionKind{
				Group:   group,
				Version: version,
				Kind:    resource.Kind,
			}

			gvks[gvk] = installedResource{namespaced: resource.Namespaced}
		}
	}

	return gvks, nil
}

func (m *manager) gvkInstalled(gvk *schema.GroupVersionKind,
	apiResources map[schema.GroupVersionKind]installedResource) bool {

	if gvk == nil {
		return false
	}

	_, ok := apiResources[*gvk]
	return ok
}

// gvkNamespaced reports whether gvk is a namespace-scoped resource, per apiResources (as
// returned by getInstalledResources). Callers must check gvkInstalled first -- an
// uninstalled/unknown GVK reports false here, same as a genuinely cluster-scoped one.
func (m *manager) gvkNamespaced(gvk *schema.GroupVersionKind,
	apiResources map[schema.GroupVersionKind]installedResource) bool {

	if gvk == nil {
		return false
	}

	return apiResources[*gvk].namespaced
}

func (m *manager) react(gvk *schema.GroupVersionKind, obj interface{}) {
	if m.reactClassifier != nil {
		m.reactClassifier(gvk, obj)
	}

	if m.reactHealthCheck != nil {
		m.reactHealthCheck(gvk, obj)
	}

	if m.reactEventSource != nil {
		m.reactEventSource(gvk, obj)
	}

	if m.reactReloader != nil {
		m.reactReloader(gvk, obj)
	}

	m.reactToNATS(gvk, obj)
}

// keyInformer is the informer serving one watchKey, together with the function stopping it.
type keyInformer struct {
	informer informers.GenericInformer
	stop     context.CancelFunc
}

// getKeyInformer returns the informer serving key, if a watcher has been started for it.
func (m *manager) getKeyInformer(key watchKey) (informers.GenericInformer, bool) {
	m.keyInformersMu.RLock()
	defer m.keyInformersMu.RUnlock()

	ki, ok := m.keyInformers[key]
	if !ok {
		return nil, false
	}
	return ki.informer, true
}

func (m *manager) addKeyInformer(key watchKey, ki *keyInformer) {
	m.keyInformersMu.Lock()
	defer m.keyInformersMu.Unlock()

	m.keyInformers[key] = ki
}

// removeKeyInformer stops the informer serving key, if any, and forgets it.
func (m *manager) removeKeyInformer(key watchKey) {
	m.keyInformersMu.Lock()
	defer m.keyInformersMu.Unlock()

	if ki, ok := m.keyInformers[key]; ok {
		ki.stop()
		delete(m.keyInformers, key)
	}
}

// stopWatcher stops the informer serving key, so the cache is released and no further
// list/watch request is sent to the cluster for it.
func (m *manager) stopWatcher(key watchKey) {
	if _, ok := m.watchers[key]; !ok {
		return
	}

	logger := m.log.WithValues("gvk", key.gvk.String(), "namespace", key.namespace)
	logger.V(logs.LogInfo).Info("stop watcher for gvk")

	m.removeKeyInformer(key)
	delete(m.watchers, key)
	delete(m.activeWatchers, key)
}

// startWatcher starts an informer for key, and invokes the registered method when an instance of
// key's GVK is added/deleted/modified.
//
// It does not wait for the informer to sync: updateWatchers calls it while holding m.mu, and an
// informer that can never sync (the agent has no RBAC to list the GVK, for instance) would keep
// m.mu forever, freezing every evaluation loop and every event handler, while the events
// piling up in the handlers' buffers exhaust the memory. Evaluation does not need the wait either:
// until the informer has synced, fetching the resources fails and the evaluation is retried.
func (m *manager) startWatcher(ctx context.Context, key watchKey) error {
	logger := m.log.WithValues("gvk", key.gvk.String(), "namespace", key.namespace)

	m.activeWatchers[key] = struct{}{} // Always mark as active
	_, alreadyWatched := m.watchers[key]

	// Check if handler already attached
	if alreadyWatched {
		logger.V(logs.LogDebug).Info("handler already attached to informer")
		return nil
	}

	if !m.factoryStarted {
		logger.V(logs.LogDebug).Info(factoryError)
		return errors.New(factoryError)
	}

	logger.V(logs.LogInfo).Info("start watcher")

	informer, err := m.newInformer(&key)
	if err != nil {
		logger.Error(err, "Failed to create informer")
		return err
	}

	// Attach handler
	_, err = informer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			logger.V(logs.LogDebug).Info("got add notification")
			m.filteredReact(key, obj)
		},
		UpdateFunc: func(_, newObj interface{}) {
			logger.V(logs.LogDebug).Info("got update notification")
			m.filteredReact(key, newObj)
		},
		DeleteFunc: func(obj interface{}) {
			logger.V(logs.LogDebug).Info("got delete notification")
			m.filteredReact(key, obj)
		},
	})
	if err != nil {
		logger.Error(err, "Failed to add an event handler to the informer")
		return err
	}

	informerCtx, stop := context.WithCancel(ctx)
	m.addKeyInformer(key, &keyInformer{informer: informer, stop: stop})
	m.watchers[key] = struct{}{}

	go informer.Informer().Run(informerCtx.Done())

	logger.V(logs.LogInfo).Info("watcher started")
	return nil
}

// newInformer creates the informer for key. The informer is not running yet.
func (m *manager) newInformer(key *watchKey) (informers.GenericInformer, error) {
	mapping, err := m.remoteMapper.RESTMapping(key.gvk.GroupKind(), key.gvk.Version)
	if err != nil {
		return nil, err
	}

	resourceId := schema.GroupVersionResource{
		Group:    key.gvk.Group,
		Version:  key.gvk.Version,
		Resource: mapping.Resource.Resource,
	}

	genericInformer := dynamicinformer.NewFilteredDynamicInformer(m.remoteDynamicClient, resourceId, key.namespace, 0,
		cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc}, nil)

	// Set transform to strip managed fields BEFORE starting
	err = genericInformer.Informer().SetTransform(func(obj interface{}) (interface{}, error) {
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return obj, nil
		}

		if m.discardManagedFields {
			// Strip fields never needed for evaluation to reduce cache size
			removeBulkyFields(u)
		}
		return u, nil
	})
	if err != nil {
		return nil, err
	}

	return genericInformer, nil
}

const (
	// lastAppliedConfigAnnotation is set by "kubectl apply" and holds a full copy of the object
	lastAppliedConfigAnnotation = "kubectl.kubernetes.io/last-applied-configuration"
)

// removeBulkyFields removes from obj the fields that only add to the memory used by the
// informer cache: metadata.managedFields and the last-applied-configuration annotation.
// obj is modified in place.
func removeBulkyFields(obj *unstructured.Unstructured) {
	unstructured.RemoveNestedField(obj.Object, "metadata", "managedFields")
	unstructured.RemoveNestedField(obj.Object, "metadata", "annotations", lastAppliedConfigAnnotation)

	// Do not leave behind an empty annotations map
	annotations, found, err := unstructured.NestedFieldNoCopy(obj.Object, "metadata", "annotations")
	if err != nil || !found {
		return
	}
	if annotationsMap, ok := annotations.(map[string]interface{}); ok && len(annotationsMap) == 0 {
		unstructured.RemoveNestedField(obj.Object, "metadata", "annotations")
	}
}

func (m *manager) filteredReact(key watchKey, obj interface{}) {
	m.mu.Lock()
	_, isActive := m.activeWatchers[key]
	m.mu.Unlock()

	if !isActive {
		return // Valve is closed; ignore the event
	}

	m.react(&key.gvk, obj)
}
