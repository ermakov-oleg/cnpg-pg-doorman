//go:build e2e

package pooler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	cnpgv1 "github.com/cloudnative-pg/api/pkg/api/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"

	internalClient "github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/client"
	"github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/cluster"
	"github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/command"
	"github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/namespace"
)

// go test runs in the directory of the suite, test/e2e.
const rehearsalDir = "../../examples/rehearsal/"

// readManifests decodes every document of a YAML file.
func readManifests(path string) ([]*unstructured.Unstructured, error) {
	f, err := os.Open(path) //nolint:gosec // fixed paths in the repository
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var objects []*unstructured.Unstructured
	decoder := yaml.NewYAMLOrJSONDecoder(f, 4096)
	for {
		obj := &unstructured.Unstructured{}
		if err := decoder.Decode(obj); errors.Is(err, io.EOF) {
			return objects, nil
		} else if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if len(obj.Object) > 0 {
			objects = append(objects, obj)
		}
	}
}

// loadSummary returns the number after key= in a summary line of load.sh.
func loadSummary(line, key string) float64 {
	GinkgoHelper()
	for _, field := range strings.Fields(line) {
		if value, ok := strings.CutPrefix(field, key+"="); ok {
			n, err := strconv.ParseFloat(value, 64)
			Expect(err).NotTo(HaveOccurred(), line)
			return n
		}
	}
	Fail(key + " is not in: " + line)
	return 0
}

// Follows docs/rehearsal.md with the manifests the document uses.
var _ = Describe("staging rehearsal", Serial, Label("operations"), func() {
	const clusterName = "rehearsal"

	It("should shift load to the pooler and back", func(ctx SpecContext) {
		cl, clientset, restConfig, err := internalClient.NewClient()
		Expect(err).NotTo(HaveOccurred())
		ns, err := namespace.CreateUniqueNamespace(ctx, cl, "rehearsal")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) { _ = cl.Delete(ctx, ns) })

		By("applying the manifests of the document")
		for _, file := range []string{"cluster.yaml", "load.yaml"} {
			objects, err := readManifests(rehearsalDir + file)
			Expect(err).NotTo(HaveOccurred())
			Expect(objects).NotTo(BeEmpty())
			for _, obj := range objects {
				obj.SetNamespace(ns.Name)
				Expect(cl.Create(ctx, obj)).To(Succeed())
			}
		}
		Eventually(func(g Gomega) {
			var c cnpgv1.Cluster
			g.Expect(cl.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: clusterName}, &c)).To(Succeed())
			g.Expect(cluster.IsReady(c)).To(BeTrue())
		}).WithTimeout(10 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

		scale := func(ctx context.Context, name string, replicas int32) {
			GinkgoHelper()
			deployments := clientset.AppsV1().Deployments(ns.Name)
			Eventually(func(g Gomega) {
				s, err := deployments.GetScale(ctx, name, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred())
				s.Spec.Replicas = replicas
				_, err = deployments.UpdateScale(ctx, name, s, metav1.UpdateOptions{})
				g.Expect(err).NotTo(HaveOccurred())
			}).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Succeed())
			Eventually(func(g Gomega) {
				d, err := deployments.Get(ctx, name, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(d.Status.ObservedGeneration).To(BeNumerically(">=", d.Generation))
				g.Expect(d.Status.Replicas).To(Equal(replicas))
				g.Expect(d.Status.AvailableReplicas).To(Equal(replicas))
				pods, err := clientset.CoreV1().Pods(ns.Name).List(ctx, metav1.ListOptions{LabelSelector: "app=" + name})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(pods.Items).To(HaveLen(int(replicas)))
			}).WithTimeout(3 * time.Minute).WithPolling(time.Second).Should(Succeed())
		}
		pods := func(ctx context.Context, name string) []corev1.Pod {
			GinkgoHelper()
			list, err := clientset.CoreV1().Pods(ns.Name).List(ctx, metav1.ListOptions{LabelSelector: "app=" + name})
			Expect(err).NotTo(HaveOccurred())
			return list.Items
		}
		run := func(ctx context.Context, host, script string) string {
			GinkgoHelper()
			stdout, stderr, err := command.ExecuteInContainer(ctx, clientset, restConfig,
				command.ContainerLocator{NamespaceName: ns.Name, PodName: "load-client", ContainerName: "load"},
				nil, []string{"env", "PGHOST=" + host, "bash", "-c", script})
			Expect(err).NotTo(HaveOccurred(), stdout+stderr)
			return strings.TrimSpace(stdout)
		}
		// summaries checks and prints every line the pods of a Deployment logged.
		summaries := func(ctx context.Context, deployment string) {
			GinkgoHelper()
			for _, pod := range pods(ctx, deployment) {
				log, err := clientset.CoreV1().Pods(ns.Name).GetLogs(pod.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
				Expect(err).NotTo(HaveOccurred())
				lines := strings.Split(strings.TrimSpace(string(log)), "\n")
				for _, line := range lines {
					GinkgoWriter.Printf("%s: %s\n", pod.Name, line)
					Expect(line).To(HavePrefix("host="))
					Expect(loadSummary(line, "status")).To(BeZero(), line)
					Expect(loadSummary(line, "failed")).To(BeZero(), line)
				}
			}
		}

		By("creating synthetic data")
		Eventually(func(g Gomega) {
			var pod corev1.Pod
			g.Expect(cl.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: "load-client"}, &pod)).To(Succeed())
			g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning))
		}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
		const direct, pooler = "rehearsal-rw", "rehearsal-doorman-rw"
		run(ctx, direct, "pgbench -i -s 10 -q 2>&1")

		By("logging in and writing through both Services")
		for _, host := range []string{direct, pooler} {
			out := run(ctx, host, "psql -X -tAc 'CREATE TABLE IF NOT EXISTS smoke (at timestamptz)' "+
				"-c 'INSERT INTO smoke VALUES (now()) RETURNING pg_is_in_recovery()'")
			Expect(strings.Fields(out)).To(ContainElement("f"), out)
		}

		By("measuring steady load and a reconnect burst on both paths")
		for _, args := range []string{"30", "15 -C"} {
			for _, host := range []string{direct, pooler} {
				line := run(ctx, host, "bash /load/load.sh "+args)
				GinkgoWriter.Printf("load.sh %s: %s\n", args, line)
				Expect(loadSummary(line, "failed")).To(BeZero())
				Expect(loadSummary(line, "aborted")).To(BeZero())
				Expect(loadSummary(line, "transactions")).To(BeNumerically(">", 0))
			}
		}

		By("sending all load directly")
		scale(ctx, "load-direct", 4)
		time.Sleep(25 * time.Second)

		By("moving a quarter of the load to the pooler")
		start := time.Now()
		scale(ctx, "load-pooler", 1)
		scale(ctx, "load-direct", 3)
		GinkgoWriter.Printf("shifted in %s\n", time.Since(start).Round(time.Second))
		time.Sleep(35 * time.Second)
		summaries(ctx, "load-pooler")
		summaries(ctx, "load-direct")

		By("moving everything back")
		start = time.Now()
		scale(ctx, "load-direct", 4)
		scale(ctx, "load-pooler", 0)
		GinkgoWriter.Printf("moved back in %s\n", time.Since(start).Round(time.Second))
		time.Sleep(25 * time.Second)
		summaries(ctx, "load-direct")
	})
})
