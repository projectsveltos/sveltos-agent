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

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/events"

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
