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
	"net"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	lua "github.com/yuin/gopher-lua"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2/textlogger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/crd"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	"github.com/projectsveltos/libsveltos/lib/roles"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
	"github.com/projectsveltos/libsveltos/lib/sveltos_upgrade"
)

//+kubebuilder:rbac:groups="events.k8s.io",resources=events,verbs=create;update;patch

var (
	getManagerLock  = &sync.Mutex{}
	managerInstance *manager
)

const (
	factoryError  = "manager remoteFactory not started yet"
	jsonTagName   = "json"
	coreV1Version = "v1"

	capiClusterKind = "Cluster"
)

type ReactToNotification func(gvk *schema.GroupVersionKind, obj interface{})

type manager struct {
	log          logr.Logger
	remoteClient client.Client // points to the managed cluster
	localClient  client.Client // points to the clustyer where Sveltos Agent is running (managed cluster or the management cluster)
	remoteConfig *rest.Config  // points to the managed cluster
	localConfig  *rest.Config  // points to the clustyer where Sveltos Agent is running (managed cluster or the management cluster)

	// versionCheckClient is an uncached client to the same cluster as localClient, used only for
	// the per-cluster version-tracking ConfigMap (storeVersionForCompatibilityChecks). In agentless
	// mode, localClient's ConfigMap cache is scoped down to just the policy ConfigMap's name; reading
	// this differently-named ConfigMap through that cache would always report NotFound.
	versionCheckClient client.Client

	// reloaderTargetsClient is an uncached client to the same cluster as remoteClient, used only
	// for reading a Reloader's own target Deployment/StatefulSet/DaemonSet by namespace+name (to
	// inspect its mounted ConfigMaps/Secrets). Outside agentless mode remoteClient is the cached
	// manager client with no ByObject scoping configured for these kinds (see getCtrlOptions in
	// the app package), so a single Get through it would pull the whole cluster's Deployments (etc.)
	// into a cluster-wide cache/watch just to read one already-known object, needing cluster-wide
	// RBAC for no reason: the per-namespace watch this Reloader actually needs is already handled
	// separately, via remoteDynamicClient/buildListForReloaders.
	reloaderTargetsClient client.Client

	isInMgmtCluster  bool
	sendReport       bool
	sveltosNamespace string
	clusterNamespace string
	clusterName      string
	clusterType      libsveltosv1beta1.ClusterType

	watchMu *sync.Mutex
	// rebuildResourceToWatch indicates (value different from zero) that list
	// of resources to watch needs to be rebuilt
	rebuildResourceToWatch uint32
	// resourcesToWatch contains list of (GVK, namespace) pairs to watch. Namespace is empty
	// for a cluster-wide watch: today's default, and the only kind used when namespace-scoped
	// watch mode is not configured or not active (see watchKeysForResourceSelector).
	resourcesToWatch []watchKey

	// watchScope, when active, restricts namespace-scoping-aware watches/lists (Classifier/
	// HealthCheck/EventSource ResourceSelectors and Reloader's ReloaderInfo entries, all via
	// watchKeysForResourceSelector) to the namespaces it names instead of cluster-wide, whenever
	// the underlying selector/entry doesn't already pin an explicit namespace of its own
	// (ReloaderInfo always does, so it never actually fans out; a ResourceSelector's Namespace
	// being empty means "match anywhere", which does). It is never nil: by default it is not
	// active, so everything is watched/listed cluster-wide.
	//
	// Reloader's agentless-mode ConfigMap/Secret companion watch (see buildListForReloaders) is
	// deliberately NOT gated by the scope being active: it's scoped unconditionally to the
	// namespaces active Reloaders' own ReloaderInfo entries already name, since a Pod can only
	// mount a ConfigMap/Secret from its own namespace.
	watchScope WatchScope

	mu   *sync.Mutex
	nats *sync.RWMutex

	// classifierJobQueue contains name of all Classifier instances that need to be evaluated
	classifierJobQueue map[string]bool

	// healthCheckJobQueue contains name of all HealthCheck instances that need to be evaluated
	healthCheckJobQueue map[string]bool

	// eventSourceJobQueue contains name of all EventSource instances that need to be evaluated
	eventSourceJobQueue map[string]bool

	// natsEventSources contains name of all EventSource instances that need to process incoming
	// NATS messages
	natsEventSources map[string]bool

	// reloaderJobQueue contains:
	// - kind:name of all Reloader instances that need to be evaluated
	// - kind:namespace/name of all ConfigMap instances that have changed
	// - kind:namespace/name of all Secrets instances that have changed
	reloaderJobQueue map[string]bool

	// interval is the interval at which queued Classifiers are evaluated
	interval time.Duration

	// watchers tracks if we have already attached an event handler to the informer, one entry
	// per (GVK, namespace) actually being watched
	watchers map[watchKey]struct{}

	// activeWatchers tracks if we actually want to process events for this (GVK, namespace)
	// right now
	activeWatchers map[watchKey]struct{}

	// List of resources to watch not installed in the cluster yet
	unknownResourcesToWatch []schema.GroupVersionKind

	// react is the method that gets invoked when any of the resources
	// being watched changes
	reactNode        ReactToNotification
	reactClassifier  ReactToNotification
	reactHealthCheck ReactToNotification
	reactEventSource ReactToNotification
	reactReloader    ReactToNotification

	messagingConfigurationHash []byte

	eventRecorder events.EventRecorder

	// Call stack size. This defaults to `lua.CallStackSize`.
	luaCallStackSize int
	// Data stack size. This defaults to `lua.RegistrySize`.
	luaRegistrySize int

	discardManagedFields bool

	remoteMapper remoteRESTMapper
	// factoryStarted is true once remoteMapper and remoteDynamicClient are initialized, i.e.
	// once informers can be created
	factoryStarted bool

	// remoteDynamicClient is the client every informer in keyInformers lists and watches with
	remoteDynamicClient dynamic.Interface

	// keyInformers holds the informer serving each (GVK, namespace) being watched. startWatcher
	// adds an entry, stopWatcher stops the informer and removes it. Evaluation only reads
	// from it: it never creates an informer. keyInformersMu guards the map, as evaluation and
	// the watchers rebuild run in different goroutines.
	keyInformers   map[watchKey]*keyInformer
	keyInformersMu sync.RWMutex

	enableNatsWatcher bool

	// restart is called when a CustomResourceDefinition a Classifier/HealthCheck/EventSource is
	// waiting for gets installed, so the watcher on it can be started (see restartIfNeeded)
	restart func()

	// Lua states are pooled per policy type. The pools belong to the manager: managers of
	// different clusters can live in the same process.
	classifierLuaPool  *sync.Pool
	eventSourceLuaPool *sync.Pool
	healthCheckLuaPool *sync.Pool

	// reloaderMap, resourceMap and volumeMap are per cluster as well
	// key: Reloader: value: set of all Deployment/StatefulSet/DaemonSet referenced by reloader
	reloaderMap map[corev1.ObjectReference]*libsveltosset.Set
	// key: Deployment/StatefulSet/DaemonSet: value: set of all Reloaders referencing it
	resourceMap map[corev1.ObjectReference]*libsveltosset.Set
	// key: ConfigMap/Secret: value: set of all Deployment/StatefulSet/DaemonSet mounting it
	volumeMap map[corev1.ObjectReference]*libsveltosset.Set
}

// ManagerParams contains what is needed to create the manager of a cluster.
//
// LocalConfig/LocalClient point to the cluster where sveltos-agent is running (either the management
// cluster or the managed cluster).
// RemoteConfig/RemoteClient point to the managed cluster (irrespective of where sveltos-agent is running).
// WatchScope, when set and active, restricts namespace-scoping-aware watches/lists to the
// namespaces it names (see the watchScope field for why); a nil WatchScope watches/lists
// everything, cluster-wide.
type ManagerParams struct {
	LocalConfig, RemoteConfig *rest.Config
	LocalClient, RemoteClient client.Client

	SveltosNamespace string
	ClusterNamespace string
	ClusterName      string
	ClusterType      libsveltosv1beta1.ClusterType
	Version          string

	IntervalInSecond     int64
	IsInMgmtCluster      bool
	SendReport           bool
	DiscardManagedFields bool
	EnableNatsWatcher    bool

	EventRecorder events.EventRecorder
	WatchScope    WatchScope

	// LocalRESTMapper is the REST mapper of the cluster LocalConfig points to. The manager builds clients of
	// its own for that cluster: given this mapper they do not build, and keep, a copy of their own. A process
	// serving many clusters passes the mapper all of them share. When nil, each client builds its own.
	LocalRESTMapper meta.RESTMapper

	// LuaCallStackSize and LuaRegistrySize size the Lua states. Zero means the Lua default.
	LuaCallStackSize int
	LuaRegistrySize  int

	// RestartFunc is called when a CustomResourceDefinition, a Classifier/HealthCheck/EventSource
	// is waiting for, gets installed. When nil the process is sent SIGTERM, which is right when
	// the process serves one cluster only. A process serving several clusters must restart just
	// the one the manager belongs to.
	RestartFunc func()
}

// InitializeManager initializes the process-wide manager
// localConfig/localClient point to the cluster where sveltos-agent is running (either the management cluster
// or the managed cluster)
// remoteConfig/remoteClient point to the managed cluster (irrespective of where sveltos-agent is running)
// watchScope, when set and active, restricts namespace-scoping-aware watches/lists to the
// namespaces it names (see the watchScope field for why); a nil watchScope watches/lists
// everything, cluster-wide.
func InitializeManager(ctx context.Context, l logr.Logger, localConfig, remoteConfig *rest.Config,
	localClient, remoteClient client.Client, sveltosNamespace, clusterNamespace, clusterName, version string,
	cluserType libsveltosv1beta1.ClusterType, intervalInSecond int64,
	isInMgmtCluster, sendReport, discardManagedFields, enableNatsWatcher bool, er events.EventRecorder,
	watchScope WatchScope) {

	getManagerLock.Lock()
	defer getManagerLock.Unlock()

	if managerInstance != nil {
		return
	}

	managerInstance = newManager(ctx, l, &ManagerParams{
		LocalConfig: localConfig, RemoteConfig: remoteConfig,
		LocalClient: localClient, RemoteClient: remoteClient,
		SveltosNamespace: sveltosNamespace, ClusterNamespace: clusterNamespace, ClusterName: clusterName,
		ClusterType: cluserType, Version: version,
		IntervalInSecond: intervalInSecond, IsInMgmtCluster: isInMgmtCluster, SendReport: sendReport,
		DiscardManagedFields: discardManagedFields, EnableNatsWatcher: enableNatsWatcher,
		EventRecorder: er, WatchScope: watchScope,
	})
}

// NewManager creates and starts the manager of a cluster, independent of the process-wide one
// (see InitializeManager). It is what a process serving several clusters uses: one manager per
// cluster. Everything the manager starts ends when ctx is canceled.
func NewManager(ctx context.Context, l logr.Logger, params *ManagerParams) Evaluator {
	return newManager(ctx, l, params)
}

func newManager(ctx context.Context, l logr.Logger, params *ManagerParams) *manager {
	l.V(logs.LogInfo).Info(fmt.Sprintf("Creating manager now. Interval (in seconds): %d", params.IntervalInSecond))

	m := &manager{log: l,
		localClient: params.LocalClient, localConfig: params.LocalConfig,
		remoteClient: params.RemoteClient, remoteConfig: params.RemoteConfig,
	}

	m.versionCheckClient = newVersionCheckClient(params.LocalConfig, params.LocalRESTMapper, params.LocalClient, l)
	m.reloaderTargetsClient = newReloaderTargetsClient(params.RemoteConfig, params.RemoteClient, l)
	m.classifierJobQueue = make(map[string]bool)
	m.healthCheckJobQueue = make(map[string]bool)
	m.eventSourceJobQueue = make(map[string]bool)
	m.reloaderJobQueue = make(map[string]bool)
	m.natsEventSources = make(map[string]bool)
	m.interval = time.Duration(params.IntervalInSecond) * time.Second
	m.mu = &sync.Mutex{}
	m.nats = &sync.RWMutex{}
	m.enableNatsWatcher = params.EnableNatsWatcher

	m.resourcesToWatch = make([]watchKey, 0)
	m.rebuildResourceToWatch = 0
	m.watchMu = &sync.Mutex{}

	m.unknownResourcesToWatch = make([]schema.GroupVersionKind, 0)

	m.watchers = make(map[watchKey]struct{})
	m.activeWatchers = make(map[watchKey]struct{})
	m.keyInformers = make(map[watchKey]*keyInformer)
	m.watchScope = getWatchScope(params.WatchScope)

	m.isInMgmtCluster = params.IsInMgmtCluster
	m.sendReport = params.SendReport
	m.sveltosNamespace = params.SveltosNamespace
	m.clusterNamespace = params.ClusterNamespace
	m.clusterName = params.ClusterName
	m.clusterType = params.ClusterType
	m.discardManagedFields = params.DiscardManagedFields
	m.eventRecorder = params.EventRecorder

	m.luaCallStackSize = lua.CallStackSize
	if params.LuaCallStackSize > 0 {
		m.luaCallStackSize = params.LuaCallStackSize
	}
	m.luaRegistrySize = lua.RegistrySize
	if params.LuaRegistrySize > 0 {
		m.luaRegistrySize = params.LuaRegistrySize
	}
	m.factoryStarted = false

	m.restart = params.RestartFunc
	if m.restart == nil {
		m.restart = terminateProcess
	}

	m.initializeLuaPools(m.luaRegistrySize, m.luaCallStackSize)

	m.initializeReloaderMaps()

	go m.initializeRemoteFactory(ctx)

	if params.EnableNatsWatcher {
		go m.listenForCloudEvents(ctx)
	}

	wg := m.startEvaluationLoops(ctx)

	go m.buildResourceToWatch(ctx)
	go m.storeVersionForCompatibilityChecks(ctx, params.Version, params.ClusterNamespace,
		params.ClusterName, params.ClusterType, params.IsInMgmtCluster, wg)
	m.startCRDWatcherIfNeeded(ctx)

	return m
}

// terminateProcess sends SIGTERM to the process: the way to restart when the process serves one cluster.
func terminateProcess() {
	if killErr := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); killErr != nil {
		panic("kill -TERM failed")
	}
}

// startEvaluationLoops starts the async evaluation goroutine for each policy type
// (Classifiers/HealthChecks/EventSources/Reloaders -- always in the same cluster where
// sveltos-agent is running) and returns the WaitGroup they signal on their first pass, so a
// caller that needs to wait for that (storeVersionForCompatibilityChecks) can.
func (m *manager) startEvaluationLoops(ctx context.Context) *sync.WaitGroup {
	var wg sync.WaitGroup

	wg.Add(1)
	go m.evaluateClassifiers(ctx, &wg)
	wg.Add(1)
	go m.evaluateHealthChecks(ctx, &wg)
	wg.Add(1)
	go m.evaluateEventSources(ctx, &wg)
	wg.Add(1)
	go m.evaluateReloaders(ctx, &wg)

	return &wg
}

// startCRDWatcherIfNeeded starts the watcher for CustomResourceDefinition (this needs to be
// started in the managed cluster), unless namespace-scoped watch mode is active:
// CustomResourceDefinition is cluster-scoped, and a customer's namespace-restricted credential
// can't watch it either way. If a Classifier's CRD-presence classification then needs it, it
// fails with a normal RBAC error through whatever error path already exists -- self-explanatory,
// not a gap to build new messaging for.
func (m *manager) startCRDWatcherIfNeeded(ctx context.Context) {
	if m.namespaceScopingActive() {
		return
	}

	go crd.WatchCustomResourceDefinition(ctx, m.remoteConfig, m.restartIfNeeded, m.log)
}

// newVersionCheckClient builds the uncached client used only for the version-tracking
// ConfigMap (see manager.versionCheckClient). Falls back to localClient - the pre-existing,
// cached behavior - if the uncached client can't be built, rather than leaving version
// tracking without a client at all.
func newVersionCheckClient(localConfig *rest.Config, localMapper meta.RESTMapper, localClient client.Client,
	l logr.Logger) client.Client {

	versionCheckClient, err := client.New(localConfig, client.Options{Mapper: localMapper})
	if err != nil {
		l.Error(err, "failed to create uncached client for version tracking, falling back to cached client")
		return localClient
	}
	return versionCheckClient
}

// newReloaderTargetsClient builds the uncached client used only for reading a Reloader's own
// target Deployment/StatefulSet/DaemonSet (see manager.reloaderTargetsClient). Falls back to
// remoteClient - the pre-existing, cached behavior - if the uncached client can't be built,
// rather than leaving that lookup without a client at all.
func newReloaderTargetsClient(remoteConfig *rest.Config, remoteClient client.Client, l logr.Logger) client.Client {
	reloaderTargetsClient, err := client.New(remoteConfig, client.Options{})
	if err != nil {
		l.Error(err, "failed to create uncached client for reloader targets, falling back to cached client")
		return remoteClient
	}
	return reloaderTargetsClient
}

// initializeRemoteFactory handles the setup with a fixed 5-second retry loop.
func (m *manager) initializeRemoteFactory(ctx context.Context) {
	m.log.V(logs.LogInfo).Info("starting remote factory initialization loop")

	err := m.tryInitialize()
	if err == nil {
		m.log.V(logs.LogInfo).Info("successfully initialized remote discovery and factory")
		return
	}

	const interval = 5 * time.Second
	for {
		err := m.tryInitialize()
		if err == nil {
			m.log.V(logs.LogInfo).Info("successfully initialized remote discovery and factory")
			return
		}

		m.log.V(logs.LogInfo).Error(err, "failed to initialize remote factory, will retry in 5 seconds")

		select {
		case <-ctx.Done():
			m.log.V(logs.LogInfo).Info("stopping remote factory initialization: context canceled")
			return
		case <-time.After(interval):
		}
	}
}

func (m *manager) tryInitialize() error {
	dc, err := discovery.NewDiscoveryClientForConfig(m.remoteConfig)
	if err != nil {
		return fmt.Errorf("discovery client error: %w", err)
	}

	mapper := newGroupVersionMapper(dc)

	dClient, err := dynamic.NewForConfig(m.remoteConfig)
	if err != nil {
		return fmt.Errorf("dynamic client error: %w", err)
	}

	m.remoteMapper = mapper
	m.remoteDynamicClient = dClient

	m.mu.Lock()
	m.factoryStarted = true
	m.mu.Unlock()
	return nil
}

// namespaceScopingActive reports whether namespace-scoped watch mode is actually in effect
// right now, as decided by the watch scope. Both this and watchKeysForResourceSelector must
// agree on it, the same way drift-detection-manager's isWithinWatchScope and
// updateGVKMapAndStartWatcher do.
func (m *manager) namespaceScopingActive() bool {
	return m.watchScope.Active()
}

// NamespaceScopingActive is the exported form of namespaceScopingActive, for callers outside
// this package (the Reloader controller, to decide whether ConfigMap/Secret mount-change
// detection should come from this package's own per-namespace informers instead of its own
// cluster-wide controller-runtime watch; see ReloaderReconciler.SetupWithManager).
func (m *manager) NamespaceScopingActive() bool {
	return m.namespaceScopingActive()
}

// GetManager returns the manager instance.
// Returns nil if manager has not been initialized yet
func GetManager() *manager {
	getManagerLock.Lock()
	defer getManagerLock.Unlock()
	if managerInstance != nil {
		return managerInstance
	}
	return nil
}

func (m *manager) LuaConfig(callStackSize, registrySize int) {
	m.luaCallStackSize = callStackSize
	m.luaRegistrySize = registrySize
}

func (m *manager) Reset() {
	getManagerLock.Lock()
	defer getManagerLock.Unlock()
	managerInstance = nil
}

func (m *manager) RegisterNodeMethod(react ReactToNotification) {
	m.reactNode = react
}

func (m *manager) RegisterClassifierMethod(react ReactToNotification) {
	m.reactClassifier = react
}

func (m *manager) RegisterHealthCheckMethod(react ReactToNotification) {
	m.reactHealthCheck = react
}

func (m *manager) RegisterEventSourceMethod(react ReactToNotification) {
	m.reactEventSource = react
}

func (m *manager) RegisterReloaderMethod(react ReactToNotification) {
	m.reactReloader = react
}

func (m *manager) ReEvaluateResourceToWatch() {
	atomic.StoreUint32(&m.rebuildResourceToWatch, 1)
}

// EvaluateClassifier queues a Classifier instance for evaluation
func (m *manager) EvaluateClassifier(classifierName string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	logger := m.log
	logger = logger.WithValues("classifier", classifierName)

	logger.V(logs.LogDebug).Info("queue classifier for evaluation")

	m.classifierJobQueue[classifierName] = true
}

// EvaluateHealthCheck queues a HealthCheck instance for evaluation
func (m *manager) EvaluateHealthCheck(healthCheckName string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	logger := m.log
	logger = logger.WithValues("healthCheck", healthCheckName)

	logger.V(logs.LogDebug).Info("queue healthCheck for evaluation")

	m.healthCheckJobQueue[healthCheckName] = true
}

// EvaluateEventSource queues a EventSource instance for evaluation
func (m *manager) EvaluateEventSource(eventSourceName string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	logger := m.log
	logger = logger.WithValues("eventSource", eventSourceName)

	logger.V(logs.LogDebug).Info("queue eventSource for evaluation")

	m.eventSourceJobQueue[eventSourceName] = true
}

// RegisterNatsEventSource registers an EventSource that need to be evaluated
// anytime a CloudEvent is received over a NATS subject
func (m *manager) RegisterNatsEventSource(eventSourceName string) {
	m.nats.Lock()
	defer m.nats.Unlock()

	logger := m.log
	logger = logger.WithValues("eventSource", eventSourceName)

	logger.V(logs.LogDebug).Info("eventSource needs to process CloudEvents")

	m.natsEventSources[eventSourceName] = true
}

// UnregisterNatsEventSource removes an EventSource from the list of EventSources
// that are actively handling NATS messages.
func (m *manager) UnregisterNatsEventSource(eventSourceName string) {
	m.nats.Lock()
	defer m.nats.Unlock()

	logger := m.log
	logger = logger.WithValues("eventSource", eventSourceName)

	logger.V(logs.LogDebug).Info("eventSource needs to process CloudEvents")

	delete(m.natsEventSources, eventSourceName)
}

// EvaluateReloader queues a Reloader instance for evaluation
func (m *manager) EvaluateReloader(reloaderName string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	logger := m.log
	logger = logger.WithValues("reloader", reloaderName)

	logger.V(logs.LogDebug).Info("queue reloader for evaluation")

	m.reloaderJobQueue[fmt.Sprintf("%s:%s", libsveltosv1beta1.ReloaderKind, reloaderName)] = true
}

// EvaluateConfigMap queues a ConfigMap instance for evaluation
func (m *manager) EvaluateConfigMap(configMapNamespace, configMapName string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	logger := m.log
	logger = logger.WithValues("configMap", fmt.Sprintf("%s/%s", configMapNamespace, configMapName))

	logger.V(logs.LogDebug).Info("queue configMap for evaluation")

	m.reloaderJobQueue[fmt.Sprintf("ConfigMap:%s/%s", configMapNamespace, configMapName)] = true
}

// EvaluateSecret queues a Secret instance for evaluation
func (m *manager) EvaluateSecret(secretNamespace, secretName string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	logger := m.log
	logger = logger.WithValues("secret", fmt.Sprintf("%s/%s", secretNamespace, secretName))

	logger.V(logs.LogDebug).Info("queue secret for evaluation")

	m.reloaderJobQueue[fmt.Sprintf("Secret:%s/%s", secretNamespace, secretName)] = true
}

// resetRESTMapper makes the REST mapper discover the API resources again the next time it is used.
//
// The mapper caches what discovery returned and, once that cache has been filled, never refreshes
// it by itself: a CustomResourceDefinition installed afterwards stays unknown to it ("no matches
// for kind") until the process restarts. Anything that changes the API resources served by the
// cluster must reset it.
func (m *manager) resetRESTMapper() {
	mapper := m.getRemoteMapper()
	if mapper == nil {
		// The mapper is created in the background: nothing is cached yet
		return
	}

	if resettable, ok := mapper.(interface{ Reset() }); ok {
		resettable.Reset()
	}
}

// getRemoteMapper returns the REST mapper of the managed cluster, nil until the remote clients are initialized.
func (m *manager) getRemoteMapper() remoteRESTMapper {
	// tryInitialize sets remoteMapper before it takes m.mu to set factoryStarted: remoteMapper may
	// only be read once factoryStarted is seen true, which is what orders the two.
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.factoryStarted {
		return nil
	}

	return m.remoteMapper
}

// restartIfNeeded reacts to a CustomResourceDefinition being added, modified or deleted.
//
// The REST mapper is always reset, so the new (or removed) kind is seen at its next use. A modify
// matters too: a new CustomResourceDefinition is served by the API server only once it is
// Established, and a mapper refilled before that would miss it.
//
// If there is any classifier/healthCheck using this GVK, restart agent
// On restart, agent will be able to start a watcher (a watcher
// cannot be started on api-resources not present in the cluster)
func (m *manager) restartIfNeeded(gvk *schema.GroupVersionKind, action crd.ChangeType) {
	m.resetRESTMapper()

	if action == crd.Modify {
		return
	}

	logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))
	logger.V(logs.LogDebug).Info(fmt.Sprintf("react to CustomResourceDefinition %s change",
		gvk.String()))

	for i := range m.unknownResourcesToWatch {
		tmpGVK := m.unknownResourcesToWatch[i]
		if reflect.DeepEqual(*gvk, tmpGVK) {
			m.restart()
		}
	}
}

func (m *manager) getKubeconfig(ctx context.Context) ([]byte, error) {
	secret := &corev1.Secret{}
	key := client.ObjectKey{
		Namespace: m.sveltosNamespace,
		Name:      libsveltosv1beta1.ClassifierSecretName,
	}

	if err := m.localClient.Get(ctx, key, secret); err != nil {
		return nil, errors.Wrapf(err, "Failed to get secret %s", key)
	}

	for _, contents := range secret.Data {
		return contents, nil
	}

	return nil, nil
}

// getServiceAccountInfo returns the namespace/name of the ServiceAccount
// representing the admin that created this object
func (m *manager) getServiceAccountInfo(obj client.Object) (namespace, name string) {
	labels := obj.GetLabels()
	if labels == nil {
		return "", ""
	}

	return labels[libsveltosv1beta1.ServiceAccountNamespaceLabel],
		labels[libsveltosv1beta1.ServiceAccountNameLabel]
}

// getManagedClusterServiceAccountNamespace returns the namespace, in the managed cluster, of the ServiceAccount
// representing the tenant admin saNamespace/saName (a ServiceAccount in the management cluster).
// A RoleRequest can ask for this ServiceAccount to be created in a namespace other than the Sveltos one.
//   - sveltos-agent in the managed cluster: event-manager/healthcheck-manager set the namespace as an
//     annotation on the object they deploy (always overwriting any value set by the tenant admin).
//   - sveltos-agent in the management cluster: the object is the one created by the tenant admin, so its
//     annotations cannot be trusted. The namespace is read from the RoleRequests for this tenant admin.
//
// If no namespace was chosen, the Sveltos namespace is returned.
func (m *manager) getManagedClusterServiceAccountNamespace(ctx context.Context, obj client.Object,
	saNamespace, saName string) (string, error) {

	if saName == "" {
		return "", nil
	}

	if !m.isInMgmtCluster {
		if namespace := obj.GetAnnotations()[libsveltosv1beta1.ManagedClusterServiceAccountNamespaceAnnotation]; namespace != "" {
			return namespace, nil
		}
		return m.sveltosNamespace, nil
	}

	clusterRef := m.getClusterRef()
	namespace, err := roles.GetServiceAccountNamespaceInManagedCluster(ctx, m.localClient, clusterRef,
		saNamespace, saName, m.sveltosNamespace)
	if err != nil {
		if meta.IsNoMatchError(err) {
			// RoleRequest CRD is not installed: no tenant admin can have asked for a namespace
			return m.sveltosNamespace, nil
		}
		return "", errors.Wrapf(err, "failed to get the ServiceAccount namespace in the managed cluster")
	}
	return namespace, nil
}

// getClusterRef returns a reference to the managed cluster, as stored in RoleRequest.Status.ClusterInfo
func (m *manager) getClusterRef() *corev1.ObjectReference {
	clusterRef := &corev1.ObjectReference{Namespace: m.clusterNamespace, Name: m.clusterName}
	if m.clusterType == libsveltosv1beta1.ClusterTypeSveltos {
		clusterRef.APIVersion = libsveltosv1beta1.GroupVersion.String()
		clusterRef.Kind = libsveltosv1beta1.SveltosClusterKind
	} else {
		clusterRef.APIVersion = clusterv1.GroupVersion.String()
		clusterRef.Kind = capiClusterKind
	}
	return clusterRef
}

func (m *manager) storeVersionForCompatibilityChecks(ctx context.Context, version string, clusterNamespace, clusterName string,
	clusterType libsveltosv1beta1.ClusterType, isAgentInMgmtMode bool, wg *sync.WaitGroup) {

	wg.Wait() // Wait for sveltos-agent to evaluate classifers, healthChecks, eventoSources and reloaders once

	m.log.V(logs.LogInfo).Info(fmt.Sprintf("store version %s for compatibility checks", version))
	for {
		err := sveltos_upgrade.StoreSveltosAgentVersion(ctx, m.versionCheckClient, m.sveltosNamespace, version,
			clusterNamespace, clusterName, clusterType, isAgentInMgmtMode, m.log)
		if err == nil {
			break
		}
		m.log.V(logs.LogInfo).Error(err, fmt.Sprintf("failed to store version %s for compatibility checks", version))

		// The manager can be stopped while this is retrying (the cluster is not served anymore): stop with it
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func getConfigMapGVK() *schema.GroupVersionKind {
	return &schema.GroupVersionKind{
		Group:   "",
		Version: coreV1Version,
		Kind:    "ConfigMap",
	}
}

func getSecretGVK() *schema.GroupVersionKind {
	return &schema.GroupVersionKind{
		Group:   "",
		Version: coreV1Version,
		Kind:    "Secret",
	}
}

func isTimeout(err error) bool {
	// Check context deadline
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	// Check network timeout
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// isRequestTooLarge returns true if err means an object was too large to be stored. The apiserver
// answers with RequestEntityTooLarge when the request exceeds its limit. When the limit hit is the
// gRPC one between apiserver and etcd, the error reaches the client only as text.
func isRequestTooLarge(err error) bool {
	if err == nil {
		return false
	}

	return apierrors.IsRequestEntityTooLargeError(err) || strings.Contains(err.Error(), "code = ResourceExhausted")
}

// samePtrString reports whether a and b are both nil, or both non-nil with equal values. Used by
// the patch*ReportAgentFailure functions to skip a redundant Status write when AgentFailureMessage
// hasn't actually changed: without this, a persistently-failing evaluation would reset Phase to
// ReportWaitingForDelivery every single cycle, and the management-cluster counterpart (classifier,
// event-manager, or sveltos-applier in pull mode) would keep refetching/redelivering the same
// unchanged report forever instead of settling once it's been delivered.
func samePtrString(a, b *string) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return a == nil || *a == *b
}
