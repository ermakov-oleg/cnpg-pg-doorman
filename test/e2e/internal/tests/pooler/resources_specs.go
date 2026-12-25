//go:build e2e

package pooler

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	cnpgv1 "github.com/cloudnative-pg/api/pkg/api/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ermakov-oleg/cnpg-pg-doorman/api/v1alpha1"
	internalClient "github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/client"
	"github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/cluster"
	"github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/command"
	"github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/namespace"
)

var _ = Describe("pg_doorman sidecar resources", Label("operations"), func() {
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
		ns, err = namespace.CreateUniqueNamespace(ctx, cl, "resources")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func(ctx SpecContext) {
		if ns != nil {
			_ = cl.Delete(ctx, ns)
		}
	})

	exec := func(ctx SpecContext, pod, container, script string) (string, error) {
		stdout, stderr, err := command.ExecuteInContainer(ctx, clientset, restConfig,
			command.ContainerLocator{NamespaceName: ns.Name, PodName: pod, ContainerName: container},
			nil, []string{"sh", "-c", script})
		if err != nil {
			return stdout, fmt.Errorf("%w: %s", err, stderr)
		}
		return stdout, nil
	}
	getPod := func(ctx SpecContext, name string) *corev1.Pod {
		GinkgoHelper()
		var pod corev1.Pod
		Expect(cl.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: name}, &pod)).To(Succeed())
		return &pod
	}
	sidecarStatus := func(pod *corev1.Pod) corev1.ContainerStatus {
		GinkgoHelper()
		for _, status := range pod.Status.InitContainerStatuses {
			if status.Name == "pg-doorman" {
				return status
			}
		}
		Fail("no pg-doorman container status")
		return corev1.ContainerStatus{}
	}
	sidecarMemoryLimit := func(pod *corev1.Pod) int64 {
		GinkgoHelper()
		for _, c := range pod.Spec.InitContainers {
			if c.Name == "pg-doorman" {
				return c.Resources.Limits.Memory().Value()
			}
		}
		Fail("no pg-doorman container")
		return 0
	}
	podReady := func(pod *corev1.Pod) bool {
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodReady {
				return c.Status == corev1.ConditionTrue
			}
		}
		return false
	}
	readyEndpoints := func(ctx SpecContext, service string) int {
		GinkgoHelper()
		var slices discoveryv1.EndpointSliceList
		Expect(cl.List(ctx, &slices, client.InNamespace(ns.Name),
			client.MatchingLabels{discoveryv1.LabelServiceName: service})).To(Succeed())
		ready := 0
		for _, slice := range slices.Items {
			for _, ep := range slice.Endpoints {
				if ptr.Deref(ep.Conditions.Ready, false) {
					ready++
				}
			}
		}
		return ready
	}

	// The kubelet counts a restartable init container in pod readiness, so a
	// stopped sidecar takes the pod out of the direct PostgreSQL Services too.
	It("should keep PostgreSQL running and recover when the sidecar container stops", func(ctx SpecContext) {
		const clusterName = "test-stop"
		createClusterAndWait(ctx, cl, ns, clusterName, "cr-stop")
		podName := getPodName(ctx, cl, ns.Name, clusterName)
		password := getAppPassword(ctx, cl, ns.Name, clusterName)
		uid := getPod(ctx, podName).UID

		// stopSidecar runs the script and waits until the kubelet reports the
		// next restart of the container. It returns how long the pod was seen
		// as not Ready.
		stopSidecar := func(script string) time.Duration {
			GinkgoHelper()
			before := sidecarStatus(getPod(ctx, podName)).RestartCount
			// The connection dies together with the container.
			_, _ = exec(ctx, podName, "pg-doorman", script)
			var notReadySince time.Time
			var notReady time.Duration
			Eventually(func(g Gomega) {
				pod := getPod(ctx, podName)
				ready := podReady(pod)
				if !ready && notReadySince.IsZero() {
					notReadySince = time.Now()
					GinkgoWriter.Printf("pod not ready, -rw ready endpoints: %d\n",
						readyEndpoints(ctx, clusterName+"-rw"))
				}
				if !ready {
					_, err := exec(ctx, podName, "postgres", "psql -U postgres -tAc 'SELECT 1'")
					g.Expect(err).NotTo(HaveOccurred(), "PostgreSQL must keep running")
				}
				g.Expect(sidecarStatus(pod).RestartCount).To(BeNumerically(">", before))
				g.Expect(ready).To(BeTrue())
				g.Expect(readyEndpoints(ctx, clusterName+"-rw")).To(Equal(1))
				if !notReadySince.IsZero() {
					notReady = time.Since(notReadySince)
				}
			}).WithTimeout(3 * time.Minute).WithPolling(200 * time.Millisecond).Should(Succeed())
			return notReady
		}

		By("stopping the wrapper: the first restart is immediate")
		GinkgoWriter.Printf("wrapper exit: pod not ready for %s\n", stopSidecar("kill 1"))
		Expect(sidecarStatus(getPod(ctx, podName)).LastTerminationState.Terminated).NotTo(BeNil())

		By("exceeding the memory limit: the restart waits for the crash backoff")
		notReady := stopSidecar("tail /dev/zero")
		GinkgoWriter.Printf("OOM kill: pod not ready for %s\n", notReady)
		Expect(sidecarStatus(getPod(ctx, podName)).LastTerminationState.Terminated.Reason).To(Equal("OOMKilled"))
		Expect(notReady).To(BeNumerically(">", 0), "a stopped sidecar makes the pod not Ready")

		By("checking that PostgreSQL was not restarted and the pooler is back")
		pod := getPod(ctx, podName)
		Expect(pod.UID).To(Equal(uid))
		for _, status := range pod.Status.ContainerStatuses {
			Expect(status.RestartCount).To(BeZero(), status.Name)
		}
		Eventually(func(g Gomega) {
			stdout, _, err := psqlViaPooler(ctx, clientset, restConfig, ns.Name, podName, password, "app", "app", "SELECT 1")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(stdout)).To(Equal("1"))
		}).WithTimeout(time.Minute).WithPolling(2 * time.Second).Should(Succeed())
	})

	It("should serve maxConnections TLS clients within the memory limit", func(ctx SpecContext) {
		const clusterName, configName, clientName = "test-memory", "cr-memory", "memory-client"
		By("creating a cluster with the default sidecar resources")
		ensureAdminPasswordSecret(ctx, cl, ns.Name, clusterName)
		Expect(cl.Create(ctx, newPgDoorman(ns.Name, configName, clusterName))).To(Succeed())
		c := newCluster(ns.Name, clusterName, configName)
		Expect(cl.Create(ctx, c)).To(Succeed())
		Eventually(func(g Gomega) {
			var current cnpgv1.Cluster
			g.Expect(cl.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: clusterName}, &current)).To(Succeed())
			g.Expect(cluster.IsReady(current)).To(BeTrue())
		}).WithTimeout(10 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
		podName := getPodName(ctx, cl, ns.Name, clusterName)
		before := sidecarStatus(getPod(ctx, podName)).RestartCount

		By("starting a client pod")
		image := ""
		for _, c := range getPod(ctx, podName).Spec.Containers {
			if c.Name == "postgres" {
				image = c.Image
			}
		}
		Expect(cl.Create(ctx, newPsqlClientPod(ns.Name, clientName, clusterName, image))).To(Succeed())
		Eventually(func(g Gomega) {
			_, err := exec(ctx, clientName, "psql", "printf '\\\\sleep 5 s\\nSELECT repeat(md5(random()::text), 30);\\n' > /tmp/load.sql")
			g.Expect(err).NotTo(HaveOccurred())
		}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())

		limit := sidecarMemoryLimit(getPod(ctx, podName))
		// A few connections stay free for pgbench itself.
		clients := v1alpha1.DefaultMaxConnections - 10
		By(fmt.Sprintf("connecting %d clients", clients))
		_, err := exec(ctx, clientName, "psql", fmt.Sprintf(
			"PGCONNECT_TIMEOUT=60 pgbench -n -h %s.%s.svc -U app -c %d -j 8 -T 600 -f /tmp/load.sql app >/tmp/pgbench.log 2>&1 & echo $! >/tmp/pid",
			poolerServiceName(clusterName), ns.Name, clients))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			out, err := exec(ctx, clientName, "psql", "cat /proc/net/tcp /proc/net/tcp6 | awk '$4==\"01\"' | wc -l")
			g.Expect(err).NotTo(HaveOccurred())
			n, err := strconv.Atoi(strings.TrimSpace(out))
			g.Expect(err).NotTo(HaveOccurred())
			log, _ := exec(ctx, clientName, "psql", "tail -5 /tmp/pgbench.log")
			g.Expect(n).To(BeNumerically(">=", clients), log)
		}).WithTimeout(4 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
		time.Sleep(20 * time.Second)

		out, err := exec(ctx, podName, "pg-doorman", "cat /sys/fs/cgroup/memory.peak")
		Expect(err).NotTo(HaveOccurred())
		peak, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
		Expect(err).NotTo(HaveOccurred())
		GinkgoWriter.Printf("%d clients: peak %d of %d bytes\n", clients, peak, limit)
		// The query buffers of pg_doorman must still fit.
		const queryBuffers = 256 << 20
		Expect(peak+queryBuffers).To(BeNumerically("<", limit))
		Expect(sidecarStatus(getPod(ctx, podName)).RestartCount).To(Equal(before))
	})
})
