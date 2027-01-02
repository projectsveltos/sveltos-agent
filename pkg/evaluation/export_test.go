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
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/crd"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
)

// Those are used only for uts

// Classifier
var (
	IsVersionAMatch                   = (*manager).isVersionAMatch
	GetResourcesForResourceSelector   = (*manager).getResourcesForResourceSelector
	CleanClassifierReport             = (*manager).cleanClassifierReport
	CreateClassifierReport            = (*manager).createClassifierReport
	PatchClassifierReportAgentFailure = (*manager).patchClassifierReportAgentFailure
	EvaluateClassifierInstance        = (*manager).evaluateClassifierInstance
	AggregatedClassification          = (*manager).aggregatedClassification
	BuildList                         = (*manager).buildList
	BuildListForHealthChecks          = (*manager).buildListForHealthChecks
	BuildListForEventSources          = (*manager).buildListForEventSources
	BuildListForReloaders             = (*manager).buildListForReloaders
	BuildSortedList                   = (*manager).buildSortedList
	GvkInstalled                      = (*manager).gvkInstalled
	GvkNamespaced                     = (*manager).gvkNamespaced
	GetInstalledResources             = (*manager).getInstalledResources
	WatchKeysForResourceSelector      = (*manager).watchKeysForResourceSelector
	GetManamegentClusterClient        = (*manager).getManamegentClusterClient
	SendClassifierReport              = (*manager).sendClassifierReport
)

var RemoveBulkyFields = removeBulkyFields

// watchKey and installedResource are unexported (map keys/values used only internally); these
// aliases plus constructors let tests build and inspect them without exporting the fields
// themselves.
type (
	WatchKey          = watchKey
	InstalledResource = installedResource
)

func NewWatchKey(gvk schema.GroupVersionKind, namespace string) WatchKey {
	return watchKey{gvk: gvk, namespace: namespace}
}

func NewInstalledResource(namespaced bool) InstalledResource {
	return installedResource{namespaced: namespaced}
}

type (
	HealthStatus = healthStatus
)

// healthCheck
var (
	GetResourceHealthStatuses                    = (*manager).getResourceHealthStatuses
	FetchHealthCheckResources                    = (*manager).fetchHealthCheckResources
	GetHealthStatus                              = (*manager).getHealthStatus
	ApplyFlapping                                = (*manager).applyFlapping
	CreateHealthCheckReport                      = (*manager).createHealthCheckReport
	SendHealthCheckReport                        = (*manager).sendHealthCheckReport
	CleanHealthCheckReport                       = (*manager).cleanHealthCheckReport
	PatchHealthCheckReportAgentFailure           = (*manager).patchHealthCheckReportAgentFailure
	PatchHealthCheckReportAgentFailureIfTooLarge = (*manager).patchHealthCheckReportAgentFailureIfTooLarge
)

// eventSource
var (
	GetEventMatchingResources                = (*manager).getEventMatchingResources
	AggregatedSelection                      = (*manager).aggregatedSelection
	FetchResourcesMatchingEventSource        = (*manager).fetchResourcesMatchingEventSource
	FetchResourcesMatchingResourceSelector   = (*manager).fetchResourcesMatchingResourceSelector
	GetManagedClusterServiceAccountNamespace = (*manager).getManagedClusterServiceAccountNamespace
	ShouldListInNamespace                    = shouldListInNamespace
	GetResourceInterface                     = getResourceInterface
	GetConfigWithImpersonation               = (*manager).getConfigWithImpersonation
	IsMatchForEventSource                    = (*manager).isMatchForEventSource
	IsMatchForResourceSelectorScript         = (*manager).isMatchForResourceSelectorScript
	CreateEventReport                        = (*manager).createEventReport
	SendEventReport                          = (*manager).sendEventReport
	CleanEventReport                         = (*manager).cleanEventReport
	MarshalSliceOfUnstructured               = (*manager).marshalSliceOfUnstructured
	PatchEventReportAgentFailure             = (*manager).patchEventReportAgentFailure
	EvaluateEventSourceInstance              = (*manager).evaluateEventSourceInstance
	IsRequestTooLarge                        = isRequestTooLarge
	PatchEventReportAgentFailureIfTooLarge   = (*manager).patchEventReportAgentFailureIfTooLarge
)

// reloader
var (
	EvaluateReloaderInstance        = (*manager).evaluateReloaderInstance
	GetResourceVolumeMounts         = (*manager).getResourceVolumeMounts
	UpdateReloaderReport            = (*manager).updateReloaderReport
	EvaluateMountedResource         = (*manager).evaluateMountedResource
	CreateReloaderReport            = (*manager).createReloaderReport
	SendReloaderReportToMgtmCluster = (*manager).sendReloaderReportToMgtmCluster
)

// nats
var (
	ProcessCloudEvent          = (*manager).processCloudEvent
	LoadMessagingConfiguration = (*manager).loadMessagingConfiguration
	ConnectOptions             = (*manager).connectOptions
	IsCloudEventAMatch         = (*manager).isCloudEventAMatch
)

type (
	MessagingAuthorization = messagingAuthorization
	MessagingUser          = messagingUser
)

const (
	NatsSecretName = natsSecretName
	NatsKey        = natsKey
)

func GetReloaderMap() map[corev1.ObjectReference]*libsveltosset.Set {
	return managerInstance.reloaderMap
}

func GetResourceMap() map[corev1.ObjectReference]*libsveltosset.Set {
	return managerInstance.resourceMap
}

func GetVolumeMap() map[corev1.ObjectReference]*libsveltosset.Set {
	return managerInstance.volumeMap
}

func Reset() {
	managerInstance = nil
}

func GetWatchers() map[WatchKey]struct{} {
	return managerInstance.watchers
}

// UpdateWatchers, StartWatcher and StopWatcher hold m.mu while they run, like
// buildResourceToWatch does for the code under test: event handlers read what they change.

func UpdateWatchers(m *manager, ctx context.Context, resourceToWatch []WatchKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.updateWatchers(ctx, resourceToWatch)
}

func StopWatcher(m *manager, key WatchKey) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.stopWatcher(key)
}

// StartWatcher starts the watcher for key and waits for its informer to sync: tests evaluate
// right after, and startWatcher itself does not wait (see its doc comment).
func StartWatcher(m *manager, ctx context.Context, key WatchKey) error {
	m.mu.Lock()
	err := m.startWatcher(ctx, key)
	m.mu.Unlock()
	if err != nil {
		return err
	}

	informer, ok := m.getKeyInformer(key)
	if !ok {
		return nil
	}

	if !cache.WaitForCacheSync(ctx.Done(), informer.Informer().HasSynced) {
		return fmt.Errorf("failed to sync cache for %s", key.String())
	}
	return nil
}

// GetKeyInformer returns the informer serving key, if a watcher has been started for it
func GetKeyInformer(key WatchKey) (informers.GenericInformer, bool) {
	return managerInstance.getKeyInformer(key)
}

// SetResourcesToWatch sets the list of resources the manager last started watchers for
func SetResourcesToWatch(keys []WatchKey) {
	managerInstance.resourcesToWatch = keys
}

func GetUnknownResourcesToWatch() []schema.GroupVersionKind {
	return managerInstance.unknownResourcesToWatch
}

func IsFactoryStarted() bool {
	return managerInstance.factoryStarted
}

// TestWatchScope is a WatchScope for tests: it includes the given namespaces and can be
// switched on and off, the way a real scope can be switched.
type TestWatchScope struct {
	namespaces []string
	active     atomic.Bool
}

// Active implements WatchScope.
func (s *TestWatchScope) Active() bool { return s.active.Load() }

// Includes implements WatchScope.
func (s *TestWatchScope) Includes(namespace string) bool {
	return slices.Contains(s.namespaces, namespace)
}

// Namespaces implements WatchScope.
func (s *TestWatchScope) Namespaces() []string { return s.namespaces }

// SetActive switches the restriction on or off.
func (s *TestWatchScope) SetActive(active bool) { s.active.Store(active) }

// SetScopedNamespaces sets managerInstance's watch scope, the same as passing a WatchScope
// including namespaces to InitializeManager. Given an empty/nil slice the manager is not
// scoped: everything is watched cluster-wide. The returned scope starts active.
func SetScopedNamespaces(namespaces []string) *TestWatchScope {
	scope := &TestWatchScope{namespaces: namespaces}
	if len(namespaces) == 0 {
		managerInstance.watchScope = clusterWideScope{}
		return scope
	}

	scope.active.Store(true)
	managerInstance.watchScope = scope
	return scope
}

func SetIsInMgmtCluster(isInMgmtCluster bool) {
	managerInstance.isInMgmtCluster = isInMgmtCluster
}

func GetConfigMapGVK() *schema.GroupVersionKind {
	return getConfigMapGVK()
}

func GetSecretGVK() *schema.GroupVersionKind {
	return getSecretGVK()
}

func InitializeManagerWithSkip(ctx context.Context, l logr.Logger, config *rest.Config, c client.Client,
	sveltosNamespace, clusterNamespace, clusterName string, cluserType libsveltosv1beta1.ClusterType,
	intervalInSecond int64) {

	// Used only for testing purposes (so to avoid using testEnv when not required by test)
	if managerInstance == nil {
		getManagerLock.Lock()
		defer getManagerLock.Unlock()
		if managerInstance == nil {
			l.V(logs.LogInfo).Info(fmt.Sprintf("Creating manager now. Interval (in seconds): %d", intervalInSecond))
			managerInstance = &manager{log: l, localClient: c, localConfig: config, remoteClient: c, remoteConfig: config,
				reloaderTargetsClient: c, watchScope: clusterWideScope{}}
			managerInstance.classifierJobQueue = make(map[string]bool)
			managerInstance.healthCheckJobQueue = make(map[string]bool)
			managerInstance.natsEventSources = make(map[string]bool)
			managerInstance.interval = time.Duration(intervalInSecond) * time.Second
			managerInstance.nats = &sync.RWMutex{}
			managerInstance.mu = &sync.Mutex{}

			managerInstance.resourcesToWatch = make([]watchKey, 0)
			managerInstance.rebuildResourceToWatch = 0
			managerInstance.watchMu = &sync.Mutex{}

			managerInstance.sveltosNamespace = sveltosNamespace
			managerInstance.clusterNamespace = clusterNamespace
			managerInstance.clusterName = clusterName
			managerInstance.clusterType = cluserType

			managerInstance.unknownResourcesToWatch = make([]schema.GroupVersionKind, 0)

			managerInstance.watchers = make(map[watchKey]struct{})
			managerInstance.activeWatchers = make(map[watchKey]struct{})
			managerInstance.keyInformers = make(map[watchKey]*keyInformer)
			managerInstance.factoryStarted = false

			managerInstance.initializeLuaPools(managerInstance.luaRegistrySize, managerInstance.luaCallStackSize)

			if managerInstance.remoteConfig != nil {
				managerInstance.initializeRemoteFactory(ctx)
			}

			managerInstance.initializeReloaderMaps()

			go managerInstance.buildResourceToWatch(ctx)
			// Do not start a watcher for CustomResourceDefinition. Meant to be used by ut only
			// go managerInstance.watchCustomResourceDefinition(ctx)
		}
	}
}

type (
	SortedCorev1ObjectReference = sortedCorev1ObjectReference
	Manager                     = manager
)

// Accessors on a manager created with NewManager (not the process-wide one).

func ReloaderMapOf(evaluator Evaluator) map[corev1.ObjectReference]*libsveltosset.Set {
	return evaluator.(*manager).reloaderMap
}

func ResourceMapOf(evaluator Evaluator) map[corev1.ObjectReference]*libsveltosset.Set {
	return evaluator.(*manager).resourceMap
}

func ClassifierLuaPoolOf(evaluator Evaluator) *sync.Pool {
	return evaluator.(*manager).classifierLuaPool
}

func SetUnknownResourcesToWatchOf(evaluator Evaluator, gvks []schema.GroupVersionKind) {
	evaluator.(*manager).unknownResourcesToWatch = gvks
}

func RestartIfNeededOf(evaluator Evaluator, gvk *schema.GroupVersionKind, action crd.ChangeType) {
	evaluator.(*manager).restartIfNeeded(gvk, action)
}

// NewManagerForImpersonation returns a manager (not the process-wide one) with only what is needed
// to compute the identity to impersonate.
func NewManagerForImpersonation(l logr.Logger, localClient client.Client, remoteConfig *rest.Config,
	isInMgmtCluster bool, sveltosNamespace, clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType) *Manager {

	return &manager{
		log: l, localClient: localClient, remoteConfig: remoteConfig, isInMgmtCluster: isInMgmtCluster,
		sveltosNamespace: sveltosNamespace, clusterNamespace: clusterNamespace, clusterName: clusterName,
		clusterType: clusterType, watchScope: clusterWideScope{},
	}
}

// NewManagerWithRESTMapper returns a manager (not the process-wide one) whose remote REST mapper
// is mapper. factoryStarted tells whether the remote clients are considered initialized.
func NewManagerWithRESTMapper(l logr.Logger, mapper meta.RESTMapper, factoryStarted bool) *Manager {
	return &manager{
		log: l, mu: &sync.Mutex{}, remoteMapper: mapper, factoryStarted: factoryStarted,
		watchScope: clusterWideScope{}, unknownResourcesToWatch: make([]schema.GroupVersionKind, 0),
	}
}

// RestartIfNeededOfManager is RestartIfNeededOf for a manager built with NewManagerWithRESTMapper.
func RestartIfNeededOfManager(m *Manager, gvk *schema.GroupVersionKind, action crd.ChangeType) {
	m.restartIfNeeded(gvk, action)
}

// NewVersionCheckClient is newVersionCheckClient.
func NewVersionCheckClient(localConfig *rest.Config, localMapper meta.RESTMapper, localClient client.Client,
	l logr.Logger) client.Client {

	return newVersionCheckClient(localConfig, localMapper, localClient, l)
}

// RemoteRESTMapper is what the manager uses to map the kinds it watches to REST resources.
type RemoteRESTMapper = remoteRESTMapper

// GroupVersionDiscoverer is what the mapper of the managed cluster needs from a discovery client.
type GroupVersionDiscoverer = groupVersionDiscoverer

// NewGroupVersionMapper returns the mapper the manager uses for a managed cluster, backed by
// discovery.
func NewGroupVersionMapper(discovery GroupVersionDiscoverer) RemoteRESTMapper {
	return newGroupVersionMapper(discovery)
}
