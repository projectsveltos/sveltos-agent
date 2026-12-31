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

package evaluation_test

import (
	"context"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/klog/v2/textlogger"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/crd"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

const (
	widgetKind   = "Widget"
	exampleGroup = "example.io"
)

// A sveltos-agent serving several clusters (--group-config-map) has one manager per cluster in the
// same process. What is tracked for a cluster must never leak into another one.
var _ = Describe("Manager: one manager per cluster", func() {
	var managerCtx context.Context
	var cancel context.CancelFunc

	BeforeEach(func() {
		evaluation.Reset()
		managerCtx, cancel = context.WithCancel(context.Background())
	})

	AfterEach(func() {
		cancel()
	})

	newManager := func(clusterName string, restart func()) evaluation.Evaluator {
		logger := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))
		return evaluation.NewManager(managerCtx, logger, &evaluation.ManagerParams{
			LocalConfig:      testEnv.Config,
			RemoteConfig:     testEnv.Config,
			LocalClient:      testEnv.Client,
			RemoteClient:     testEnv.Client,
			SveltosNamespace: sveltosNamespace,
			ClusterNamespace: randomString(),
			ClusterName:      clusterName,
			ClusterType:      libsveltosv1beta1.ClusterTypeSveltos,
			IntervalInSecond: 1,
			IsInMgmtCluster:  true,
			RestartFunc:      restart,
		})
	}

	It("NewManager does not set the process-wide manager", func() {
		newManager(randomString(), func() {})

		Expect(evaluation.GetManager()).To(BeNil())
	})

	It("each manager has its own reloader maps and Lua pools", func() {
		first := newManager(randomString(), func() {})
		second := newManager(randomString(), func() {})

		reloaderRef := corev1.ObjectReference{Kind: libsveltosv1beta1.ReloaderKind, Name: randomString()}
		evaluation.ReloaderMapOf(first)[reloaderRef] = &libsveltosset.Set{}
		evaluation.ResourceMapOf(first)[reloaderRef] = &libsveltosset.Set{}

		Expect(evaluation.ReloaderMapOf(first)).To(HaveKey(reloaderRef))
		Expect(evaluation.ReloaderMapOf(second)).ToNot(HaveKey(reloaderRef))
		Expect(evaluation.ResourceMapOf(second)).ToNot(HaveKey(reloaderRef))

		Expect(evaluation.ClassifierLuaPoolOf(first)).ToNot(BeNil())
		Expect(evaluation.ClassifierLuaPoolOf(first)).ToNot(BeIdenticalTo(evaluation.ClassifierLuaPoolOf(second)))
	})

	It("a CustomResourceDefinition a policy was waiting for restarts only the manager waiting for it", func() {
		var firstRestarts, secondRestarts atomic.Int32
		first := newManager(randomString(), func() { firstRestarts.Add(1) })
		second := newManager(randomString(), func() { secondRestarts.Add(1) })

		waitedFor := schema.GroupVersionKind{Group: exampleGroup, Version: apiVersionV1, Kind: widgetKind}
		evaluation.SetUnknownResourcesToWatchOf(first, []schema.GroupVersionKind{waitedFor})

		other := schema.GroupVersionKind{Group: exampleGroup, Version: apiVersionV1, Kind: "Gadget"}
		evaluation.RestartIfNeededOf(first, &other, crd.Add)
		Expect(firstRestarts.Load()).To(BeZero())

		evaluation.RestartIfNeededOf(first, &waitedFor, crd.Modify)
		Expect(firstRestarts.Load()).To(BeZero())

		evaluation.RestartIfNeededOf(second, &waitedFor, crd.Add)
		Expect(secondRestarts.Load()).To(BeZero())

		evaluation.RestartIfNeededOf(first, &waitedFor, crd.Add)
		Expect(firstRestarts.Load()).To(Equal(int32(1)))
		Expect(secondRestarts.Load()).To(BeZero())
	})
})

// fakeResettableMapper is a REST mapper that counts how many times it has been reset.
type fakeResettableMapper struct {
	meta.RESTMapper
	resets atomic.Int32
}

func (f *fakeResettableMapper) Reset() {
	f.resets.Add(1)
}

// A REST mapper caches discovery and does not refresh it by itself once filled. The CustomResourceDefinition
// watcher is what tells the manager the API resources served by the cluster changed.
var _ = Describe("Manager: REST mapper and CustomResourceDefinition changes", func() {
	newManager := func(mapper meta.RESTMapper, factoryStarted bool) *evaluation.Manager {
		return evaluation.NewManagerWithRESTMapper(textlogger.NewLogger(textlogger.NewConfig()), mapper, factoryStarted)
	}

	It("resets the REST mapper when a CustomResourceDefinition is added, modified or deleted", func() {
		mapper := &fakeResettableMapper{}
		m := newManager(mapper, true)

		gvk := schema.GroupVersionKind{Group: exampleGroup, Version: apiVersionV1, Kind: widgetKind}

		evaluation.RestartIfNeededOfManager(m, &gvk, crd.Add)
		Expect(mapper.resets.Load()).To(Equal(int32(1)))

		// Modify is when a new CustomResourceDefinition becomes Established
		evaluation.RestartIfNeededOfManager(m, &gvk, crd.Modify)
		Expect(mapper.resets.Load()).To(Equal(int32(2)))

		evaluation.RestartIfNeededOfManager(m, &gvk, crd.Delete)
		Expect(mapper.resets.Load()).To(Equal(int32(3)))
	})

	It("does not touch the REST mapper before the remote clients are initialized", func() {
		mapper := &fakeResettableMapper{}
		m := newManager(mapper, false)

		gvk := schema.GroupVersionKind{Group: exampleGroup, Version: apiVersionV1, Kind: widgetKind}
		evaluation.RestartIfNeededOfManager(m, &gvk, crd.Add)
		Expect(mapper.resets.Load()).To(BeZero())
	})

	It("does not fail when the REST mapper cannot be reset", func() {
		// A DefaultRESTMapper has no Reset method
		m := newManager(meta.NewDefaultRESTMapper(nil), true)

		gvk := schema.GroupVersionKind{Group: exampleGroup, Version: apiVersionV1, Kind: widgetKind}
		Expect(func() { evaluation.RestartIfNeededOfManager(m, &gvk, crd.Add) }).ToNot(Panic())
	})
})
