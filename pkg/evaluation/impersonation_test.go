/*
Copyright 2026. projectsveltos.io. All rights reserved.
*/

package evaluation_test

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2/textlogger"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/roles"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

var _ = Describe("Impersonation of the tenant admin ServiceAccount", func() {
	var (
		ctx              context.Context
		sveltosNamespace string
		tenantNamespace  string
		tenantName       string
		healthCheck      *libsveltosv1beta1.HealthCheck
	)

	BeforeEach(func() {
		ctx = context.TODO()
		sveltosNamespace = randomString()
		tenantNamespace = randomString()
		tenantName = randomString()
		healthCheck = &libsveltosv1beta1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: randomString()}}
	})

	// getRoleRequest returns a RoleRequest for the tenant admin, deployed in the cluster, asking for the ServiceAccount
	// to be created in namespace (empty means the Sveltos namespace).
	getRoleRequest := func(namespace string, cluster *corev1.ObjectReference, status libsveltosv1beta1.SveltosFeatureStatus,
		creation time.Time) *libsveltosv1beta1.RoleRequest {

		return &libsveltosv1beta1.RoleRequest{
			ObjectMeta: metav1.ObjectMeta{Name: randomString(), CreationTimestamp: metav1.NewTime(creation)},
			Spec: libsveltosv1beta1.RoleRequestSpec{
				ServiceAccountNamespace:               tenantNamespace,
				ServiceAccountName:                    tenantName,
				ManagedClusterServiceAccountNamespace: namespace,
			},
			Status: libsveltosv1beta1.RoleRequestStatus{
				ClusterInfo: []libsveltosv1beta1.ClusterInfo{{Cluster: *cluster, Status: status, Hash: []byte(randomString())}},
			},
		}
	}

	getClient := func(objs ...client.Object) client.Client {
		s := runtime.NewScheme()
		Expect(libsveltosv1beta1.AddToScheme(s)).To(Succeed())
		return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	}

	Context("sveltos-agent in the managed cluster", func() {
		var manager *evaluation.Manager

		getManager := func() {
			manager = evaluation.NewManagerForImpersonation(textlogger.NewLogger(textlogger.NewConfig()), getClient(),
				&rest.Config{}, false, sveltosNamespace, randomString(), randomString(), libsveltosv1beta1.ClusterTypeSveltos)
		}

		It("returns no namespace when the object has no tenant admin", func() {
			getManager()
			namespace, err := evaluation.GetManagedClusterServiceAccountNamespace(manager, ctx, healthCheck, "", "")
			Expect(err).To(BeNil())
			Expect(namespace).To(BeEmpty())
		})

		It("uses the Sveltos namespace when the annotation is not set", func() {
			getManager()
			namespace, err := evaluation.GetManagedClusterServiceAccountNamespace(manager, ctx, healthCheck,
				tenantNamespace, tenantName)
			Expect(err).To(BeNil())
			Expect(namespace).To(Equal(sveltosNamespace))
		})

		It("uses the namespace set in the annotation", func() {
			getManager()
			managedClusterNamespace := randomString()
			healthCheck.Annotations = map[string]string{
				libsveltosv1beta1.ManagedClusterServiceAccountNamespaceAnnotation: managedClusterNamespace,
			}
			namespace, err := evaluation.GetManagedClusterServiceAccountNamespace(manager, ctx, healthCheck,
				tenantNamespace, tenantName)
			Expect(err).To(BeNil())
			Expect(namespace).To(Equal(managedClusterNamespace))
		})
	})

	Context("sveltos-agent in the management cluster", func() {
		var (
			clusterNamespace string
			clusterName      string
			clusterRef       *corev1.ObjectReference
		)

		BeforeEach(func() {
			clusterNamespace = randomString()
			clusterName = randomString()
			clusterRef = &corev1.ObjectReference{
				Namespace: clusterNamespace, Name: clusterName,
				APIVersion: libsveltosv1beta1.GroupVersion.String(), Kind: libsveltosv1beta1.SveltosClusterKind,
			}
		})

		getNamespace := func(clusterType libsveltosv1beta1.ClusterType, objs ...client.Object) string {
			manager := evaluation.NewManagerForImpersonation(textlogger.NewLogger(textlogger.NewConfig()), getClient(objs...),
				&rest.Config{}, true, sveltosNamespace, clusterNamespace, clusterName, clusterType)
			namespace, err := evaluation.GetManagedClusterServiceAccountNamespace(manager, ctx, healthCheck,
				tenantNamespace, tenantName)
			Expect(err).To(BeNil())
			return namespace
		}

		It("uses the namespace of the RoleRequest deployed in the cluster", func() {
			managedClusterNamespace := randomString()
			rr := getRoleRequest(managedClusterNamespace, clusterRef, libsveltosv1beta1.SveltosStatusProvisioned, time.Now())
			Expect(getNamespace(libsveltosv1beta1.ClusterTypeSveltos, rr)).To(Equal(managedClusterNamespace))
		})

		It("does not trust the annotation set by the tenant admin", func() {
			healthCheck.Annotations = map[string]string{
				libsveltosv1beta1.ManagedClusterServiceAccountNamespaceAnnotation: randomString(),
			}
			Expect(getNamespace(libsveltosv1beta1.ClusterTypeSveltos)).To(Equal(sveltosNamespace))
		})

		It("uses the Sveltos namespace when the RoleRequest does not choose one", func() {
			rr := getRoleRequest("", clusterRef, libsveltosv1beta1.SveltosStatusProvisioned, time.Now())
			Expect(getNamespace(libsveltosv1beta1.ClusterTypeSveltos, rr)).To(Equal(sveltosNamespace))
		})

		It("ignores RoleRequests failed, or not for this cluster", func() {
			other := &corev1.ObjectReference{
				Namespace: clusterNamespace, Name: randomString(),
				APIVersion: libsveltosv1beta1.GroupVersion.String(), Kind: libsveltosv1beta1.SveltosClusterKind,
			}
			failed := getRoleRequest(randomString(), clusterRef, libsveltosv1beta1.SveltosStatusFailed, time.Now())
			otherCluster := getRoleRequest(randomString(), other, libsveltosv1beta1.SveltosStatusProvisioned, time.Now())
			Expect(getNamespace(libsveltosv1beta1.ClusterTypeSveltos, failed, otherCluster)).To(Equal(sveltosNamespace))
		})

		It("uses the oldest RoleRequest deployed in the cluster", func() {
			oldestNamespace := randomString()
			oldest := getRoleRequest(oldestNamespace, clusterRef, libsveltosv1beta1.SveltosStatusProvisioned,
				time.Now().Add(-time.Hour))
			newest := getRoleRequest(randomString(), clusterRef, libsveltosv1beta1.SveltosStatusProvisioned, time.Now())
			Expect(getNamespace(libsveltosv1beta1.ClusterTypeSveltos, newest, oldest)).To(Equal(oldestNamespace))
		})

		It("matches a CAPI cluster", func() {
			capiRef := &corev1.ObjectReference{
				Namespace: clusterNamespace, Name: clusterName,
				APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster",
			}
			managedClusterNamespace := randomString()
			rr := getRoleRequest(managedClusterNamespace, capiRef, libsveltosv1beta1.SveltosStatusProvisioned, time.Now())
			Expect(getNamespace(libsveltosv1beta1.ClusterTypeCapi, rr)).To(Equal(managedClusterNamespace))
		})
	})

	Context("getConfigWithImpersonation", func() {
		var (
			manager     *evaluation.Manager
			localConfig *rest.Config
		)

		BeforeEach(func() {
			localConfig = &rest.Config{Host: "https://" + randomString()}
			manager = evaluation.NewManagerForImpersonation(textlogger.NewLogger(textlogger.NewConfig()), getClient(),
				localConfig, false, sveltosNamespace, randomString(), randomString(), libsveltosv1beta1.ClusterTypeSveltos)
		})

		It("does not impersonate when there is no tenant admin", func() {
			Expect(evaluation.GetConfigWithImpersonation(manager, "", "", "")).To(BeIdenticalTo(localConfig))
		})

		It("impersonates the ServiceAccount in the given namespace", func() {
			managedClusterNamespace := randomString()
			config := evaluation.GetConfigWithImpersonation(manager, tenantNamespace, tenantName, managedClusterNamespace)
			Expect(config.Impersonate.UserName).To(Equal(fmt.Sprintf("system:serviceaccount:%s:%s",
				managedClusterNamespace, roles.GetServiceAccountNameInManagedCluster(tenantNamespace, tenantName))))
			Expect(localConfig.Impersonate.UserName).To(BeEmpty())
		})
	})
})
