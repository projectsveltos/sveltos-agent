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
	"errors"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

// GroupRunner serves all the clusters listed in the membership ConfigMap (--group-config-map)
// from one sveltos-agent. It runs until ctx is done and returns an error only when it cannot
// serve the clusters at all.
type GroupRunner func(ctx context.Context, scheme *runtime.Scheme, sveltosNamespace string) error

// WatchScopeEnv is what a WatchScopeFactory is given.
type WatchScopeEnv struct {
	// WatchNamespaces is the value of --watch-namespaces, empty when not set.
	WatchNamespaces string

	// IsInMgmtCluster is true when sveltos-agent runs in the management cluster (agentless mode)
	// and serves a cluster other than the one it runs in.
	IsInMgmtCluster bool

	// RestConfig points to the cluster sveltos-agent runs in.
	RestConfig *rest.Config

	Scheme *runtime.Scheme

	// SveltosNamespace is the namespace sveltos-agent runs in.
	SveltosNamespace string

	// Restart stops everything and starts it again with a fresh scope: the manager and all its
	// controllers are rebuilt. Use it when the scope changed in a way resources already tracked
	// cannot follow.
	Restart context.CancelFunc
}

// WatchScopeFactory returns the scope restricting which namespaces sveltos-agent watches, when
// it serves a single cluster. It is called each time the manager is (re)built, before it starts,
// and can block. ctx is canceled when the manager is torn down: anything the scope needs running
// in the background must stop then. A nil scope watches everything.
type WatchScopeFactory func(ctx context.Context, env *WatchScopeEnv) (evaluation.WatchScope, error)

var (
	// ErrGroupingNotAvailable is returned, in this build, when one sveltos-agent is asked to
	// serve several clusters (--group-config-map).
	ErrGroupingNotAvailable = errors.New("serving several clusters from one sveltos-agent " +
		"(--group-config-map) is a premium feature: it requires a Sveltos Enterprise build of " +
		"sveltos-agent and a valid Sveltos Enterprise license granting AgentGrouping")

	groupRunner       GroupRunner       = groupingNotAvailable
	watchScopeFactory WatchScopeFactory = clusterWideScopeFactory
)

// SetGroupRunner replaces what runs when --group-config-map is set. It must be called before
// Run, and is not safe for concurrent use. By default, grouping is not available and Run exits
// with ErrGroupingNotAvailable.
func SetGroupRunner(runner GroupRunner) {
	groupRunner = runner
}

// SetWatchScopeFactory replaces how the watch scope is resolved. It must be called before Run,
// and is not safe for concurrent use. By default --watch-namespaces is ignored and every
// namespace is watched.
func SetWatchScopeFactory(factory WatchScopeFactory) {
	watchScopeFactory = factory
}

func groupingNotAvailable(_ context.Context, _ *runtime.Scheme, _ string) error {
	return ErrGroupingNotAvailable
}

func clusterWideScopeFactory(_ context.Context, env *WatchScopeEnv) (evaluation.WatchScope, error) {
	if env.WatchNamespaces != "" {
		setupLog.Info("--watch-namespaces is a premium feature: it requires a Sveltos Enterprise build of " +
			"sveltos-agent and a valid Sveltos Enterprise license. It is ignored: all namespaces are watched")
	}
	return nil, nil
}

// Settings are the values of the flags a GroupRunner needs.
type Settings struct {
	// ClusterNamespace is the namespace of all the clusters served (--cluster-namespace).
	ClusterNamespace string

	// GroupConfigMap is the name of the membership ConfigMap (--group-config-map).
	GroupConfigMap string

	// RestConfigQPS and RestConfigBurst are the limits for the clients accessing the cluster
	// sveltos-agent runs in (--kube-api-qps, --kube-api-burst).
	RestConfigQPS   float32
	RestConfigBurst int

	// HealthAddr is the address the health endpoint binds to (--health-addr).
	HealthAddr string

	// WebhookPort is the port of the webhook server (--webhook-port).
	WebhookPort int
}

// GetSettings returns the values of the flags a GroupRunner needs. Only valid once Run has
// parsed the flags, so call it from within a GroupRunner.
func GetSettings() Settings {
	return Settings{
		ClusterNamespace: clusterNamespace,
		GroupConfigMap:   groupConfigMap,
		RestConfigQPS:    restConfigQPS,
		RestConfigBurst:  restConfigBurst,
		HealthAddr:       healthAddr,
		WebhookPort:      webhookPort,
	}
}

// DiagnosticsOptions returns the options of the diagnostics (metrics) endpoint, as set by
// --diagnostics-address and --insecure-diagnostics.
func DiagnosticsOptions() metricsserver.Options {
	return getDiagnosticsOptions()
}
