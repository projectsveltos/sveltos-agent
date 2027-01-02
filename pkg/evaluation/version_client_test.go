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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2/textlogger"

	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

var _ = Describe("Client used to track the version", func() {
	var config *rest.Config

	BeforeEach(func() {
		// Nothing is contacted: the mapper is given, and it is only asked when a request is made
		config = &rest.Config{Host: "http://127.0.0.1:1"}
	})

	It("uses the REST mapper it is given instead of building one of its own", func() {
		shared := meta.NewDefaultRESTMapper(nil)
		logger := textlogger.NewLogger(textlogger.NewConfig())

		first := evaluation.NewVersionCheckClient(config, shared, nil, logger)
		second := evaluation.NewVersionCheckClient(config, shared, nil, logger)

		Expect(first.RESTMapper()).To(BeIdenticalTo(shared))
		Expect(second.RESTMapper()).To(BeIdenticalTo(shared))
	})

	It("builds its own REST mapper when none is given", func() {
		logger := textlogger.NewLogger(textlogger.NewConfig())

		first := evaluation.NewVersionCheckClient(config, nil, nil, logger)
		second := evaluation.NewVersionCheckClient(config, nil, nil, logger)

		Expect(first.RESTMapper()).ToNot(BeNil())
		Expect(first.RESTMapper()).ToNot(BeIdenticalTo(second.RESTMapper()))
	})
})
