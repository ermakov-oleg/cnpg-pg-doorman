//go:build e2e

package pooler

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	cnpgv1 "github.com/cloudnative-pg/api/pkg/api/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	pgdoormanv1alpha1 "github.com/ermakov-oleg/cnpg-pg-doorman/api/v1alpha1"
	internalClient "github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/client"
	"github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/cluster"
	"github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/command"
	"github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/namespace"
)

var _ = Describe("pooler with a broken config", func() {
	const clusterName, configName = "test-bad-config", "cr-bad-config"

	var (
		ns         *corev1.Namespace
		cl         client.Client
		clientset  *kubernetes.Clientset
		restConfig *rest.Config
	)

	BeforeEach(func(ctx SpecContext) {
		var err error
		cl, clientset, restConfig, err = internalClient.NewClient()
		Expect(err).NotTo(HaveOccurred())
		ns, err = namespace.CreateUniqueNamespace(ctx, cl, "bad-config")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func(ctx SpecContext) {
		if ns != nil {
			_ = cl.Delete(ctx, ns)
		}
	})

	It("should keep the last good config on running and on new pods", func(ctx SpecContext) {
		createClusterAndWait(ctx, cl, ns, clusterName, configName)
		podKey := types.NamespacedName{Namespace: ns.Name, Name: getPodName(ctx, cl, ns.Name, clusterName)}
		configKey := types.NamespacedName{Namespace: ns.Name, Name: configName}
		password := getAppPassword(ctx, cl, ns.Name, clusterName)

		query := func(g Gomega) {
			stdout, stderr, err := psqlViaPooler(ctx, clientset, restConfig, ns.Name, podKey.Name, password, "app", "app", "SELECT 1")
			g.Expect(err).NotTo(HaveOccurred(), stderr)
			g.Expect(strings.TrimSpace(stdout)).To(Equal("1"))
		}
		expectPooler := func() {
			GinkgoHelper()
			Eventually(query).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
		}
		runtimeConfig := func() string {
			stdout, _, _ := command.ExecuteInContainer(ctx, clientset, restConfig,
				command.ContainerLocator{NamespaceName: ns.Name, PodName: podKey.Name, ContainerName: "pg-doorman"},
				nil, []string{"cat", "/tmp/pg_doorman.yaml"})
			return stdout
		}
		setPoolSize := func(size int) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				var cr pgdoormanv1alpha1.PgDoorman
				g.Expect(cl.Get(ctx, configKey, &cr)).To(Succeed())
				pool := cr.Spec.Pools["app"]
				pool.DefaultPoolSize = ptr.To(size)
				cr.Spec.Pools["app"] = pool
				g.Expect(cl.Update(ctx, &cr)).To(Succeed())
			}).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())
		}
		expectRendered := func(status metav1.ConditionStatus, reason string) *metav1.Condition {
			GinkgoHelper()
			var cond *metav1.Condition
			Eventually(func(g Gomega) {
				var cr pgdoormanv1alpha1.PgDoorman
				g.Expect(cl.Get(ctx, configKey, &cr)).To(Succeed())
				cond = meta.FindStatusCondition(cr.Status.Conditions, "Rendered")
				g.Expect(cond).NotTo(BeNil())
				g.Expect(string(cond.Status) + "/" + cond.Reason).To(Equal(string(status) + "/" + reason))
			}).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())
			return cond
		}
		expectPooler()
		good := runtimeConfig()
		Expect(good).To(ContainSubstring("pool_size: 40"))

		By("applying a value that the CRD accepts and pg_doorman does not")
		setPoolSize(5_000_000_000)
		cond := expectRendered(metav1.ConditionFalse, "ConfigRejected")
		Expect(cond.Message).To(ContainSubstring("invalid value"))
		Expect(cond.Message).NotTo(ContainSubstring("admin_password"), "the status must not show the config")

		By("checking that the running pooler keeps the last good config")
		// Longer than the kubelet needs to deliver a changed Secret.
		Consistently(func(g Gomega) {
			g.Expect(runtimeConfig()).To(Equal(good))
			query(g)
		}).WithTimeout(90 * time.Second).WithPolling(10 * time.Second).Should(Succeed())

		By("replacing the pod: the new pooler starts on the last good config")
		var before corev1.Pod
		Expect(cl.Get(ctx, podKey, &before)).To(Succeed())
		Expect(cl.Delete(ctx, &before)).To(Succeed())
		Eventually(func(g Gomega) {
			var pod corev1.Pod
			g.Expect(cl.Get(ctx, podKey, &pod)).To(Succeed())
			g.Expect(pod.UID).NotTo(Equal(before.UID))
			var current cnpgv1.Cluster
			g.Expect(cl.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: clusterName}, &current)).To(Succeed())
			g.Expect(cluster.IsReady(current)).To(BeTrue())
		}).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
		expectPooler()
		Expect(runtimeConfig()).To(Equal(good))
		expectRendered(metav1.ConditionFalse, "ConfigRejected")

		By("correcting the value")
		setPoolSize(30)
		expectRendered(metav1.ConditionTrue, "Rendered")
		Eventually(runtimeConfig).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(ContainSubstring("pool_size: 30"))
		expectPooler()
	})
})
