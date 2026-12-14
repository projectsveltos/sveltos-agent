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

// WatchScope decides which namespaces sveltos-agent watches. By default (a nil scope, or
// clusterWideScope) nothing is restricted and every namespace is watched.
//
// A WatchScope can be provided by whoever embeds sveltos-agent (see the app package) to restrict
// the watches and lists of namespaced resources to a set of namespaces. Cluster-scoped resources
// have no namespace for such a restriction to apply to: they are never filtered by the scope.
type WatchScope interface {
	// Active reports whether the restriction is in effect right now. It can change over time.
	// While it is false, every namespace is watched.
	Active() bool

	// Includes reports whether namespace is one of the namespaces to watch. Only consulted
	// while the scope is active.
	Includes(namespace string) bool

	// Namespaces returns the namespaces to watch. Only consulted while the scope is active.
	Namespaces() []string
}

// clusterWideScope is the default scope: no restriction, every namespace is watched.
type clusterWideScope struct{}

func (clusterWideScope) Active() bool { return false }

func (clusterWideScope) Includes(_ string) bool { return true }

func (clusterWideScope) Namespaces() []string { return nil }

// getWatchScope returns scope, or the default scope (no restriction) when scope is nil.
func getWatchScope(scope WatchScope) WatchScope {
	if scope == nil {
		return clusterWideScope{}
	}

	return scope
}
