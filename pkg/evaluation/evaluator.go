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

// Evaluator is what the controllers need from the manager of a cluster: queue policies for
// evaluation and register the method to invoke when a watched resource changes.
//
// The controllers of a process serving a single cluster do not have to be given one: they
// use the process-wide manager (see GetManager). A process serving several clusters creates
// one manager per cluster (see NewManager) and gives each its own controllers.
type Evaluator interface {
	ReEvaluateResourceToWatch()

	EvaluateClassifier(classifierName string)
	EvaluateHealthCheck(healthCheckName string)
	EvaluateEventSource(eventSourceName string)
	EvaluateReloader(reloaderName string)
	EvaluateConfigMap(configMapNamespace, configMapName string)
	EvaluateSecret(secretNamespace, secretName string)

	RegisterNatsEventSource(eventSourceName string)
	UnregisterNatsEventSource(eventSourceName string)

	NamespaceScopingActive() bool

	RegisterNodeMethod(react ReactToNotification)
	RegisterClassifierMethod(react ReactToNotification)
	RegisterHealthCheckMethod(react ReactToNotification)
	RegisterEventSourceMethod(react ReactToNotification)
	RegisterReloaderMethod(react ReactToNotification)
}

var (
	_ Evaluator = (*manager)(nil)
)
