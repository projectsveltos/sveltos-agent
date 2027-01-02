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

package app

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"net/http/pprof"
	"os"
	"strings"
	"sync"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	"github.com/go-logr/logr"
	"github.com/spf13/pflag"
	lua "github.com/yuin/gopher-lua"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"
	cliflag "k8s.io/component-base/cli/flag"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/textlogger"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/clusterproxy"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	"github.com/projectsveltos/libsveltos/lib/mgmtagent"

	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
	"github.com/projectsveltos/sveltos-agent/controllers"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
	//+kubebuilder:scaffold:imports
)

const (
	noReports = "do-not-send-reports"

	managedCluster = "managed-cluster"

	namespace = "NAMESPACE"
)

var (
	setupLog             = ctrl.Log.WithName("setup")
	diagnosticsAddress   string
	insecureDiagnostics  bool
	runMode              string
	deployedCluster      string
	clusterNamespace     string
	clusterName          string
	clusterType          string
	restConfigQPS        float32
	restConfigBurst      int
	managedClusterQPS    float32
	managedClusterBurst  int
	webhookPort          int
	syncPeriod           time.Duration
	healthAddr           string
	version              string
	discardManagedFields bool
	luaCallStackSize     int
	luaRegistrySize      int
	evaluationInterval   int
	enableNatsWatcher    bool
	watchNamespaces      string
	groupConfigMap       string
)

// ClusterRef identifies a cluster served by sveltos-agent. A process serves one cluster, unless it runs in
// grouped mode (--group-config-map), where it serves several, each one by its own worker.
type ClusterRef struct {
	Namespace string
	Name      string
	Type      libsveltosv1beta1.ClusterType
}

func (c ClusterRef) String() string {
	return fmt.Sprintf("%s:%s/%s", c.Type, c.Namespace, c.Name)
}

// Add RBAC for the authorized diagnostics endpoint.
//+kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
//+kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

// Run runs sveltos-agent. It returns only when the process is asked to stop.
func Run() {
	scheme, err := controllers.InitScheme()
	if err != nil {
		os.Exit(1)
	}

	klog.InitFlags(nil)

	initFlags(pflag.CommandLine)

	ctrl.SetLogger(klog.Background())

	ctx := ctrl.SetupSignalHandler()
	registerForLogSettings(ctx, ctrl.Log.WithName("log-setter"))

	sveltosNamespace := os.Getenv(namespace)
	if sveltosNamespace == "" {
		setupLog.V(logs.LogInfo).Error(nil, "Missing required environment variables NAMESPACE")
		os.Exit(1)
	}

	// Limits for the clients created to access the managed cluster (used when running in the management cluster)
	clusterproxy.SetRestConfigLimits(managedClusterQPS, managedClusterBurst)

	if runGroupIfRequested(ctx, scheme, sveltosNamespace) {
		return
	}

	ref := ClusterRef{Namespace: clusterNamespace, Name: clusterName, Type: libsveltosv1beta1.ClusterType(clusterType)}

	// If the agent is running in the management cluster, the token to access the managed
	// cluster can expire and be renewed. In such a case, it is needed to create a new manager,
	// start again all controllers and the evaluation manager.
	// A context with a Done channel is created and if we detect the token has expired (by
	// getting unathorized errors), the context channel is closed which terminates the manager
	// and the evaluation manager.
	for {
		ctxWithCancel, cancel := context.WithCancel(ctx)
		restConfig := ctrl.GetConfigOrDie()
		restConfig.QPS = restConfigQPS
		restConfig.Burst = restConfigBurst

		isInMgmtCluster := deployedCluster != managedCluster

		remoteRestConfig := getRemoteRestConfig(ctxWithCancel, isInMgmtCluster, ref, restConfig)
		ctrlOptions := getCtrlOptions(scheme, isInMgmtCluster, ref)

		mgr, err := ctrl.NewManager(restConfig, ctrlOptions)
		if err != nil {
			setupLog.Error(err, "unable to start manager")
			os.Exit(1)
		}

		remoteClient := getRemoteClient(mgr, scheme, remoteRestConfig, isInMgmtCluster)

		watchScope := resolveWatchScope(ctxWithCancel, cancel, restConfig, scheme, sveltosNamespace, isInMgmtCluster)

		sendReports, doSendReports := getReportMode()

		eventRecorder, err := getEventRecorder(ctxWithCancel, mgr, remoteRestConfig, scheme, isInMgmtCluster)
		if err != nil {
			setupLog.Error(err, "unable to create the event recorder")
			os.Exit(1)
		}

		evaluation.InitializeManager(ctxWithCancel, mgr.GetLogger(), mgr.GetConfig(), remoteRestConfig,
			mgr.GetClient(), remoteClient, sveltosNamespace, clusterNamespace, clusterName, version,
			libsveltosv1beta1.ClusterType(clusterType), int64(evaluationInterval), isInMgmtCluster, doSendReports,
			discardManagedFields, enableNatsWatcher, eventRecorder,
			watchScope)
		evaluationMgr := evaluation.GetManager()
		evaluationMgr.LuaConfig(luaCallStackSize, luaRegistrySize)

		startBackgroundTasks(ctxWithCancel, mgr, remoteRestConfig, &controllersParams{
			sveltosNamespace: sveltosNamespace, ref: ref, isInMgmtCluster: isInMgmtCluster, sendReports: sendReports,
		})

		//+kubebuilder:scaffold:builder
		if isInMgmtCluster {
			// restart if Kubeconfig to access managed cluster has expired.
			go restartIfNeeded(ctxWithCancel, cancel, remoteRestConfig, ctrl.Log.WithName("restarter"))
		}

		setupChecks(mgr)

		setupLog.Info("starting manager")
		if err := mgr.Start(ctxWithCancel); err != nil {
			setupLog.Error(err, "problem running manager")
			os.Exit(1)
		}
		evaluationMgr.Reset()

		if shutdownRequested(ctx) {
			return
		}
	}
}

// runGroupIfRequested serves several clusters from this process when --group-config-map is set, and returns
// true in that case. Without the enterprise build the group runner fails and the process exits.
func runGroupIfRequested(ctx context.Context, scheme *runtime.Scheme, sveltosNamespace string) bool {
	if groupConfigMap == "" {
		return false
	}

	if err := groupRunner(ctx, scheme, sveltosNamespace); err != nil {
		setupLog.Error(err, "failed to serve the group of clusters", "configMap", groupConfigMap)
		os.Exit(1)
	}

	return true
}

// shutdownRequested returns true when the process itself was asked to stop (SIGTERM, which is also how
// a newly installed CRD restarts the agent). The loop in Run exists to rebuild everything with a fresh
// kubeconfig when only the derived context is canceled: when the parent context is done Run must
// return, so Kubernetes restarts the container.
func shutdownRequested(ctx context.Context) bool {
	if ctx.Err() == nil {
		return false
	}

	setupLog.Info("shutdown requested, exiting")

	return true
}

// getReportMode returns whether sveltos-agent sends reports to the management cluster, or just creates
// them locally, as asked by --run-mode
func getReportMode() (mode controllers.Mode, sendReports bool) {
	if runMode == noReports {
		return controllers.DoNotSendReports, false
	}

	return controllers.SendReports, true
}

// getRemoteClient returns the client used to access the cluster hosting the resources being watched.
func getRemoteClient(mgr manager.Manager, scheme *runtime.Scheme, remoteRestConfig *rest.Config,
	isInMgmtCluster bool) client.Client {

	if !isInMgmtCluster {
		return mgr.GetClient()
	}

	remoteClient, err := client.New(remoteRestConfig, client.Options{Scheme: scheme})
	if err != nil {
		setupLog.Error(err, "unable to get remote client")
		os.Exit(1)
	}

	return remoteClient
}

// resolveWatchScope returns the scope restricting which namespaces are watched, as decided by the
// WatchScopeFactory. A nil scope (the default) watches everything.
func resolveWatchScope(ctx context.Context, cancel context.CancelFunc, restConfig *rest.Config,
	scheme *runtime.Scheme, sveltosNamespace string, isInMgmtCluster bool) evaluation.WatchScope {

	watchScope, err := watchScopeFactory(ctx, &WatchScopeEnv{
		WatchNamespaces:  watchNamespaces,
		IsInMgmtCluster:  isInMgmtCluster,
		RestConfig:       restConfig,
		Scheme:           scheme,
		SveltosNamespace: sveltosNamespace,
		Restart:          cancel,
	})
	if err != nil {
		setupLog.Error(err, "unable to resolve the watch scope")
		os.Exit(1)
	}

	return watchScope
}

// startBackgroundTasks starts the goroutines that run alongside the controller-manager for the
// whole lifetime of ctx: memory-usage logging, the Classifier/HealthCheck/EventSource/Reloader
// controllers (once their CRDs are present), and the node-version poller that re-evaluates
// Classifiers on a Kubernetes version change.
func startBackgroundTasks(ctx context.Context, mgr manager.Manager, remoteRestConfig *rest.Config,
	p *controllersParams) {

	go controllers.PrintMemUsage(ctx, ctrl.Log.WithName("memory-usage"))
	// All controllers are started watching resources (Classifier/EventSource/...) in the local cluster
	// Controllers are also provided remoteRestConfig which is used to fetch resources in the managed cluster
	go func() {
		if err := startControllers(ctx, mgr, p); err != nil && ctx.Err() == nil {
			setupLog.Error(err, "unable to start controllers")
			os.Exit(1)
		}
	}()
	// Classifier instances can classify a cluster based on its version. Starts a watcher on node (in the managed
	// cluster). This will watch for node updates (in the managed cluster) and when needed will re-evaluates
	// classifier instances (fetched from the cluster where sveltos-agent is)
	go controllers.StartVersionPoller(ctx, remoteRestConfig, mgr.GetClient(), p.evaluator, mgr.GetLogger())
}

func getRemoteRestConfig(ctx context.Context, isInMgmtCluster bool, ref ClusterRef,
	restConfig *rest.Config) *rest.Config {

	// Two scenarios exist based on where sveltos-agent is running:
	// 1. Managed Cluster: Both the Kubernetes resources to watch and the Classifier/EventSource/... instances reside here.
	// 2. Management Cluster: Kubernetes resources are in the managed cluster, while Classifier/EventSource/... instances
	// 	  are in the management cluster.
	// `remoteRestConfig` always points to the cluster hosting the Kubernetes resources being watched.
	// `restConfig` points to the cluster where sveltos-agent is running.
	var remoteRestConfig *rest.Config
	if isInMgmtCluster {
		// if sveltos-agent is running in the management cluster, get the kubeconfig
		// of the managed cluster
		setupLog.V(logs.LogInfo).Info("running in management cluster")

		var err error
		remoteRestConfig, err = fetchManagedClusterRestConfig(ctx, restConfig, ref, ctrl.Log.WithName("get-kubeconfig"))
		if err != nil {
			panic(1)
		}
	} else {
		remoteRestConfig = restConfig
	}

	return remoteRestConfig
}

func getCtrlOptions(s *runtime.Scheme, isInMgmtCluster bool, ref ClusterRef) ctrl.Options {
	return ctrl.Options{
		Scheme:                 s,
		Metrics:                getDiagnosticsOptions(),
		HealthProbeBindAddress: healthAddr,
		WebhookServer: webhook.NewServer(
			webhook.Options{
				Port: webhookPort,
			}),
		Cache: getCacheOptions(isInMgmtCluster, ref),
		Controller: config.Controller{
			// This is needed to avoid the controller with name xyz already exists
			SkipNameValidation: ptr.To(true),
		},
	}
}

func getCacheOptions(isInMgmtCluster bool, ref ClusterRef) cache.Options {
	cacheOptions := cache.Options{
		SyncPeriod:       &syncPeriod,
		DefaultTransform: reduceMemoryFootprint,
	}

	if isInMgmtCluster {
		cacheOptions.ByObject = agentlessCacheObjects(ref)
	}

	return cacheOptions
}

// agentlessCacheObjects restricts the cache to what concerns the cluster.
//
// In agentless mode each sveltos-agent runs in the management cluster and is
// responsible for exactly one managed cluster. Without this restriction every
// agent's informer cache would hold HealthCheckReport and EventReport objects
// for ALL managed clusters, causing memory to grow O(N) per agent and O(N²)
// in total as the number of managed clusters increases.
func agentlessCacheObjects(ref ClusterRef) map[client.Object]cache.ByObject {
	clusterTypeLabel := strings.ToLower(string(ref.Type))
	return map[client.Object]cache.ByObject{
		&libsveltosv1beta1.HealthCheckReport{}: {
			Namespaces: map[string]cache.Config{
				ref.Namespace: {
					LabelSelector: labels.SelectorFromSet(labels.Set{
						libsveltosv1beta1.HealthCheckReportClusterNameLabel: ref.Name,
						libsveltosv1beta1.HealthCheckReportClusterTypeLabel: clusterTypeLabel,
					}),
				},
			},
		},
		&libsveltosv1beta1.EventReport{}: {
			Namespaces: map[string]cache.Config{
				ref.Namespace: {
					LabelSelector: labels.SelectorFromSet(labels.Set{
						libsveltosv1beta1.EventReportClusterNameLabel: ref.Name,
						libsveltosv1beta1.EventReportClusterTypeLabel: clusterTypeLabel,
					}),
				},
			},
		},
		// Restrict the ConfigMap cache to clusterNamespace and, within it, to the
		// single policy ConfigMap that lists the EventSource/HealthCheck/Reloader
		// instances this agent should process (EventSource/HealthCheck/Reloader
		// controllers all watch it via SourceConfigMapPredicate/ConfigMapPredicates).
		// Without the FieldSelector, every ConfigMap in clusterNamespace would be
		// cached in full - e.g. Helm-values or raw-YAML ConfigMaps deployed to that
		// namespace via policyRefs - even though nothing here ever reads them back.
		//
		// The per-cluster version-tracking ConfigMap also lives in clusterNamespace
		// under a different name, so it is intentionally excluded from this cache:
		// storeVersionForCompatibilityChecks reads/writes it through a separate
		// uncached client (manager.versionCheckClient) instead.
		&corev1.ConfigMap{}: {
			Namespaces: map[string]cache.Config{
				ref.Namespace: {
					FieldSelector: fields.OneTermEqualSelector("metadata.name",
						mgmtagent.GetConfigMapName(ref.Name, ref.Type)),
				},
			},
		},
	}
}

func initFlags(fs *pflag.FlagSet) {
	fs.StringVar(&diagnosticsAddress, "diagnostics-address", ":8443",
		"The address the diagnostics endpoint binds to. Per default metrics are served via https and with"+
			"authentication/authorization. To serve via http and without authentication/authorization set --insecure-diagnostics."+
			"If --insecure-diagnostics is not set the diagnostics endpoint also serves pprof endpoints and an endpoint to change the log level.")

	// Add the NATS watcher option
	fs.BoolVar(&enableNatsWatcher, "enable-nats-watcher", false,
		"Enable NATS configuration watcher to listen for cloud events. Disabled by default.")

	fs.BoolVar(&insecureDiagnostics, "insecure-diagnostics", false,
		"Enable insecure diagnostics serving. For more details see the description of --diagnostics-address.")

	fs.BoolVar(&discardManagedFields, "discard-managed-fields", false,
		"Remove managedFields and large annotations from cached objects to reduce memory usage")

	initClusterFlags()

	initClientFlags(fs)

	pflag.CommandLine.SetNormalizeFunc(cliflag.WordSepNormalizeFunc)
	pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
	pflag.Parse()
}

// initClusterFlags registers the flags describing the cluster the agent works for and how it runs.
func initClusterFlags() {
	flag.StringVar(
		&runMode,
		"run-mode",
		noReports,
		"indicates whether reports will be sent to management cluster or just created locally",
	)

	flag.StringVar(
		&deployedCluster,
		"current-cluster",
		managedCluster,
		"Indicate whether sveltos-agent was deployed in the managed or the management cluster. "+
			"Possible options are managed-cluster or management-cluster.",
	)

	flag.StringVar(
		&clusterNamespace,
		"cluster-namespace",
		"",
		"cluster namespace",
	)

	flag.StringVar(
		&clusterName,
		"cluster-name",
		"",
		"cluster name",
	)

	flag.StringVar(
		&clusterType,
		"cluster-type",
		"",
		"cluster type",
	)

	flag.StringVar(&watchNamespaces, "watch-namespaces", "",
		"Comma-separated list of namespaces to restrict watching namespaced resources to "+
			"(a Sveltos Enterprise feature: requires a Sveltos Enterprise build and a valid license, "+
			"ignored otherwise). Cluster-scoped "+
			"resources are unaffected: they have no namespace for this to apply to, and are "+
			"watched or not purely based on the granted RBAC. Empty (the default) watches "+
			"everything, cluster-wide.")

	flag.StringVar(&groupConfigMap, "group-config-map", "",
		"Agentless mode only. Name of the ConfigMap, in the namespace sveltos-agent runs in, listing the clusters "+
			"this sveltos-agent serves. When set, --cluster-name, --cluster-type and --watch-namespaces are not used: "+
			"each cluster listed has its own. --cluster-namespace is the namespace all of them belong to. "+
			"A Sveltos Enterprise feature: requires a Sveltos Enterprise build and a valid license granting "+
			"AgentGrouping.")

	flag.StringVar(
		&version,
		"version",
		"",
		"indicates sveltos-agent version",
	)
}

// initClientFlags registers the flags controlling health endpoint, API server limits, Lua, sync and evaluation.
func initClientFlags(fs *pflag.FlagSet) {
	fs.StringVar(&healthAddr, "health-addr", ":9440",
		"The address the health endpoint binds to.")

	const defautlRestConfigQPS = 40
	fs.Float32Var(&restConfigQPS, "kube-api-qps", defautlRestConfigQPS,
		fmt.Sprintf("Maximum queries per second from the controller client to the Kubernetes API server. Defaults to %d",
			defautlRestConfigQPS))

	const defaultRestConfigBurst = 120
	fs.IntVar(&restConfigBurst, "kube-api-burst", defaultRestConfigBurst,
		fmt.Sprintf("Maximum number of queries that should be allowed in one burst from the controller client to the Kubernetes API server. Default %d",
			defaultRestConfigBurst))

	const defaultManagedClusterRestConfigQPS = 20
	fs.Float32Var(&managedClusterQPS, "managed-cluster-kube-api-qps", defaultManagedClusterRestConfigQPS,
		fmt.Sprintf("Maximum queries per second from the controller client to the Kubernetes API server of the managed cluster, "+
			"when running in the management cluster. Defaults to %d", defaultManagedClusterRestConfigQPS))

	const defaultManagedClusterRestConfigBurst = 60
	fs.IntVar(&managedClusterBurst, "managed-cluster-kube-api-burst", defaultManagedClusterRestConfigBurst,
		fmt.Sprintf("Maximum number of queries that should be allowed in one burst from the controller client to the "+
			"Kubernetes API server of the managed cluster, when running in the management cluster. Default %d",
			defaultManagedClusterRestConfigBurst))

	fs.IntVar(&luaCallStackSize, "lua-call-stack-size", lua.CallStackSize, "Call stack size. This defaults to lua.CallStackSize")

	fs.IntVar(&luaRegistrySize, "lua-registry-size", lua.RegistrySize, "Call stack size. This defaults to lua.RegistrySize")

	const defaultWebhookPort = 9443
	fs.IntVar(&webhookPort, "webhook-port", defaultWebhookPort,
		"Webhook Server port")

	const defaultSyncPeriod = 10
	fs.DurationVar(&syncPeriod, "sync-period", defaultSyncPeriod*time.Minute,
		fmt.Sprintf("The minimum interval at which watched resources are reconciled (e.g. 15m). Default: %d minutes",
			defaultSyncPeriod))

	const defaultEvaluationInterval = 3
	fs.IntVar(&evaluationInterval, "evaluation-interval", defaultEvaluationInterval,
		fmt.Sprintf("The minimum interval at which watched classifier, healthCheck and EventSources are evaluated. Default: %d second",
			defaultEvaluationInterval))
}

func setupChecks(mgr ctrl.Manager) {
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}
}

// controllersParams contains what is needed to start the controllers serving a cluster
type controllersParams struct {
	sveltosNamespace string
	ref              ClusterRef
	isInMgmtCluster  bool
	sendReports      controllers.Mode
	// evaluator is the manager the controllers queue policies on. When nil, the process-wide manager is
	// used (sveltos-agent serves one cluster only).
	evaluator evaluation.Evaluator
}

func startClassifierReconciler(ctx context.Context, mgr manager.Manager, p *controllersParams) error {
	isPresent, err := isCRDPresentWithRetry(ctx, mgr.GetAPIReader(), "classifiers.lib.projectsveltos.io")
	if err != nil || !isPresent {
		return err
	}

	setupLog.V(logs.LogInfo).Info("start classifier controller", "cluster", p.ref.String())

	// Do not change order. ClassifierReconciler initializes classification manager.
	// NodeReconciler uses classification manager.
	classifierReconciler := &controllers.ClassifierReconciler{
		LocalClient:        mgr.GetClient(),
		IsInMgmtCluster:    p.isInMgmtCluster,
		Scheme:             mgr.GetScheme(),
		RunMode:            p.sendReports,
		Mux:                sync.RWMutex{},
		GVKClassifiers:     make(map[schema.GroupVersionKind]*libsveltosset.Set),
		VersionClassifiers: libsveltosset.Set{},
		SveltosNamespace:   p.sveltosNamespace,
		ClusterNamespace:   p.ref.Namespace,
		ClusterName:        p.ref.Name,
		ClusterType:        p.ref.Type,
		Evaluator:          p.evaluator,
	}
	if err := classifierReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("unable to create Classifier controller: %w", err)
	}

	return nil
}

func startHealthCheckReconciler(ctx context.Context, mgr manager.Manager, p *controllersParams) error {
	isPresent, err := isCRDPresentWithRetry(ctx, mgr.GetAPIReader(), "healthchecks.lib.projectsveltos.io")
	if err != nil || !isPresent {
		return err
	}

	setupLog.V(logs.LogInfo).Info("start healthCheck/healthCheckReport controllers", "cluster", p.ref.String())
	healthCheckReconciler := &controllers.HealthCheckReconciler{
		LocalClient:                   mgr.GetClient(),
		IsInMgmtCluster:               p.isInMgmtCluster,
		Scheme:                        mgr.GetScheme(),
		RunMode:                       p.sendReports,
		Mux:                           sync.RWMutex{},
		GVKHealthChecks:               make(map[schema.GroupVersionKind]*libsveltosset.Set),
		SveltosNamespace:              p.sveltosNamespace,
		ClusterNamespace:              p.ref.Namespace,
		ClusterName:                   p.ref.Name,
		ClusterType:                   p.ref.Type,
		Evaluator:                     p.evaluator,
		Logger:                        ctrl.Log.WithName("healthcheckreconciler"),
		ManagementClusterHealthChecks: make(map[string]bool),
	}
	if err := healthCheckReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("unable to create HealthCheck controller: %w", err)
	}

	healthCheckReportReconciler := &controllers.HealthCheckReportReconciler{
		LocalClient: mgr.GetClient(),
		Scheme:      mgr.GetScheme(),
	}
	if err := healthCheckReportReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("unable to create HealthCheckReport controller: %w", err)
	}

	return nil
}

func startEventSourceReconciler(ctx context.Context, mgr manager.Manager, p *controllersParams) error {
	isPresent, err := isCRDPresentWithRetry(ctx, mgr.GetAPIReader(), "eventsources.lib.projectsveltos.io")
	if err != nil || !isPresent {
		return err
	}

	setupLog.V(logs.LogInfo).Info("start eventSource/eventReport controllers", "cluster", p.ref.String())
	eventSourceReconciler := &controllers.EventSourceReconciler{
		LocalClient:                   mgr.GetClient(),
		IsInMgmtCluster:               p.isInMgmtCluster,
		Scheme:                        mgr.GetScheme(),
		RunMode:                       p.sendReports,
		Mux:                           sync.RWMutex{},
		GVKEventSources:               make(map[schema.GroupVersionKind]*libsveltosset.Set),
		SveltosNamespace:              p.sveltosNamespace,
		ClusterNamespace:              p.ref.Namespace,
		ClusterName:                   p.ref.Name,
		ClusterType:                   p.ref.Type,
		Evaluator:                     p.evaluator,
		Logger:                        ctrl.Log.WithName("eventsourcereconciler"),
		ManagementClusterEventSources: map[string]bool{},
	}
	if err := eventSourceReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("unable to create EventSource controller: %w", err)
	}

	eventReportReconciler := &controllers.EventReportReconciler{
		LocalClient: mgr.GetClient(),
		Scheme:      mgr.GetScheme(),
	}
	if err := eventReportReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("unable to create EventReport controller: %w", err)
	}

	return nil
}

func startReloaderReconciler(ctx context.Context, mgr manager.Manager, p *controllersParams) error {
	isPresent, err := isCRDPresentWithRetry(ctx, mgr.GetAPIReader(), "reloaders.lib.projectsveltos.io")
	if err != nil || !isPresent {
		return err
	}

	setupLog.V(logs.LogInfo).Info("start reloader controllers", "cluster", p.ref.String())
	reloaderReconciler := &controllers.ReloaderReconciler{
		LocalClient:                mgr.GetClient(),
		IsInMgmtCluster:            p.isInMgmtCluster,
		Scheme:                     mgr.GetScheme(),
		RunMode:                    p.sendReports,
		Mux:                        sync.RWMutex{},
		GVKReloaders:               make(map[schema.GroupVersionKind]*libsveltosset.Set),
		SveltosNamespace:           p.sveltosNamespace,
		ClusterNamespace:           p.ref.Namespace,
		ClusterName:                p.ref.Name,
		ClusterType:                p.ref.Type,
		Evaluator:                  p.evaluator,
		Logger:                     ctrl.Log.WithName("reloaderreconciler"),
		ManagementClusterReloaders: make(map[string]bool),
	}
	if err := reloaderReconciler.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("unable to create Reloader controller: %w", err)
	}

	return nil
}

// startControllers starts the controllers whose CRD is present. It waits for the CRDs, so it returns
// when they are started, or with an error when one cannot be, or when ctx is done.
func startControllers(ctx context.Context, mgr manager.Manager, p *controllersParams) error {
	// wait for debugging configuration CRD so we know we are ready to check for other CRDs
	// This must always exist. So isCRDPresent is not used, rather we keep trying till we
	// successfully get it
	for {
		isPresent, err := isCRDPresent(ctx, mgr.GetAPIReader(), "debuggingconfigurations.lib.projectsveltos.io")
		if err == nil && isPresent {
			break
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	setupLog.V(logs.LogInfo).Info("verified debuggingconfigurations", "cluster", p.ref.String())

	if err := startClassifierReconciler(ctx, mgr, p); err != nil {
		return err
	}

	if err := startHealthCheckReconciler(ctx, mgr, p); err != nil {
		return err
	}

	if err := startEventSourceReconciler(ctx, mgr, p); err != nil {
		return err
	}

	return startReloaderReconciler(ctx, mgr, p)
}

// fetchManagedClusterRestConfig returns the rest config to access the managed cluster, built from the
// kubeconfig stored in the management cluster. cfg points to the management cluster.
func fetchManagedClusterRestConfig(ctx context.Context, cfg *rest.Config, ref ClusterRef,
	logger logr.Logger) (*rest.Config, error) {

	logger = logger.WithValues("cluster", ref.String())
	logger.V(logs.LogInfo).Info("get secret with kubeconfig")

	// When running in the management cluster, sveltos-agent will need
	// to access Secret and Cluster/SveltosCluster (to verify existence)
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		return nil, err
	}
	if err := clusterv1.AddToScheme(s); err != nil {
		return nil, err
	}
	if err := libsveltosv1beta1.AddToScheme(s); err != nil {
		return nil, err
	}

	c, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get management cluster client")
		return nil, err
	}

	// In this mode, sveltos-agent is running in the management cluster.
	// It access the managed cluster from here.
	currentCfg, err := clusterproxy.GetKubernetesRestConfig(ctx, c, ref.Namespace, ref.Name, "", "", ref.Type,
		textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))))
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to get secret")
		return nil, err
	}

	return currentCfg, nil
}

// isCRDPresentWithRetry returns whether the CRD is installed. Failures to find out are retried every
// second, until ctx is done.
//
// The CRD is read with c, which must not be the client of a manager: that one reads through the cache of
// the manager, and the first Get of a CustomResourceDefinition would start an informer holding every CRD
// of the cluster, with its OpenAPI schema. In a process serving many clusters this is done once per cluster.
func isCRDPresentWithRetry(ctx context.Context, c client.Reader, crdName string) (bool, error) {
	for {
		isPresent, err := isCRDPresent(ctx, c, crdName)
		if err == nil {
			return isPresent, nil
		}

		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func isCRDPresent(ctx context.Context, c client.Reader, crdName string) (bool, error) {
	crd := &apiextensionsv1.CustomResourceDefinition{}

	err := c.Get(ctx, types.NamespacedName{Name: crdName}, crd)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	return true, nil
}

// getDiagnosticsOptions returns metrics options which can be used to configure a Manager.
func getDiagnosticsOptions() metricsserver.Options {
	// If "--insecure-diagnostics" is set, serve metrics via http
	// and without authentication/authorization.
	if insecureDiagnostics {
		return metricsserver.Options{
			BindAddress:   diagnosticsAddress,
			SecureServing: false,
		}
	}

	// If "--insecure-diagnostics" is not set, serve metrics via https
	// and with authentication/authorization. As the endpoint is protected,
	// we also serve pprof endpoints and an endpoint to change the log level.
	return metricsserver.Options{
		BindAddress:   diagnosticsAddress,
		SecureServing: false,
		//FilterProvider: filters.WithAuthenticationAndAuthorization,
		ExtraHandlers: map[string]http.Handler{
			// Add pprof handler.
			"/debug/pprof/":        http.HandlerFunc(pprof.Index),
			"/debug/pprof/cmdline": http.HandlerFunc(pprof.Cmdline),
			"/debug/pprof/profile": http.HandlerFunc(pprof.Profile),
			"/debug/pprof/symbol":  http.HandlerFunc(pprof.Symbol),
			"/debug/pprof/trace":   http.HandlerFunc(pprof.Trace),
			"/debug/pprof/heap":    pprof.Handler("heap"),
		},
	}
}

func restartIfNeeded(ctx context.Context, cancel context.CancelFunc, restConfig *rest.Config, logger logr.Logger) {
	logger.V(logs.LogInfo).Info("start watcher on unauthorized errors")
	for {
		const interval = 10 * time.Second
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
		_, err := k8s_utils.GetKubernetesVersion(ctx, restConfig, logger)
		if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
			logger.V(logs.LogInfo).Error(err, "IsUnauthorized/IsForbidden. Cancel context")
			cancel()
			break
		}
	}
}

func registerForLogSettings(ctx context.Context, logger logr.Logger) {
	restConfig := ctrl.GetConfigOrDie()
	logs.RegisterForLogSettings(ctx,
		libsveltosv1beta1.ComponentSveltosAgent, logger,
		restConfig)
}

func reduceMemoryFootprint(obj interface{}) (interface{}, error) {
	// Fast Path for specific types to avoid reflection (meta.Accessor)
	switch v := obj.(type) {
	case *libsveltosv1beta1.HealthCheckReport:
		if v.ManagedFields != nil {
			v.ManagedFields = nil
		}
		// Clear Spec fields only if they aren't already empty
		if len(v.Spec.ResourceStatuses) > 0 {
			v.Spec = libsveltosv1beta1.HealthCheckReportSpec{}
		}
		cleanAnnotations(v)
		return v, nil

	case *libsveltosv1beta1.EventReport:
		if v.ManagedFields != nil {
			v.ManagedFields = nil
		}
		if len(v.Spec.MatchingResources) > 0 {
			v.Spec = libsveltosv1beta1.EventReportSpec{}
		}
		cleanAnnotations(v)
		return v, nil
	}

	if discardManagedFields {
		accessor, err := meta.Accessor(obj)
		if err != nil {
			return obj, nil
		}

		if accessor.GetManagedFields() != nil {
			accessor.SetManagedFields(nil)
		}

		cleanAnnotations(accessor)
	}
	return obj, nil
}

// cleanAnnotations handles the map safely. Note that deleting from a map
// doesn't free the map's capacity, but setting to nil does.
func cleanAnnotations(accessor metav1.Object) {
	ann := accessor.GetAnnotations()
	if len(ann) == 0 {
		return
	}

	// Instead of just deleting, let's rebuild if necessary to shrink capacity
	newAnn := make(map[string]string)
	changed := false

	for k, v := range ann {
		if k == "kubectl.kubernetes.io/last-applied-configuration" ||
			k == "deployment.kubernetes.io/revision" {

			changed = true
			continue
		}
		newAnn[k] = v
	}

	if changed {
		if len(newAnn) == 0 {
			accessor.SetAnnotations(nil)
		} else {
			accessor.SetAnnotations(newAnn)
		}
	}
}
