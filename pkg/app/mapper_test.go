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
	"errors"
	"net/http"
	"sync"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/rest"

	"github.com/projectsveltos/sveltos-agent/pkg/app"
)

var _ = Describe("REST mapper of the management cluster", func() {
	var config *rest.Config

	BeforeEach(func() {
		// Nothing is contacted: the mapper is created lazily
		config = &rest.Config{Host: "http://127.0.0.1:1"}
	})

	It("is created once and shared by all callers", func() {
		var created atomic.Int32
		provider := app.NewSharedMapperProvider(func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
			created.Add(1)
			return meta.NewDefaultRESTMapper(nil), nil
		})

		first, err := provider(config, nil)
		Expect(err).To(BeNil())
		second, err := provider(config, nil)
		Expect(err).To(BeNil())

		Expect(second).To(BeIdenticalTo(first))
		Expect(created.Load()).To(Equal(int32(1)))
	})

	It("is created once when callers ask at the same time", func() {
		var created atomic.Int32
		provider := app.NewSharedMapperProvider(func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
			created.Add(1)
			return meta.NewDefaultRESTMapper(nil), nil
		})

		const callers = 50
		mappers := make([]meta.RESTMapper, callers)
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(i int) {
				defer GinkgoRecover()
				defer wg.Done()
				m, err := provider(config, nil)
				Expect(err).To(BeNil())
				mappers[i] = m
			}(i)
		}
		wg.Wait()

		Expect(created.Load()).To(Equal(int32(1)))
		for i := 1; i < callers; i++ {
			Expect(mappers[i]).To(BeIdenticalTo(mappers[0]))
		}
	})

	It("does not remember a failure: the next caller tries again", func() {
		var calls atomic.Int32
		provider := app.NewSharedMapperProvider(func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
			if calls.Add(1) == 1 {
				return nil, errors.New("management cluster not reachable")
			}
			return meta.NewDefaultRESTMapper(nil), nil
		})

		_, err := provider(config, nil)
		Expect(err).ToNot(BeNil())

		mapper, err := provider(config, nil)
		Expect(err).To(BeNil())
		Expect(mapper).ToNot(BeNil())
		Expect(calls.Load()).To(Equal(int32(2)))
	})

	It("is used by the manager of every worker", func() {
		app.ResetSharedMapper()
		defer app.ResetSharedMapper()

		// Each worker builds its own options
		first, err := app.GetWorkerMapperProvider()(config, nil)
		Expect(err).To(BeNil())
		second, err := app.GetWorkerMapperProvider()(config, nil)
		Expect(err).To(BeNil())

		Expect(second).To(BeIdenticalTo(first))
	})
})
