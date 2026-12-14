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
	"fmt"
	"reflect"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2/textlogger"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/mgmtagent"
	libsveltosset "github.com/projectsveltos/libsveltos/lib/set"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

var _ = Describe("Manager: reloader evaluation", func() {
	var reloader *libsveltosv1beta1.Reloader
	var clusterNamespace string
	var clusterName string
	var clusterType libsveltosv1beta1.ClusterType

	BeforeEach(func() {
		evaluation.Reset()
		clusterNamespace = randomString()
		clusterName = randomString()
		clusterType = libsveltosv1beta1.ClusterTypeCapi
	})

	BeforeEach(func() {
		evaluation.Reset()
	})

	It("getResourceVolumeMounts returns all mounted ConfigMaps/Secrets", func() {
		configMapName := randomString()
		secretName := randomString()

		depl := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: randomString(),
			},
			Spec: appsv1.DeploymentSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Volumes: []corev1.Volume{
							{
								Name: randomString(),
								VolumeSource: corev1.VolumeSource{
									ConfigMap: &corev1.ConfigMapVolumeSource{
										LocalObjectReference: corev1.LocalObjectReference{
											Name: configMapName,
										},
									},
								},
							},
							{
								Name: randomString(),
								VolumeSource: corev1.VolumeSource{
									Secret: &corev1.SecretVolumeSource{
										SecretName: secretName,
									},
								},
							},
						},
					},
				},
			},
		}

		reloader = &libsveltosv1beta1.Reloader{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.ReloaderSpec{
				ReloaderInfo: []libsveltosv1beta1.ReloaderInfo{
					{
						Kind:      kindDeployment,
						Namespace: depl.Namespace,
						Name:      depl.Name,
					},
				},
			},
		}

		initObjects := []client.Object{
			depl, reloader,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		result, err := evaluation.GetResourceVolumeMounts(manager, ctx, &reloader.Spec.ReloaderInfo[0])
		Expect(err).To(BeNil())
		Expect(len(result)).To(Equal(2))
		Expect(result).To(ContainElement(
			corev1.ObjectReference{
				Kind:       kindConfigMap,
				APIVersion: corev1.SchemeGroupVersion.String(),
				Namespace:  depl.Namespace,
				Name:       configMapName,
			}))
		Expect(result).To(ContainElement(
			corev1.ObjectReference{
				Kind:       kindSecret,
				APIVersion: corev1.SchemeGroupVersion.String(),
				Namespace:  depl.Namespace,
				Name:       secretName,
			}))
	})

	It("evaluateReloaderInstance updates maps correctly", func() {
		secretName1 := randomString()
		secretName2 := randomString()

		statefulSet := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      randomString(),
				Namespace: randomString(),
			},
			Spec: appsv1.StatefulSetSpec{
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Volumes: []corev1.Volume{
							{
								Name: randomString(),
								VolumeSource: corev1.VolumeSource{
									Secret: &corev1.SecretVolumeSource{
										SecretName: secretName1,
									},
								},
							},
							{
								Name: randomString(),
								VolumeSource: corev1.VolumeSource{
									Secret: &corev1.SecretVolumeSource{
										SecretName: secretName2,
									},
								},
							},
						},
					},
				},
			},
		}

		reloader = &libsveltosv1beta1.Reloader{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.ReloaderSpec{
				ReloaderInfo: []libsveltosv1beta1.ReloaderInfo{
					{
						Kind:      kindStatefulSet,
						Namespace: statefulSet.Namespace,
						Name:      statefulSet.Name,
					},
				},
			},
		}

		initObjects := []client.Object{
			reloader, statefulSet,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		Expect(evaluation.EvaluateReloaderInstance(manager, ctx, reloader.Name)).To(BeNil())

		reloaderObjRef := corev1.ObjectReference{
			Kind:       libsveltosv1beta1.ReloaderKind,
			APIVersion: libsveltosv1beta1.GroupVersion.String(),
			Name:       reloader.Name,
		}

		statefulSetObjRef := corev1.ObjectReference{
			Kind:       kindStatefulSet,
			APIVersion: appsv1.SchemeGroupVersion.String(),
			Name:       statefulSet.Name,
			Namespace:  statefulSet.Namespace,
		}

		reloaderMap := evaluation.GetReloaderMap()
		Expect(len(reloaderMap)).To(Equal(1))
		v, ok := reloaderMap[reloaderObjRef]
		Expect(ok).To(BeTrue())
		Expect(v.Len()).To(Equal(1))

		Expect(v.Has(&statefulSetObjRef)).To(BeTrue())

		resourceMap := evaluation.GetResourceMap()
		Expect(len(resourceMap)).To(Equal(1))
		v, ok = resourceMap[statefulSetObjRef]
		Expect(ok).To(BeTrue())
		Expect(v.Has(&reloaderObjRef)).To(BeTrue())

		volumeMap := evaluation.GetVolumeMap()
		Expect(len(volumeMap)).To(Equal(2))

		for i := range statefulSet.Spec.Template.Spec.Volumes {
			volume := statefulSet.Spec.Template.Spec.Volumes[i]
			if volume.Secret == nil {
				continue
			}
			objRef := corev1.ObjectReference{
				APIVersion: corev1.SchemeGroupVersion.String(),
				Name:       volume.Secret.SecretName,
				Namespace:  statefulSet.Namespace,
				Kind:       kindSecret,
			}

			v, ok = volumeMap[objRef]
			Expect(ok).To(BeTrue())
			Expect(v.Has(&statefulSetObjRef)).To(BeTrue())
		}

		// Delete reloader. Maps need to be cleaned after that
		Expect(c.Delete(ctx, reloader)).To(Succeed())
		Expect(evaluation.EvaluateReloaderInstance(manager, ctx, reloader.Name)).To(BeNil())

		reloaderMap = evaluation.GetReloaderMap()
		Expect(len(reloaderMap)).To(Equal(0))
		resourceMap = evaluation.GetResourceMap()
		Expect(len(resourceMap)).To(Equal(0))
		volumeMap = evaluation.GetVolumeMap()
		Expect(len(volumeMap)).To(Equal(0))
	})

	It("updateReloaderReport updates ReloaderReport Spec and Status", func() {
		configMapRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			Kind:       kindConfigMap,
			APIVersion: corev1.SchemeGroupVersion.String(),
		}

		deplRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			Kind:       kindDeployment,
			APIVersion: appsv1.SchemeGroupVersion.String(),
		}

		statefulSetRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			Kind:       kindStatefulSet,
			APIVersion: appsv1.SchemeGroupVersion.String(),
		}

		// Create an empty ReloaderReport
		reloaderReport := &libsveltosv1beta1.ReloaderReport{
			ObjectMeta: metav1.ObjectMeta{
				Name: libsveltosv1beta1.GetReloaderReportName(configMapRef.Kind,
					configMapRef.Namespace, configMapRef.Name, clusterName, &clusterType),
				Namespace: sveltosNamespace,
			},
		}
		initObjects := []client.Object{
			reloaderReport,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		volumeMap := evaluation.GetVolumeMap()
		volumeMap[*configMapRef] = &libsveltosset.Set{}
		volumeMap[*configMapRef].Insert(deplRef)
		volumeMap[*configMapRef].Insert(statefulSetRef)

		Expect(evaluation.UpdateReloaderReport(manager, ctx, configMapRef)).To(BeNil())

		currentReloaderReport := &libsveltosv1beta1.ReloaderReport{}
		Expect(c.Get(ctx,
			types.NamespacedName{Namespace: sveltosNamespace, Name: reloaderReport.Name},
			currentReloaderReport)).To(Succeed())
		Expect(len(currentReloaderReport.Spec.ResourcesToReload)).To(Equal(2))

		Expect(currentReloaderReport.Spec.ResourcesToReload).To(
			ContainElement(libsveltosv1beta1.ReloaderInfo{
				Kind:      deplRef.Kind,
				Namespace: deplRef.Namespace,
				Name:      deplRef.Name,
			}))

		Expect(currentReloaderReport.Spec.ResourcesToReload).To(
			ContainElement(libsveltosv1beta1.ReloaderInfo{
				Kind:      statefulSetRef.Kind,
				Namespace: statefulSetRef.Namespace,
				Name:      statefulSetRef.Name,
			}))
	})

	It("evaluateMountedResource updates ReloaderReport", func() {
		secretRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			Kind:       kindSecret,
			APIVersion: corev1.SchemeGroupVersion.String(),
		}

		daemonSetRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			Kind:       kindDaemonSet,
			APIVersion: appsv1.SchemeGroupVersion.String(),
		}

		// Create an empty ReloaderReport
		reloaderReport := &libsveltosv1beta1.ReloaderReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: sveltosNamespace,
				Name: libsveltosv1beta1.GetReloaderReportName(secretRef.Kind,
					secretRef.Namespace, secretRef.Name, clusterName, &clusterType),
			},
		}
		initObjects := []client.Object{
			reloaderReport,
		}

		c := fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(initObjects...).WithObjects(initObjects...).Build()

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		volumeMap := evaluation.GetVolumeMap()
		volumeMap[*secretRef] = &libsveltosset.Set{}
		volumeMap[*secretRef].Insert(daemonSetRef)

		resourceInfo := fmt.Sprintf("%s/%s", secretRef.Namespace, secretRef.Name)
		Expect(evaluation.EvaluateMountedResource(manager, ctx,
			secretRef.Kind, resourceInfo)).To(Succeed())

		currentReloaderReport := &libsveltosv1beta1.ReloaderReport{}
		Expect(c.Get(ctx,
			types.NamespacedName{Namespace: sveltosNamespace, Name: reloaderReport.Name},
			currentReloaderReport)).To(Succeed())
		Expect(len(currentReloaderReport.Spec.ResourcesToReload)).To(Equal(1))

		Expect(currentReloaderReport.Spec.ResourcesToReload).To(
			ContainElement(libsveltosv1beta1.ReloaderInfo{
				Kind:      daemonSetRef.Kind,
				Namespace: daemonSetRef.Namespace,
				Name:      daemonSetRef.Name,
			}))
	})

	It("createReloaderReport creates ReloaderReport", func() {
		configMapRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			Kind:       kindConfigMap,
			APIVersion: corev1.SchemeGroupVersion.String(),
		}

		c := fake.NewClientBuilder().WithScheme(scheme).Build()

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())

		reloaderReport, err := evaluation.CreateReloaderReport(manager, ctx, configMapRef)
		Expect(err).To(BeNil())
		Expect(len(reloaderReport.Spec.ResourcesToReload)).To(BeZero())

		Expect(reloaderReport.Labels).ToNot(BeNil())
		v, ok := reloaderReport.Labels[libsveltosv1beta1.ReloaderReportClusterNameLabel]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(clusterName))

		v, ok = reloaderReport.Labels[libsveltosv1beta1.ReloaderReportClusterTypeLabel]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(strings.ToLower(string(clusterType))))

		Expect(reloaderReport.Annotations).ToNot(BeNil())
		v, ok = reloaderReport.Annotations[libsveltosv1beta1.ReloaderReportResourceKindAnnotation]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(strings.ToLower(configMapRef.Kind)))

		v, ok = reloaderReport.Annotations[libsveltosv1beta1.ReloaderReportResourceNameAnnotation]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(configMapRef.Name))

		v, ok = reloaderReport.Annotations[libsveltosv1beta1.ReloaderReportResourceNamespaceAnnotation]
		Expect(ok).To(BeTrue())
		Expect(v).To(Equal(configMapRef.Namespace))
	})

	It("sendReloaderReport sends reloaderReport to management cluster", func() {
		// Create namespace. This represents the cluster namespace in the management cluster
		// ReloaderReport will be created by sendReloaderReportToMgtmCluster in the cluster
		// namespace in the management cluster.
		// ReloaderReport is instead in the projectsveltos namespace in the managed cluster.
		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
		}
		Expect(testEnv.Create(ctx, ns)).To(Succeed())
		waitForObject(ctx, testEnv.Client, ns)

		configMapRef := &corev1.ObjectReference{
			Namespace:  randomString(),
			Name:       randomString(),
			Kind:       kindConfigMap,
			APIVersion: corev1.SchemeGroupVersion.String(),
		}

		name := libsveltosv1beta1.GetReloaderReportName(configMapRef.Kind,
			configMapRef.Namespace, configMapRef.Name, clusterName, &clusterType)

		phase := libsveltosv1beta1.ReportDelivering
		reloaderReport := &libsveltosv1beta1.ReloaderReport{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: sveltosNamespace,
				Name:      name,
				Labels: libsveltosv1beta1.GetReloaderReportLabels(
					clusterName, &clusterType),
				Annotations: libsveltosv1beta1.GetReloaderReportAnnotations(
					configMapRef.Kind, configMapRef.Namespace, configMapRef.Name),
			},
			Spec: libsveltosv1beta1.ReloaderReportSpec{
				ResourcesToReload: []libsveltosv1beta1.ReloaderInfo{
					{Kind: kindDeployment, Namespace: randomString(), Name: randomString()},
					{Kind: kindDaemonSet, Namespace: randomString(), Name: randomString()},
				},
			},
			Status: libsveltosv1beta1.ReloaderReportStatus{
				Phase: &phase,
			},
		}

		Expect(testEnv.Create(ctx, reloaderReport)).To(Succeed())
		waitForObject(ctx, testEnv.Client, reloaderReport)

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			testEnv.Config, testEnv.Client, sveltosNamespace, ns.Name, clusterName, clusterType, 10)
		manager := evaluation.GetManager()

		Expect(evaluation.SendReloaderReportToMgtmCluster(manager, ctx, configMapRef)).To(Succeed())

		// Event though testEnv is used for both management and managed cluster, ReloaderReport
		// is present in:
		// - projectsveltos namespace in the managed cluster
		// - cluster namespace in the management cluster

		// Verify ReloaderReport was created in the management cluster
		Eventually(func() error {
			mgmtReloaderReport := &libsveltosv1beta1.ReloaderReport{}
			return testEnv.Get(ctx,
				types.NamespacedName{Namespace: ns.Name, Name: name},
				mgmtReloaderReport)
		}, timeout, pollingInterval).Should(BeNil())

		mgmtReloaderReport := &libsveltosv1beta1.ReloaderReport{}
		Expect(testEnv.Get(ctx,
			types.NamespacedName{Namespace: ns.Name, Name: name},
			mgmtReloaderReport)).To(Succeed())
		By("Verifying labels and annotations are set")
		Expect(mgmtReloaderReport.Labels).ToNot(BeNil())
		Expect(reflect.DeepEqual(mgmtReloaderReport.Labels,
			reloaderReport.Labels)).To(BeTrue())
		Expect(mgmtReloaderReport.Annotations).ToNot(BeNil())
		Expect(reflect.DeepEqual(mgmtReloaderReport.Annotations,
			reloaderReport.Annotations)).To(BeTrue())

		// After sending ReloaderReport to management cluster, it gets deleted in the
		// managed cluster
		Eventually(func() bool {
			managedReloaderReport := &libsveltosv1beta1.ReloaderReport{}
			err := testEnv.Get(ctx,
				types.NamespacedName{Namespace: sveltosNamespace, Name: name},
				managedReloaderReport)
			if err != nil {
				return apierrors.IsNotFound(err)
			}
			return false
		}, timeout, pollingInterval).Should(BeTrue())
	})

	It("buildListForReloaders only considers Reloaders listed in the per-cluster ConfigMap in agentless mode",
		func() {
			reloaderNamespace := randomString()
			reloaderForThisCluster := &libsveltosv1beta1.Reloader{
				ObjectMeta: metav1.ObjectMeta{
					Name: randomString(),
				},
				Spec: libsveltosv1beta1.ReloaderSpec{
					ReloaderInfo: []libsveltosv1beta1.ReloaderInfo{
						{Kind: kindStatefulSet, Namespace: reloaderNamespace, Name: randomString()},
					},
				},
			}

			reloaderForAnotherCluster := &libsveltosv1beta1.Reloader{
				ObjectMeta: metav1.ObjectMeta{
					Name: randomString(),
				},
				Spec: libsveltosv1beta1.ReloaderSpec{
					ReloaderInfo: []libsveltosv1beta1.ReloaderInfo{
						{Kind: kindDaemonSet, Namespace: randomString(), Name: randomString()},
					},
				},
			}

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: clusterNamespace,
					Name:      mgmtagent.GetConfigMapName(clusterName, clusterType),
				},
				Data: map[string]string{
					mgmtagent.GetKeyForReloader(reloaderForThisCluster.Name): reloaderForThisCluster.Name,
				},
			}

			initObjects := []client.Object{
				reloaderForThisCluster, reloaderForAnotherCluster, configMap,
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(initObjects...).Build()

			evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
				nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

			manager := evaluation.GetManager()
			Expect(manager).ToNot(BeNil())
			evaluation.SetIsInMgmtCluster(true)
			// Namespace scoping off here: this test is about the per-cluster ConfigMap
			// membership filter, orthogonal to the scopedNamespaces intersection.
			evaluation.SetScopedNamespaces(nil)

			gvks, err := evaluation.BuildListForReloaders(manager, ctx)
			Expect(err).To(BeNil())

			statefulSetGVK := schema.GroupVersionKind{
				Group: appsv1.SchemeGroupVersion.Group, Version: appsv1.SchemeGroupVersion.Version, Kind: kindStatefulSet,
			}
			daemonSetGVK := schema.GroupVersionKind{
				Group: appsv1.SchemeGroupVersion.Group, Version: appsv1.SchemeGroupVersion.Version, Kind: kindDaemonSet,
			}

			By("the GVK referenced by the Reloader meant for this cluster is included")
			Expect(gvks[evaluation.NewWatchKey(statefulSetGVK, "")]).To(BeTrue())

			By("the GVK referenced only by another cluster's Reloader is not included")
			Expect(gvks[evaluation.NewWatchKey(daemonSetGVK, "")]).To(BeFalse())

			By("ConfigMap/Secret watches are enabled, scoped to the active Reloader's own namespace")
			Expect(gvks[evaluation.NewWatchKey(*evaluation.GetConfigMapGVK(), reloaderNamespace)]).To(BeTrue())
			Expect(gvks[evaluation.NewWatchKey(*evaluation.GetSecretGVK(), reloaderNamespace)]).To(BeTrue())

			By("ConfigMap/Secret watches are not enabled cluster-wide")
			Expect(gvks[evaluation.NewWatchKey(*evaluation.GetConfigMapGVK(), "")]).To(BeFalse())
			Expect(gvks[evaluation.NewWatchKey(*evaluation.GetSecretGVK(), "")]).To(BeFalse())
		})

	It("buildListForReloaders scopes a ReloaderInfo watch to its own namespace when that namespace is in scope",
		func() {
			reloaderNamespace := randomString()
			r := &libsveltosv1beta1.Reloader{
				ObjectMeta: metav1.ObjectMeta{
					Name: randomString(),
				},
				Spec: libsveltosv1beta1.ReloaderSpec{
					ReloaderInfo: []libsveltosv1beta1.ReloaderInfo{
						{Kind: kindStatefulSet, Namespace: reloaderNamespace, Name: randomString()},
					},
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(r).Build()

			evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
				nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

			manager := evaluation.GetManager()
			Expect(manager).ToNot(BeNil())
			// Not agentless mode here -- the per-cluster ConfigMap filtering this exercises
			// elsewhere is orthogonal to whether ReloaderInfo's own watch is namespace-scoped.
			evaluation.SetScopedNamespaces([]string{reloaderNamespace})

			gvks, err := evaluation.BuildListForReloaders(manager, ctx)
			Expect(err).To(BeNil())

			statefulSetGVK := schema.GroupVersionKind{
				Group: appsv1.SchemeGroupVersion.Group, Version: appsv1.SchemeGroupVersion.Version, Kind: kindStatefulSet,
			}

			Expect(gvks[evaluation.NewWatchKey(statefulSetGVK, reloaderNamespace)]).To(BeTrue())
			Expect(gvks[evaluation.NewWatchKey(statefulSetGVK, "")]).To(BeFalse())
		})

	It("buildListForReloaders skips a ReloaderInfo watch entirely when its namespace is outside --watch-namespaces",
		func() {
			// Watching it anyway would 403 forever (the scoped credential can't see outside
			// scopedNamespaces) and wedge cache.WaitForCacheSync inside startWatcher, freezing
			// every other policy type's watch rebuild too -- see watchKeysForResourceSelector.
			reloaderNamespace := randomString()
			r := &libsveltosv1beta1.Reloader{
				ObjectMeta: metav1.ObjectMeta{
					Name: randomString(),
				},
				Spec: libsveltosv1beta1.ReloaderSpec{
					ReloaderInfo: []libsveltosv1beta1.ReloaderInfo{
						{Kind: kindStatefulSet, Namespace: reloaderNamespace, Name: randomString()},
					},
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(r).Build()

			evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
				nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

			manager := evaluation.GetManager()
			Expect(manager).ToNot(BeNil())
			evaluation.SetScopedNamespaces([]string{randomString()})

			gvks, err := evaluation.BuildListForReloaders(manager, ctx)
			Expect(err).To(BeNil())

			statefulSetGVK := schema.GroupVersionKind{
				Group: appsv1.SchemeGroupVersion.Group, Version: appsv1.SchemeGroupVersion.Version, Kind: kindStatefulSet,
			}

			Expect(gvks[evaluation.NewWatchKey(statefulSetGVK, reloaderNamespace)]).To(BeFalse())
			Expect(gvks[evaluation.NewWatchKey(statefulSetGVK, "")]).To(BeFalse())
		})

	It("buildListForReloaders scopes the ConfigMap/Secret watch to exactly the namespaces active Reloaders use",
		func() {
			namespaceA := randomString()
			namespaceB := randomString()
			reloaderA := &libsveltosv1beta1.Reloader{
				ObjectMeta: metav1.ObjectMeta{Name: randomString()},
				Spec: libsveltosv1beta1.ReloaderSpec{
					ReloaderInfo: []libsveltosv1beta1.ReloaderInfo{
						{Kind: kindStatefulSet, Namespace: namespaceA, Name: randomString()},
					},
				},
			}
			reloaderB := &libsveltosv1beta1.Reloader{
				ObjectMeta: metav1.ObjectMeta{Name: randomString()},
				Spec: libsveltosv1beta1.ReloaderSpec{
					ReloaderInfo: []libsveltosv1beta1.ReloaderInfo{
						{Kind: kindDaemonSet, Namespace: namespaceB, Name: randomString()},
					},
				},
			}

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: clusterNamespace,
					Name:      mgmtagent.GetConfigMapName(clusterName, clusterType),
				},
				Data: map[string]string{
					mgmtagent.GetKeyForReloader(reloaderA.Name): reloaderA.Name,
					mgmtagent.GetKeyForReloader(reloaderB.Name): reloaderB.Name,
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(reloaderA, reloaderB, configMap).Build()

			evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
				nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

			manager := evaluation.GetManager()
			Expect(manager).ToNot(BeNil())
			evaluation.SetIsInMgmtCluster(true)
			// Namespace scoping off: agentless mode adds these unconditionally, not gated by
			// scopedNamespaces (see the comment in buildListForReloaders).
			evaluation.SetScopedNamespaces(nil)

			gvks, err := evaluation.BuildListForReloaders(manager, ctx)
			Expect(err).To(BeNil())

			By("both active Reloaders' own namespaces get ConfigMap/Secret watches")
			Expect(gvks[evaluation.NewWatchKey(*evaluation.GetConfigMapGVK(), namespaceA)]).To(BeTrue())
			Expect(gvks[evaluation.NewWatchKey(*evaluation.GetSecretGVK(), namespaceA)]).To(BeTrue())
			Expect(gvks[evaluation.NewWatchKey(*evaluation.GetConfigMapGVK(), namespaceB)]).To(BeTrue())
			Expect(gvks[evaluation.NewWatchKey(*evaluation.GetSecretGVK(), namespaceB)]).To(BeTrue())

			By("an unrelated namespace does not")
			Expect(gvks[evaluation.NewWatchKey(*evaluation.GetConfigMapGVK(), randomString())]).To(BeFalse())
		})

	It("buildListForReloaders adds ConfigMap/Secret watches outside agentless mode when namespace-scoped watch mode is active",
		func() {
			// This is the pull-mode case: not agentless, but namespaceScopingActive because
			// the watch scope is active (--watch-namespaces resolved to a non-empty
			// list, see the app package). ReloaderReconciler.SetupWithManager skips its own cluster-wide
			// ConfigMap/Secret watch in exactly this case, so this per-namespace path has to
			// pick up the job, the same way it already does in agentless mode.
			reloaderNamespace := randomString()
			r := &libsveltosv1beta1.Reloader{
				ObjectMeta: metav1.ObjectMeta{Name: randomString()},
				Spec: libsveltosv1beta1.ReloaderSpec{
					ReloaderInfo: []libsveltosv1beta1.ReloaderInfo{
						{Kind: kindStatefulSet, Namespace: reloaderNamespace, Name: randomString()},
					},
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(r).Build()

			evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
				nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

			manager := evaluation.GetManager()
			Expect(manager).ToNot(BeNil())
			evaluation.SetIsInMgmtCluster(false)
			// reloaderNamespace itself must be in the scoped list: see the next test for what
			// happens when a Reloader's own namespace falls outside it.
			evaluation.SetScopedNamespaces([]string{reloaderNamespace, randomString()})

			gvks, err := evaluation.BuildListForReloaders(manager, ctx)
			Expect(err).To(BeNil())

			Expect(gvks[evaluation.NewWatchKey(*evaluation.GetConfigMapGVK(), reloaderNamespace)]).To(BeTrue())
			Expect(gvks[evaluation.NewWatchKey(*evaluation.GetSecretGVK(), reloaderNamespace)]).To(BeTrue())
		})

	It("buildListForReloaders skips a Reloader's namespace that falls outside the scoped --watch-namespaces list",
		func() {
			// A Reloader's own ReloaderInfo can name any namespace; Sveltos never validates it
			// against --watch-namespaces. Handing that namespace to startWatcher anyway would
			// 403 forever and wedge updateWatchers (see the comment in buildListForReloaders),
			// so it must be skipped here instead, leaving the credential's actual RBAC error to
			// surface later when this Reloader can't do its real job.
			reloaderNamespace := randomString()
			r := &libsveltosv1beta1.Reloader{
				ObjectMeta: metav1.ObjectMeta{Name: randomString()},
				Spec: libsveltosv1beta1.ReloaderSpec{
					ReloaderInfo: []libsveltosv1beta1.ReloaderInfo{
						{Kind: kindStatefulSet, Namespace: reloaderNamespace, Name: randomString()},
					},
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(r).Build()

			evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
				nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

			manager := evaluation.GetManager()
			Expect(manager).ToNot(BeNil())
			evaluation.SetIsInMgmtCluster(false)
			// reloaderNamespace is deliberately not in this list.
			evaluation.SetScopedNamespaces([]string{randomString()})

			gvks, err := evaluation.BuildListForReloaders(manager, ctx)
			Expect(err).To(BeNil())

			Expect(gvks[evaluation.NewWatchKey(*evaluation.GetConfigMapGVK(), reloaderNamespace)]).To(BeFalse())
			Expect(gvks[evaluation.NewWatchKey(*evaluation.GetSecretGVK(), reloaderNamespace)]).To(BeFalse())
		})

	It("buildListForReloaders does not add ConfigMap/Secret watches outside agentless mode when namespace-scoped watch mode is inactive",
		func() {
			// Today's plain push-mode behavior: neither agentless nor namespace-scoped.
			// ReloaderReconciler's own cluster-wide watch (ConfigMapPredicates/SecretPredicates)
			// is what detects mount changes here, not this per-namespace path.
			reloaderNamespace := randomString()
			r := &libsveltosv1beta1.Reloader{
				ObjectMeta: metav1.ObjectMeta{Name: randomString()},
				Spec: libsveltosv1beta1.ReloaderSpec{
					ReloaderInfo: []libsveltosv1beta1.ReloaderInfo{
						{Kind: kindStatefulSet, Namespace: reloaderNamespace, Name: randomString()},
					},
				},
			}

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(r).Build()

			evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
				nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

			manager := evaluation.GetManager()
			Expect(manager).ToNot(BeNil())
			evaluation.SetIsInMgmtCluster(false)
			evaluation.SetScopedNamespaces(nil)

			gvks, err := evaluation.BuildListForReloaders(manager, ctx)
			Expect(err).To(BeNil())

			Expect(gvks[evaluation.NewWatchKey(*evaluation.GetConfigMapGVK(), reloaderNamespace)]).To(BeFalse())
			Expect(gvks[evaluation.NewWatchKey(*evaluation.GetSecretGVK(), reloaderNamespace)]).To(BeFalse())
		})

	It("buildListForReloaders returns no GVKs when the per-cluster ConfigMap does not exist yet", func() {
		reloaderForAnotherCluster := &libsveltosv1beta1.Reloader{
			ObjectMeta: metav1.ObjectMeta{
				Name: randomString(),
			},
			Spec: libsveltosv1beta1.ReloaderSpec{
				ReloaderInfo: []libsveltosv1beta1.ReloaderInfo{
					{Kind: kindStatefulSet, Namespace: randomString(), Name: randomString()},
				},
			},
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(reloaderForAnotherCluster).Build()

		evaluation.InitializeManagerWithSkip(ctx, textlogger.NewLogger(textlogger.NewConfig(textlogger.Verbosity(1))),
			nil, c, sveltosNamespace, clusterNamespace, clusterName, clusterType, 10)

		manager := evaluation.GetManager()
		Expect(manager).ToNot(BeNil())
		evaluation.SetIsInMgmtCluster(true)

		gvks, err := evaluation.BuildListForReloaders(manager, ctx)
		Expect(err).To(BeNil())
		Expect(gvks).To(BeEmpty())
	})
})
