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

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/projectsveltos/sveltos-agent/controllers"
)

var (
	AgentlessCacheObjects = agentlessCacheObjects
	GetWorkerCtrlOptions  = getWorkerCtrlOptions
)

// GetGroupRunner returns the GroupRunner Run would use.
func GetGroupRunner() GroupRunner {
	return groupRunner
}

// GetWatchScopeFactory returns the WatchScopeFactory Run would use.
func GetWatchScopeFactory() WatchScopeFactory {
	return watchScopeFactory
}

// NewEventRecorder is newEventRecorder.
func NewEventRecorder(ctx context.Context, clientset kubernetes.Interface, scheme *runtime.Scheme,
) (events.EventRecorder, error) {

	return newEventRecorder(ctx, clientset, scheme)
}

// GetReportMode is getReportMode, for the given --run-mode.
func GetReportMode(mode string) (controllers.Mode, bool) {
	original := runMode
	defer func() { runMode = original }()

	runMode = mode
	return getReportMode()
}

// NoReports is the --run-mode value asking not to send reports.
const NoReports = noReports

// IsCRDPresent is isCRDPresent.
func IsCRDPresent(ctx context.Context, c client.Reader, crdName string) (bool, error) {
	return isCRDPresent(ctx, c, crdName)
}

// NewSharedMapperProvider returns the method handing out the shared REST mapper, built with
// newMapper instead of the real one.
func NewSharedMapperProvider(
	newMapper func(*rest.Config, *http.Client) (meta.RESTMapper, error),
) func(*rest.Config, *http.Client) (meta.RESTMapper, error) {

	provider := &sharedMapperProvider{newMapper: newMapper}
	return provider.get
}

// GetWorkerMapperProvider returns the MapperProvider the manager of a worker is created with.
func GetWorkerMapperProvider() func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
	return getWorkerCtrlOptions(runtime.NewScheme(), ClusterRef{}).MapperProvider
}

// ResetSharedMapper forgets the shared REST mapper, so that the next worker creates it again.
func ResetSharedMapper() {
	mgmtMapperProvider.mu.Lock()
	defer mgmtMapperProvider.mu.Unlock()
	mgmtMapperProvider.mapper = nil
}

// WorkerMgmtConfig is workerMgmtConfig.
func WorkerMgmtConfig(mgmtConfig *rest.Config) *rest.Config {
	return workerMgmtConfig(mgmtConfig)
}
