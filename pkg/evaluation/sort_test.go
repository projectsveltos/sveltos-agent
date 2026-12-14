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
	"sort"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"

	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

var _ = Describe("Manager: sorting utilities", func() {
	It("sortedCorev1ObjectReference sorts sortedCorev1ObjectReference by kind/namespace/name", func() {
		ref1 := corev1.ObjectReference{
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
			Namespace:  "a" + randomString(),
			Name:       randomString(),
		}

		ref2 := corev1.ObjectReference{
			APIVersion: apiVersionAppsV1,
			Kind:       kindDeployment,
			Namespace:  "b" + randomString(),
			Name:       randomString(),
		}

		ref3 := corev1.ObjectReference{
			APIVersion: apiVersionV1,
			Kind:       kindPod,
			Namespace:  randomString(),
			Name:       randomString(),
		}

		resources := []corev1.ObjectReference{ref2, ref3, ref1}
		sort.Sort(evaluation.SortedCorev1ObjectReference(resources))

		Expect(resources[0]).To(Equal(ref1))
		Expect(resources[1]).To(Equal(ref2))
		Expect(resources[2]).To(Equal(ref3))

		resources = []corev1.ObjectReference{ref3, ref2, ref1}
		sort.Sort(evaluation.SortedCorev1ObjectReference(resources))

		Expect(resources[0]).To(Equal(ref1))
		Expect(resources[1]).To(Equal(ref2))
		Expect(resources[2]).To(Equal(ref3))

		resources = []corev1.ObjectReference{ref1, ref3, ref2}
		sort.Sort(evaluation.SortedCorev1ObjectReference(resources))

		Expect(resources[0]).To(Equal(ref1))
		Expect(resources[1]).To(Equal(ref2))
		Expect(resources[2]).To(Equal(ref3))
	})
})
