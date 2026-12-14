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

package controllers_test

import (
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2/textlogger"
	"sigs.k8s.io/controller-runtime/pkg/event"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/sveltos-agent/controllers"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

// recordingEvaluator records which ConfigMaps and Secrets were queued for evaluation.
// Any other method of the interface is not expected to be called by the predicates.
type recordingEvaluator struct {
	evaluation.Evaluator

	mu         sync.Mutex
	configMaps []string
	secrets    []string
}

func (r *recordingEvaluator) EvaluateConfigMap(namespace, name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.configMaps = append(r.configMaps, namespace+"/"+name)
}

func (r *recordingEvaluator) EvaluateSecret(namespace, name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.secrets = append(r.secrets, namespace+"/"+name)
}

func (r *recordingEvaluator) evaluatedConfigMaps() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.configMaps...)
}

func (r *recordingEvaluator) evaluatedSecrets() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.secrets...)
}

const (
	dataKey          = "key"
	dataValue        = "value"
	mountedNamespace = "default"
	mountedName      = "mounted"
	mountedKey       = mountedNamespace + "/" + mountedName
)

var _ = Describe("Controllers: predicates scoped to one cluster", func() {
	const (
		clusterNamespace = "tenant-a"
		clusterName      = "cluster-1"
	)

	var logger = textlogger.NewLogger(textlogger.NewConfig())

	newConfigMap := func(namespace, name string, data map[string]string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Data:       data,
		}
	}

	Context("getSourceConfigMapName", func() {
		It("is different for clusters of the same namespace", func() {
			first := controllers.GetSourceConfigMapName(clusterName, libsveltosv1beta1.ClusterTypeSveltos)
			second := controllers.GetSourceConfigMapName("cluster-2", libsveltosv1beta1.ClusterTypeSveltos)
			Expect(first).ToNot(BeEmpty())
			Expect(first).ToNot(Equal(second))
		})

		It("is different for clusters of different types", func() {
			sveltos := controllers.GetSourceConfigMapName(clusterName, libsveltosv1beta1.ClusterTypeSveltos)
			capi := controllers.GetSourceConfigMapName(clusterName, libsveltosv1beta1.ClusterTypeCapi)
			Expect(sveltos).ToNot(Equal(capi))
		})
	})

	Context("SourceConfigMapPredicate", func() {
		var configMapName string

		BeforeEach(func() {
			configMapName = controllers.GetSourceConfigMapName(clusterName, libsveltosv1beta1.ClusterTypeSveltos)
		})

		It("accepts the ConfigMap of its own cluster", func() {
			p := controllers.SourceConfigMapPredicate(logger, clusterNamespace, configMapName)
			own := newConfigMap(clusterNamespace, configMapName, nil)

			Expect(p.Create(event.CreateEvent{Object: own})).To(BeTrue())
			Expect(p.Update(event.UpdateEvent{ObjectOld: own, ObjectNew: own})).To(BeTrue())
		})

		It("ignores the ConfigMap of another cluster", func() {
			p := controllers.SourceConfigMapPredicate(logger, clusterNamespace, configMapName)

			otherName := controllers.GetSourceConfigMapName("cluster-2", libsveltosv1beta1.ClusterTypeSveltos)
			other := newConfigMap(clusterNamespace, otherName, nil)
			Expect(p.Create(event.CreateEvent{Object: other})).To(BeFalse())
			Expect(p.Update(event.UpdateEvent{ObjectOld: other, ObjectNew: other})).To(BeFalse())
		})

		It("ignores a ConfigMap with the same name in another namespace", func() {
			p := controllers.SourceConfigMapPredicate(logger, clusterNamespace, configMapName)

			other := newConfigMap("tenant-b", configMapName, nil)
			Expect(p.Create(event.CreateEvent{Object: other})).To(BeFalse())
			Expect(p.Update(event.UpdateEvent{ObjectOld: other, ObjectNew: other})).To(BeFalse())
		})

		It("two predicates in one process do not share the cluster they serve", func() {
			secondName := controllers.GetSourceConfigMapName("cluster-2", libsveltosv1beta1.ClusterTypeSveltos)
			first := controllers.SourceConfigMapPredicate(logger, clusterNamespace, configMapName)
			second := controllers.SourceConfigMapPredicate(logger, clusterNamespace, secondName)

			firstConfigMap := newConfigMap(clusterNamespace, configMapName, nil)
			secondConfigMap := newConfigMap(clusterNamespace, secondName, nil)

			Expect(first.Create(event.CreateEvent{Object: firstConfigMap})).To(BeTrue())
			Expect(first.Create(event.CreateEvent{Object: secondConfigMap})).To(BeFalse())
			Expect(second.Create(event.CreateEvent{Object: firstConfigMap})).To(BeFalse())
			Expect(second.Create(event.CreateEvent{Object: secondConfigMap})).To(BeTrue())
		})

		It("never reacts to deletions or generic events", func() {
			p := controllers.SourceConfigMapPredicate(logger, clusterNamespace, configMapName)
			own := newConfigMap(clusterNamespace, configMapName, nil)

			Expect(p.Delete(event.DeleteEvent{Object: own})).To(BeFalse())
			Expect(p.Generic(event.GenericEvent{Object: own})).To(BeFalse())
		})
	})

	Context("ConfigMapPredicates", func() {
		var configMapName string

		BeforeEach(func() {
			configMapName = controllers.GetSourceConfigMapName(clusterName, libsveltosv1beta1.ClusterTypeSveltos)
		})

		It("queues the evaluation of a changed ConfigMap on the evaluator it was given", func() {
			evaluator := &recordingEvaluator{}
			p := controllers.ConfigMapPredicates(logger, evaluator, clusterNamespace, configMapName)

			oldConfigMap := newConfigMap(mountedNamespace, mountedName, map[string]string{dataKey: "old"})
			updated := newConfigMap(mountedNamespace, mountedName, map[string]string{dataKey: "new"})

			// The ConfigMap is not queued for reconciliation: it is only evaluated
			Expect(p.Update(event.UpdateEvent{ObjectOld: oldConfigMap, ObjectNew: updated})).To(BeFalse())
			Expect(evaluator.evaluatedConfigMaps()).To(Equal([]string{mountedKey}))
		})

		It("does not evaluate a ConfigMap whose content did not change", func() {
			evaluator := &recordingEvaluator{}
			p := controllers.ConfigMapPredicates(logger, evaluator, clusterNamespace, configMapName)

			configMap := newConfigMap(mountedNamespace, mountedName, map[string]string{dataKey: dataValue})
			Expect(p.Update(event.UpdateEvent{ObjectOld: configMap, ObjectNew: configMap.DeepCopy()})).To(BeFalse())
			Expect(evaluator.evaluatedConfigMaps()).To(BeEmpty())
		})

		It("reconciles, without evaluating, the ConfigMap of its own cluster", func() {
			evaluator := &recordingEvaluator{}
			p := controllers.ConfigMapPredicates(logger, evaluator, clusterNamespace, configMapName)

			own := newConfigMap(clusterNamespace, configMapName, map[string]string{dataKey: dataValue})
			changed := newConfigMap(clusterNamespace, configMapName, map[string]string{dataKey: "other"})

			Expect(p.Create(event.CreateEvent{Object: own})).To(BeTrue())
			Expect(p.Update(event.UpdateEvent{ObjectOld: own, ObjectNew: changed})).To(BeTrue())
			Expect(evaluator.evaluatedConfigMaps()).To(BeEmpty())
		})

		It("does not reconcile the ConfigMap of another cluster", func() {
			evaluator := &recordingEvaluator{}
			p := controllers.ConfigMapPredicates(logger, evaluator, clusterNamespace, configMapName)

			otherName := controllers.GetSourceConfigMapName("cluster-2", libsveltosv1beta1.ClusterTypeSveltos)
			other := newConfigMap(clusterNamespace, otherName, nil)
			Expect(p.Create(event.CreateEvent{Object: other})).To(BeFalse())
		})
	})

	Context("SecretPredicates", func() {
		It("queues the evaluation of a changed Secret on the evaluator it was given", func() {
			evaluator := &recordingEvaluator{}
			p := controllers.SecretPredicates(logger, evaluator)

			oldSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: mountedNamespace, Name: mountedName},
				Data:       map[string][]byte{dataKey: []byte("old")},
			}
			updated := oldSecret.DeepCopy()
			updated.Data = map[string][]byte{dataKey: []byte("new")}

			Expect(p.Update(event.UpdateEvent{ObjectOld: oldSecret, ObjectNew: updated})).To(BeFalse())
			Expect(evaluator.evaluatedSecrets()).To(Equal([]string{mountedKey}))
		})

		It("each predicate talks to its own evaluator", func() {
			first := &recordingEvaluator{}
			second := &recordingEvaluator{}
			firstPredicate := controllers.SecretPredicates(logger, first)
			secondPredicate := controllers.SecretPredicates(logger, second)

			oldSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: mountedNamespace, Name: mountedName},
				Data:       map[string][]byte{dataKey: []byte("old")},
			}
			updated := oldSecret.DeepCopy()
			updated.Data = map[string][]byte{dataKey: []byte("new")}

			Expect(firstPredicate.Update(event.UpdateEvent{ObjectOld: oldSecret, ObjectNew: updated})).To(BeFalse())
			Expect(first.evaluatedSecrets()).To(HaveLen(1))
			Expect(second.evaluatedSecrets()).To(BeEmpty())

			Expect(secondPredicate.Update(event.UpdateEvent{ObjectOld: oldSecret, ObjectNew: updated})).To(BeFalse())
			Expect(first.evaluatedSecrets()).To(HaveLen(1))
			Expect(second.evaluatedSecrets()).To(HaveLen(1))
		})
	})

	Context("getEvaluator", func() {
		It("returns the evaluator it is given", func() {
			evaluator := &recordingEvaluator{}
			Expect(controllers.GetEvaluator(evaluator)).To(BeIdenticalTo(evaluator))
		})
	})
})
