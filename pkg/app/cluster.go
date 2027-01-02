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
	"net/http"
	"sync"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	"github.com/projectsveltos/sveltos-agent/controllers"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

// ServeCluster serves one managed cluster, from the management cluster sveltos-agent runs in
// (agentless mode), until ctx is canceled, the token to access the managed cluster expires, a
// CustomResourceDefinition a policy is waiting for gets installed, or something fails. It
// builds a manager of its own (a cache scoped to the cluster, its own controllers and evaluation
// manager), with metrics, probes and webhook switched off: those are served once by the process.
//
// mgmtConfig points to the management cluster. watchScope restricts the namespaces watched, nil
// watches everything.
func ServeCluster(ctx context.Context, mgmtConfig *rest.Config, scheme *runtime.Scheme, sveltosNamespace string,
	ref ClusterRef, watchScope evaluation.WatchScope) error {

	logger := ctrl.Log.WithName("worker").WithValues("cluster", ref.String())

	// The context ends either because the caller stops serving the cluster or because it needs to start
	// again (the token to access the managed cluster expired, ...): in the latter, everything is
	// rebuilt, with a new token.
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	mgmtConfig = workerMgmtConfig(mgmtConfig)

	remoteRestConfig, err := fetchManagedClusterRestConfig(workerCtx, mgmtConfig, ref, logger)
	if err != nil {
		return err
	}

	remoteClient, err := client.New(remoteRestConfig, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}

	mgr, err := ctrl.NewManager(mgmtConfig, getWorkerCtrlOptions(scheme, ref))
	if err != nil {
		return err
	}

	sendReports, doSendReports := getReportMode()

	// Events are about resources of the managed cluster, so they are written there. The recorder
	// stops with the worker.
	eventRecorder, err := newRemoteEventRecorder(workerCtx, remoteRestConfig, scheme)
	if err != nil {
		return err
	}

	// Each cluster has its own evaluation manager. A CustomResourceDefinition a policy was waiting for
	// being installed restarts this worker only.
	evaluator := evaluation.NewManager(workerCtx, logger, &evaluation.ManagerParams{
		LocalConfig:          mgr.GetConfig(),
		LocalRESTMapper:      mgr.GetRESTMapper(),
		RemoteConfig:         remoteRestConfig,
		LocalClient:          mgr.GetClient(),
		RemoteClient:         remoteClient,
		SveltosNamespace:     sveltosNamespace,
		ClusterNamespace:     ref.Namespace,
		ClusterName:          ref.Name,
		ClusterType:          ref.Type,
		Version:              version,
		IntervalInSecond:     int64(evaluationInterval),
		IsInMgmtCluster:      true,
		SendReport:           doSendReports,
		DiscardManagedFields: discardManagedFields,
		EnableNatsWatcher:    enableNatsWatcher,
		EventRecorder:        eventRecorder,
		WatchScope:           watchScope,
		LuaCallStackSize:     luaCallStackSize,
		LuaRegistrySize:      luaRegistrySize,
		RestartFunc:          cancel,
	})

	params := &controllersParams{
		sveltosNamespace: sveltosNamespace,
		ref:              ref,
		isInMgmtCluster:  true,
		sendReports:      sendReports,
		evaluator:        evaluator,
	}

	go restartIfNeeded(workerCtx, cancel, remoteRestConfig, logger.WithName("restarter"))
	go controllers.StartVersionPoller(workerCtx, remoteRestConfig, mgr.GetClient(), evaluator, logger)
	go func() {
		if err := startControllers(workerCtx, mgr, params); err != nil && workerCtx.Err() == nil {
			logger.V(logs.LogInfo).Error(err, "failed to start controllers")
			cancel()
		}
	}()

	return mgr.Start(workerCtx)
}

// workerMgmtConfig returns the configuration the manager of a worker uses to reach the management cluster.
//
// Compression is switched off: the management cluster is where sveltos-agent runs, so there is little to
// gain, and every open watch holds a gzip decompressor (about 40 KB). A worker has about ten watches, and a
// process serves many workers.
func workerMgmtConfig(mgmtConfig *rest.Config) *rest.Config {
	workerConfig := rest.CopyConfig(mgmtConfig)
	workerConfig.DisableCompression = true
	return workerConfig
}

// sharedMapperProvider creates the REST mapper of the management cluster once and hands the same
// one to every caller. Each worker has a manager, and every manager talks to the same management
// cluster: without this each manager builds and keeps its own copy of the same discovery data.
type sharedMapperProvider struct {
	newMapper func(*rest.Config, *http.Client) (meta.RESTMapper, error)

	mu     sync.Mutex
	mapper meta.RESTMapper
}

// get returns the shared mapper, creating it on the first call. A failure is not remembered: the
// next call tries again. The mapper uses an HTTP client of its own, so it does not depend on the
// lifetime of the manager that asked for it first (a worker is started again when its token expires).
func (p *sharedMapperProvider) get(restConfig *rest.Config, _ *http.Client) (meta.RESTMapper, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.mapper != nil {
		return p.mapper, nil
	}

	httpClient, err := rest.HTTPClientFor(restConfig)
	if err != nil {
		return nil, err
	}

	mapper, err := p.newMapper(restConfig, httpClient)
	if err != nil {
		return nil, err
	}

	p.mapper = mapper
	return mapper, nil
}

// mgmtMapperProvider is used by the manager of every worker: all of them serve clusters from the
// same management cluster.
var (
	mgmtMapperProvider = &sharedMapperProvider{newMapper: apiutil.NewDynamicRESTMapper}
)

// getWorkerCtrlOptions returns the options of the manager of one cluster of a group: a cache
// scoped to that cluster, and no metrics, probes or webhook (served once by the process). The REST
// mapper of the management cluster is shared by all workers.
func getWorkerCtrlOptions(s *runtime.Scheme, ref ClusterRef) ctrl.Options {
	return ctrl.Options{
		Scheme:                 s,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		MapperProvider:         mgmtMapperProvider.get,
		Cache:                  getCacheOptions(true, ref),
		Controller: config.Controller{
			// All workers register controllers with the same names, and a worker is started
			// again when the token expires
			SkipNameValidation: ptr.To(true),
		},
	}
}
