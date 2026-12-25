//go:build e2e

package pooler

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	cnpgv1 "github.com/cloudnative-pg/api/pkg/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	internalClient "github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/client"
	"github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/cluster"
	"github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/command"
	"github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/namespace"
)

const (
	pluginNamespace  = "cnpg-system"
	pluginDeployment = "pg-doorman"
	// pluginImageCurrent and pluginImageNext serve the same plugin code but a
	// content-distinct pg_doorman binary (see build-plugin-next-image), so
	// switching between them re-renders binary.json without any pod spec change.
	pluginImageCurrent = "pg-doorman-plugin:testing"
	pluginImageNext    = "pg-doorman-plugin:testing-next"
	// wrapperHealthPort serves the wrapper's own /metrics next to /healthz.
	wrapperHealthPort = 8081
)

// setPluginImage points the plugin Deployment at image and waits for the
// rollout to finish.
func setPluginImage(ctx SpecContext, cl client.Client, image string) {
	By("setting plugin Deployment image to " + image)
	updatePlugin(ctx, cl, func(c *corev1.Container) { c.Image = image })
}

// setDefaultSidecarImage overrides the plugin-wide SIDECAR_IMAGE; an empty
// image restores the value from the plugin Secret.
func setDefaultSidecarImage(ctx SpecContext, cl client.Client, image string) {
	By("setting the default sidecar image to " + image)
	updatePlugin(ctx, cl, func(c *corev1.Container) {
		for i := range c.Env {
			if c.Env[i].Name != "SIDECAR_IMAGE" {
				continue
			}
			c.Env[i].Value, c.Env[i].ValueFrom = image, nil
			if image == "" {
				c.Env[i].ValueFrom = &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: pluginDeployment},
					Key:                  "SIDECAR_IMAGE",
				}}
			}
		}
	})
}

// updatePlugin changes the plugin container and waits for the rollout.
func updatePlugin(ctx SpecContext, cl client.Client, mutate func(*corev1.Container)) {
	GinkgoHelper()
	key := types.NamespacedName{Name: pluginDeployment, Namespace: pluginNamespace}
	var generation int64
	Eventually(func(g Gomega) {
		var deploy appsv1.Deployment
		g.Expect(cl.Get(ctx, key, &deploy)).To(Succeed())
		mutate(&deploy.Spec.Template.Spec.Containers[0])
		g.Expect(cl.Update(ctx, &deploy)).To(Succeed())
		generation = deploy.Generation
	}).WithTimeout(1 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())

	By("waiting for the plugin rollout to complete")
	Eventually(func(g Gomega) {
		var deploy appsv1.Deployment
		g.Expect(cl.Get(ctx, key, &deploy)).To(Succeed())
		g.Expect(deploy.Status.ObservedGeneration).To(BeNumerically(">=", generation))
		var replicas int32 = 1
		if deploy.Spec.Replicas != nil {
			replicas = *deploy.Spec.Replicas
		}
		// Same conditions as `kubectl rollout status`: updatedReplicas alone
		// counts pods that are not ready yet, and total replicas must be back
		// to spec so no old-image pod is still serving.
		g.Expect(deploy.Status.UpdatedReplicas).To(Equal(replicas))
		g.Expect(deploy.Status.Replicas).To(Equal(replicas))
		g.Expect(deploy.Status.AvailableReplicas).To(Equal(replicas))
	}).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
}

// runtimeBinarySHA returns the sha256 of the pg_doorman the wrapper actually runs.
func runtimeBinarySHA(
	ctx SpecContext,
	clientset *kubernetes.Clientset,
	restConfig *rest.Config,
	ns, podName string,
) string {
	stdout, stderr, err := command.ExecuteInContainer(ctx, clientset, restConfig,
		command.ContainerLocator{
			NamespaceName: ns,
			PodName:       podName,
			ContainerName: "pg-doorman",
		},
		nil,
		[]string{"sh", "-c", "sha256sum /tmp/bin/pg_doorman | cut -d' ' -f1"},
	)
	Expect(err).NotTo(HaveOccurred(), "sha256sum failed: "+stderr)
	sha := strings.TrimSpace(stdout)
	Expect(sha).NotTo(BeEmpty())
	return sha
}

// getWrapperLogs keeps only the wrapper's own JSON lines: the sidecar log is
// dominated by pg_doorman output, which Gomega truncates away on failure.
func getWrapperLogs(
	ctx SpecContext,
	clientset *kubernetes.Clientset,
	ns, podName string,
) string {
	var lines []string
	for _, line := range strings.Split(getSidecarLogs(ctx, clientset, ns, podName), "\n") {
		if strings.HasPrefix(line, "{") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// wrapperMetrics scrapes the wrapper metrics endpoint from the postgres
// container: the sidecar image has no HTTP client, so use bash /dev/tcp.
func wrapperMetrics(
	ctx SpecContext,
	clientset *kubernetes.Clientset,
	restConfig *rest.Config,
	ns, podName string,
) (string, error) {
	stdout, _, err := command.ExecuteInContainer(ctx, clientset, restConfig,
		command.ContainerLocator{
			NamespaceName: ns,
			PodName:       podName,
			ContainerName: "postgres",
		},
		nil,
		[]string{"bash", "-c", fmt.Sprintf(
			`exec 3<>/dev/tcp/localhost/%d; printf "GET /metrics HTTP/1.0\r\nHost: localhost\r\n\r\n" >&3; cat <&3`,
			wrapperHealthPort)},
	)
	return stdout, err
}

// metricValue extracts the value of the first sample whose line starts with
// the given metric name and labels.
func metricValue(body, sample string) (float64, bool) {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, sample) {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		value, err := strconv.ParseFloat(fields[len(fields)-1], 64)
		if err != nil {
			continue
		}
		return value, true
	}
	return 0, false
}

// initContainerRestartCount returns the restart count of the named sidecar,
// which is injected as a restartable init container.
func initContainerRestartCount(pod *corev1.Pod, name string) int32 {
	for _, status := range pod.Status.InitContainerStatuses {
		if status.Name == name {
			return status.RestartCount
		}
	}
	Fail("no init container status for " + name)
	return 0
}

// The scenarios below mutate the shared plugin Deployment, so they run
// ordered and serially, and AfterAll restores the original image.
var _ = Describe("in-place binary upgrade", Ordered, Serial, Label("operations"), func() {
	const (
		configName  = "cr-upgrade"
		clusterName = "test-upgrade"
	)

	var (
		ns         *corev1.Namespace
		cl         client.Client
		clientset  *kubernetes.Clientset
		restConfig *rest.Config
		podName    string
		password   string
		// upgradedSHA is the digest installed by the live upgrade; the pod
		// recreated later must converge on the same one.
		upgradedSHA string
	)

	BeforeAll(func(ctx SpecContext) {
		var err error
		cl, clientset, restConfig, err = internalClient.NewClient()
		Expect(err).NotTo(HaveOccurred())
		ns, err = namespace.CreateUniqueNamespace(ctx, cl, "upgrade")
		Expect(err).NotTo(HaveOccurred())

		By("creating admin password Secret and PgDoorman CR")
		ensureAdminPasswordSecret(ctx, cl, ns.Name, clusterName)
		Expect(cl.Create(ctx, newPgDoorman(ns.Name, configName, clusterName))).To(Succeed())

		By("creating Cluster opted into in-place upgrades")
		Expect(cl.Create(ctx, newClusterWithInPlaceUpgrades(ns.Name, clusterName, configName))).To(Succeed())

		By("waiting for cluster to be ready")
		Eventually(func(g Gomega) {
			var current cnpgv1.Cluster
			g.Expect(cl.Get(ctx, types.NamespacedName{
				Name: clusterName, Namespace: ns.Name,
			}, &current)).To(Succeed())
			g.Expect(cluster.IsReady(current)).To(BeTrue())
		}).WithTimeout(10 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())

		podName = getPodName(ctx, cl, ns.Name, clusterName)
		password = getAppPassword(ctx, cl, ns.Name, clusterName)

		By("verifying the pooler serves traffic before the upgrade")
		Eventually(func(g Gomega) {
			stdout, _, err := psqlViaPooler(ctx, clientset, restConfig, ns.Name, podName, password, "app", "app", "SELECT 1")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(stdout).To(ContainSubstring("1"))
		}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	})

	AfterAll(func(ctx SpecContext) {
		if cl != nil {
			setPluginImage(ctx, cl, pluginImageCurrent)
		}
		if ns != nil {
			_ = cl.Delete(ctx, ns)
		}
	})

	It("should upgrade pg_doorman in place when the plugin publishes a new binary", func(ctx SpecContext) {
		By("recording the pre-upgrade pod facts")
		var podBefore corev1.Pod
		Expect(cl.Get(ctx, types.NamespacedName{Name: podName, Namespace: ns.Name}, &podBefore)).To(Succeed())
		uidBefore := podBefore.UID
		restartsBefore := initContainerRestartCount(&podBefore, "pg-doorman")
		shaBefore := runtimeBinarySHA(ctx, clientset, restConfig, ns.Name, podName)

		By("keeping a TLS client busy during the upgrade")
		clientCtx, stopClient := context.WithTimeout(ctx, 10*time.Minute)
		defer stopClient()
		clientDone := make(chan string, 1)
		go func() {
			defer GinkgoRecover()
			script := fmt.Sprintf("while echo 'SELECT 1;'; do sleep 1; done | "+
				"PGPASSWORD='%s' psql 'host=127.0.0.1 port=6432 user=app dbname=app sslmode=require' -qtA 2>&1 >/dev/null", password)
			stdout, _, _ := command.ExecuteInContainer(clientCtx, clientset, restConfig,
				command.ContainerLocator{NamespaceName: ns.Name, PodName: podName, ContainerName: "postgres"},
				nil, []string{"sh", "-c", script})
			clientDone <- stdout
		}()

		setPluginImage(ctx, cl, pluginImageNext)

		By("waiting for the wrapper to install the binary and restart pg_doorman")
		Eventually(func() string {
			return getWrapperLogs(ctx, clientset, ns.Name, podName)
		}).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).Should(
			And(
				ContainSubstring("new pg_doorman binary installed"),
				ContainSubstring("pg_doorman stopped for a planned restart"),
			),
		)

		By("verifying the client was disconnected and does not hang")
		var clientError string
		Eventually(clientDone).WithTimeout(30 * time.Second).Should(Receive(&clientError))
		Expect(clientError).To(ContainSubstring("connection to server was lost"))

		By("verifying the pod was neither replaced nor restarted")
		var podAfter corev1.Pod
		Expect(cl.Get(ctx, types.NamespacedName{Name: podName, Namespace: ns.Name}, &podAfter)).To(Succeed())
		Expect(podAfter.UID).To(Equal(uidBefore))
		Expect(initContainerRestartCount(&podAfter, "pg-doorman")).To(Equal(restartsBefore))

		By("verifying the runtime binary was replaced")
		upgradedSHA = runtimeBinarySHA(ctx, clientset, restConfig, ns.Name, podName)
		Expect(upgradedSHA).NotTo(Equal(shaBefore))

		By("verifying the pooler still serves traffic on the new binary")
		Eventually(func(g Gomega) {
			stdout, _, err := psqlViaPooler(ctx, clientset, restConfig, ns.Name, podName, password, "app", "app", "SELECT 1")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(stdout).To(ContainSubstring("1"))
		}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

		By("verifying the wrapper counted a successful upgrade")
		Eventually(func(g Gomega) {
			body, err := wrapperMetrics(ctx, clientset, restConfig, ns.Name, podName)
			g.Expect(err).NotTo(HaveOccurred())
			value, found := metricValue(body, `pg_doorman_wrapper_binary_upgrades_total{result="success"}`)
			g.Expect(found).To(BeTrue(), "success sample not found in wrapper metrics: "+body)
			g.Expect(value).To(BeNumerically(">=", 1))
		}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	})

	It("should install the desired binary at startup after the pod is recreated", func(ctx SpecContext) {
		Expect(upgradedSHA).NotTo(BeEmpty(), "live upgrade scenario must run first")

		By("deleting the cluster pod")
		var podBefore corev1.Pod
		Expect(cl.Get(ctx, types.NamespacedName{Name: podName, Namespace: ns.Name}, &podBefore)).To(Succeed())
		uidBefore := podBefore.UID
		Expect(cl.Delete(ctx, &podBefore)).To(Succeed())

		By("waiting for the replacement pod")
		Eventually(func(g Gomega) {
			name := getPodName(ctx, cl, ns.Name, clusterName)
			var pod corev1.Pod
			g.Expect(cl.Get(ctx, types.NamespacedName{Name: name, Namespace: ns.Name}, &pod)).To(Succeed())
			g.Expect(pod.UID).NotTo(Equal(uidBefore))
			podName = name
		}).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

		By("waiting for the cluster to be ready again")
		Eventually(func(g Gomega) {
			var current cnpgv1.Cluster
			g.Expect(cl.Get(ctx, types.NamespacedName{
				Name: clusterName, Namespace: ns.Name,
			}, &current)).To(Succeed())
			g.Expect(cluster.IsReady(current)).To(BeTrue())
		}).WithTimeout(10 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())

		By("verifying the wrapper synced the binary before starting pg_doorman")
		Eventually(func() string {
			return getWrapperLogs(ctx, clientset, ns.Name, podName)
		}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(
			ContainSubstring("desired pg_doorman binary installed before start"),
		)

		By("verifying the runtime binary matches the one delivered by the live upgrade")
		Expect(runtimeBinarySHA(ctx, clientset, restConfig, ns.Name, podName)).To(Equal(upgradedSHA))

		By("verifying the pooler serves traffic on the recreated pod")
		Eventually(func(g Gomega) {
			stdout, _, err := psqlViaPooler(ctx, clientset, restConfig, ns.Name, podName, password, "app", "app", "SELECT 1")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(stdout).To(ContainSubstring("1"))
		}).WithTimeout(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	})
})

// Changes the shared plugin Deployment, so it runs serially.
var _ = Describe("staged sidecar rollout", Serial, Label("operations"), func() {
	const (
		sidecarImageCurrent = "pg-doorman-wrapper:testing"
		sidecarImageNext    = "pg-doorman-wrapper:testing-next"
	)

	It("should upgrade the plugin, one cluster and then the others", func(ctx SpecContext) {
		cl, _, _, err := internalClient.NewClient()
		Expect(err).NotTo(HaveOccurred())
		ns, err := namespace.CreateUniqueNamespace(ctx, cl, "staged")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) {
			_ = cl.Delete(ctx, ns)
			setPluginImage(ctx, cl, pluginImageCurrent)
			setDefaultSidecarImage(ctx, cl, "")
		})

		const canary, other = "canary", "other"
		clusters := []string{canary, other}
		for _, name := range clusters {
			cr := newPgDoorman(ns.Name, "cr-"+name, name)
			// The admin password Secret is labeled for a single cluster.
			cr.Spec.General.AdminPasswordSecretRef = nil
			Expect(cl.Create(ctx, cr)).To(Succeed())
			Expect(cl.Create(ctx, newCluster(ns.Name, name, "cr-"+name))).To(Succeed())
		}
		waitReady := func(name string) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				var current cnpgv1.Cluster
				g.Expect(cl.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: name}, &current)).To(Succeed())
				g.Expect(cluster.IsReady(current)).To(BeTrue())
			}).WithTimeout(10 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
		}
		updateCluster := func(name string, mutate func(*cnpgv1.Cluster)) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				var current cnpgv1.Cluster
				g.Expect(cl.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: name}, &current)).To(Succeed())
				mutate(&current)
				g.Expect(cl.Update(ctx, &current)).To(Succeed())
			}).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())
		}
		setSidecarImage := func(name, image string) {
			GinkgoHelper()
			updateCluster(name, func(c *cnpgv1.Cluster) {
				if image == "" {
					delete(c.Spec.Plugins[0].Parameters, "sidecarImage")
					return
				}
				c.Spec.Plugins[0].Parameters["sidecarImage"] = image
			})
		}
		// CNPG compares the pod specs on its next reconcile of each cluster.
		reconciles := 0
		reconcileAll := func() {
			GinkgoHelper()
			reconciles++
			for _, name := range clusters {
				updateCluster(name, func(c *cnpgv1.Cluster) {
					if c.Annotations == nil {
						c.Annotations = map[string]string{}
					}
					c.Annotations["e2e/reconcile"] = strconv.Itoa(reconciles)
				})
			}
		}

		uids := map[string]types.UID{}
		instance := func(g Gomega, name string) (types.UID, string) {
			var pod corev1.Pod
			g.Expect(cl.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: name + "-1"}, &pod)).To(Succeed())
			for _, c := range pod.Spec.InitContainers {
				if c.Name == "pg-doorman" {
					return pod.UID, c.Image
				}
			}
			return pod.UID, ""
		}
		expectReplaced := func(name, image string) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				uid, got := instance(g, name)
				g.Expect(uid).NotTo(Equal(uids[name]))
				g.Expect(got).To(Equal(image))
			}).WithTimeout(5 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
			waitReady(name)
			uids[name], _ = instance(Default, name)
		}
		expectKept := func(names ...string) {
			GinkgoHelper()
			Consistently(func(g Gomega) {
				for _, name := range names {
					uid, _ := instance(g, name)
					g.Expect(uid).To(Equal(uids[name]), name)
				}
			}).WithTimeout(30 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
		}

		for _, name := range clusters {
			waitReady(name)
			uid, image := instance(Default, name)
			Expect(image).To(Equal(sidecarImageCurrent))
			uids[name] = uid
		}

		By("upgrading the plugin with the same default sidecar: no pod is replaced")
		setPluginImage(ctx, cl, pluginImageNext)
		reconcileAll()
		expectKept(clusters...)

		By("trying the new sidecar in one cluster")
		setSidecarImage(canary, sidecarImageNext)
		expectReplaced(canary, sidecarImageNext)
		expectKept(other)

		By("changing the default: only the other cluster is updated")
		setDefaultSidecarImage(ctx, cl, sidecarImageNext)
		reconcileAll()
		expectReplaced(other, sidecarImageNext)
		setSidecarImage(canary, "")
		expectKept(canary)

		By("rolling back one cluster")
		setSidecarImage(other, sidecarImageCurrent)
		expectReplaced(other, sidecarImageCurrent)
		expectKept(canary)
	})
})
