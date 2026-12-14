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

package controllers

import (
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/mgmtagent"
)

// getSourceConfigMapName returns the name of the ConfigMap containing the EventSource/HealthCheck/Reloader
// instances the sveltos-agent serving this cluster must process. The ConfigMap is per cluster, and lives in
// the namespace of the cluster.
func getSourceConfigMapName(clusterName string, clusterType libsveltosv1beta1.ClusterType) string {
	return mgmtagent.GetConfigMapName(clusterName, clusterType)
}

// In the management cluster, EventSource, HealthCheck, and Reloader instances reside alongside sveltos-agent.
// Sveltos-agent only handles instances relevant to its specific cluster. Other management cluster components
// maintain a per-cluster ConfigMap containing the list of instances each cluster's sveltos-agent should process.
// The EventSource, HealthCheck, and Reloader controllers monitor these ConfigMaps and react based on their contents.
func SourceConfigMapPredicate(logger logr.Logger, configMapNamespace, configMapName string) predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			newConfigMap := e.ObjectNew.(*corev1.ConfigMap)

			if newConfigMap.Namespace == configMapNamespace &&
				newConfigMap.Name == configMapName {

				return true
			}

			return false
		},
		CreateFunc: func(e event.CreateEvent) bool {
			configMap := e.Object.(*corev1.ConfigMap)
			if configMap.Namespace == configMapNamespace &&
				configMap.Name == configMapName {

				return true
			}
			return false
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return false
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return false
		},
	}
}
