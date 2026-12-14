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

package app_test

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/projectsveltos/sveltos-agent/pkg/app"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

type fakeScope struct{}

func (fakeScope) Active() bool         { return true }
func (fakeScope) Includes(string) bool { return true }
func (fakeScope) Namespaces() []string { return []string{testNamespaceA} }

var _ = Describe("Hooks", func() {
	var originalGroupRunner app.GroupRunner
	var originalScopeFactory app.WatchScopeFactory

	BeforeEach(func() {
		originalGroupRunner = app.GetGroupRunner()
		originalScopeFactory = app.GetWatchScopeFactory()
	})

	AfterEach(func() {
		app.SetGroupRunner(originalGroupRunner)
		app.SetWatchScopeFactory(originalScopeFactory)
	})

	It("by default, serving a group of clusters is not available", func() {
		err := app.GetGroupRunner()(context.TODO(), runtime.NewScheme(), "projectsveltos")
		Expect(err).To(MatchError(app.ErrGroupingNotAvailable))
		Expect(err.Error()).To(ContainSubstring("requires a Sveltos Enterprise build"))
		Expect(err.Error()).To(ContainSubstring("license"))
	})

	It("SetGroupRunner replaces the group runner", func() {
		runnerErr := errors.New("group runner called")
		app.SetGroupRunner(func(_ context.Context, _ *runtime.Scheme, _ string) error {
			return runnerErr
		})

		Expect(app.GetGroupRunner()(context.TODO(), runtime.NewScheme(), "projectsveltos")).To(MatchError(runnerErr))
	})

	It("by default, every namespace is watched, whatever --watch-namespaces says", func() {
		for _, watchNamespaces := range []string{"", testNamespaceA + "," + testNamespaceB} {
			scope, err := app.GetWatchScopeFactory()(context.TODO(),
				&app.WatchScopeEnv{WatchNamespaces: watchNamespaces, IsInMgmtCluster: true})
			Expect(err).To(BeNil())
			Expect(scope).To(BeNil())
		}
	})

	It("SetWatchScopeFactory replaces the watch scope factory", func() {
		app.SetWatchScopeFactory(func(_ context.Context, _ *app.WatchScopeEnv) (evaluation.WatchScope, error) {
			return fakeScope{}, nil
		})

		scope, err := app.GetWatchScopeFactory()(context.TODO(), &app.WatchScopeEnv{})
		Expect(err).To(BeNil())
		Expect(scope.Active()).To(BeTrue())
		Expect(scope.Namespaces()).To(ConsistOf(testNamespaceA))
	})
})
