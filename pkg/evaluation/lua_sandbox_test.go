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

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2/textlogger"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

const (
	// Scripts come from Sveltos resources, so they must not be able to read files or the
	// environment of the pod. Each script is run through the same code path used for
	// Classifiers, EventSources and HealthChecks.
	readFileScript = `
function evaluate()
  local f = io.open("/etc/hosts", "r")
  return {}
end`

	readEnvScript = `
function evaluate()
  local home = os.getenv("HOME")
  return {}
end`

	// os.time is one of the os functions that stay available
	timeScript = `
function evaluate()
  local now = os.time()
  return {matching = now > 0}
end`
)

var _ = Describe("Lua scripts run in a sandbox", func() {
	BeforeEach(func() {
		evaluation.Reset()

		l := textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1)))
		evaluation.InitializeManagerWithSkip(ctx, l, nil, testEnv, randomString(),
			randomString(), randomString(), libsveltosv1beta1.ClusterTypeCapi, 10)
		Expect(evaluation.GetManager()).ToNot(BeNil())
	})

	It("Classifier script can not call io.open nor os.getenv", func() {
		manager := evaluation.GetManager()
		logger := textlogger.NewLogger(textlogger.NewConfig())

		_, err := evaluation.AggregatedClassification(manager, readFileScript, nil, logger)
		Expect(err).To(HaveOccurred())

		_, err = evaluation.AggregatedClassification(manager, readEnvScript, nil, logger)
		Expect(err).To(HaveOccurred())
	})

	It("Classifier script can still use the time functions of os", func() {
		manager := evaluation.GetManager()
		logger := textlogger.NewLogger(textlogger.NewConfig())

		matching, err := evaluation.AggregatedClassification(manager, timeScript, nil, logger)
		Expect(err).ToNot(HaveOccurred())
		Expect(matching).To(BeTrue())
	})

	It("EventSource script can not call io.open nor os.getenv", func() {
		manager := evaluation.GetManager()
		logger := textlogger.NewLogger(textlogger.NewConfig())

		_, err := evaluation.AggregatedSelection(manager, readFileScript, nil, logger)
		Expect(err).To(HaveOccurred())

		_, err = evaluation.AggregatedSelection(manager, readEnvScript, nil, logger)
		Expect(err).To(HaveOccurred())
	})

	It("HealthCheck script can not call io.open nor os.getenv", func() {
		manager := evaluation.GetManager()
		var resources []*unstructured.Unstructured

		_, err := evaluation.GetResourceHealthStatuses(manager, resources, readFileScript, false, false)
		Expect(err).To(HaveOccurred())

		_, err = evaluation.GetResourceHealthStatuses(manager, resources, readEnvScript, false, false)
		Expect(err).To(HaveOccurred())
	})
})
