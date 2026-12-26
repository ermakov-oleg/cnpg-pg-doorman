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
	corev1 "k8s.io/api/core/v1"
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

const (
	failoverClient = "failover-client"

	// probeScript opens a new connection for every write, until /tmp/stop
	// exists: probe.sh <name> <host>. Lines are "<unix ms> ok|err <message>".
	probeScript = `while [ ! -e /tmp/stop ]; do
  t=$(date +%s%3N)
  if timeout 5 psql -X -q -h "$2" -U app -d app -c "INSERT INTO probe(via) VALUES ('$1')" >/dev/null 2>"/tmp/$1.err"
  then echo "$t ok"; else echo "$t err $(head -1 "/tmp/$1.err")"; fi >>"/tmp/$1.log"
  sleep 0.2
done
`
	// sessionScript keeps one session open: session.sh <host>. The session ends
	// when the server closes it, the query itself works on a replica too.
	sessionScript = `(while :; do echo 'SELECT pg_is_in_recovery();'; sleep 0.5; done) |
  psql -X -A -t -v ON_ERROR_STOP=1 -h "$1" -U app -d app >/tmp/session.out 2>/tmp/session.err
date +%s%3N >/tmp/session.end
`
)

// probeResult summarizes one probe log.
type probeResult struct {
	ok, errors int
	// interruption is the longest time between two successful writes.
	interruption time.Duration
	lastOK       time.Time
	lastError    string
}

func parseProbe(log string) probeResult {
	var r probeResult
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		fields := strings.SplitN(line, " ", 3)
		if len(fields) < 2 {
			continue
		}
		ms, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			continue
		}
		if fields[1] != "ok" {
			r.errors++
			r.lastError = line
			continue
		}
		at := time.UnixMilli(ms)
		if !r.lastOK.IsZero() {
			r.interruption = max(r.interruption, at.Sub(r.lastOK))
		}
		r.lastOK = at
		r.ok++
	}
	return r
}

var _ = Describe("pg_doorman failover through the Service", Serial, Label("operations"), func() {
	const clusterName, configName = "test-switch", "cr-switch"
	var (
		ns         *corev1.Namespace
		cl         client.Client
		clientset  *kubernetes.Clientset
		restConfig *rest.Config
	)

	clientExec := func(ctx context.Context, script string) (string, error) {
		stdout, stderr, err := command.ExecuteInContainer(ctx, clientset, restConfig,
			command.ContainerLocator{NamespaceName: ns.Name, PodName: failoverClient, ContainerName: "psql"},
			nil, []string{"bash", "-c", script})
		if err != nil {
			return stdout, fmt.Errorf("%w: %s", err, stderr)
		}
		return stdout, nil
	}
	getCluster := func(ctx context.Context) *cnpgv1.Cluster {
		GinkgoHelper()
		var c cnpgv1.Cluster
		Expect(cl.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: clusterName}, &c)).To(Succeed())
		return &c
	}
	waitReady := func(ctx context.Context) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			c := getCluster(ctx)
			g.Expect(cluster.IsReady(*c)).To(BeTrue())
			g.Expect(c.Status.CurrentPrimary).To(Equal(c.Status.TargetPrimary))
		}).WithTimeout(15 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	}
	waitNewPrimary := func(ctx context.Context, old string) {
		GinkgoHelper()
		Eventually(func() string { return getCluster(ctx).Status.CurrentPrimary }).
			WithTimeout(5*time.Minute).WithPolling(time.Second).ShouldNot(Or(Equal(old), BeEmpty()))
	}
	poolerHost := func() string { return poolerServiceName(clusterName) + "." + ns.Name + ".svc" }
	directHost := func() string { return clusterName + "-rw." + ns.Name + ".svc" }
	forceDelete := func(ctx context.Context, pod string) {
		GinkgoHelper()
		Expect(clientset.CoreV1().Pods(ns.Name).Delete(ctx, pod,
			metav1.DeleteOptions{GracePeriodSeconds: ptr.To(int64(0))})).To(Succeed())
	}

	BeforeEach(func(ctx SpecContext) {
		var err error
		cl, clientset, restConfig, err = internalClient.NewClient()
		Expect(err).NotTo(HaveOccurred())
		ns, err = namespace.CreateUniqueNamespace(ctx, cl, "failover")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) { _ = cl.Delete(ctx, ns) })

		By("creating a cluster with two instances")
		ensureAdminPasswordSecret(ctx, cl, ns.Name, clusterName)
		Expect(cl.Create(ctx, newPgDoorman(ns.Name, configName, clusterName))).To(Succeed())
		Expect(cl.Create(ctx, newClusterWithInstances(ns.Name, clusterName, configName, 2))).To(Succeed())
		waitReady(ctx)

		By("starting a client pod")
		var pod corev1.Pod
		Expect(cl.Get(ctx, types.NamespacedName{
			Namespace: ns.Name, Name: getCluster(ctx).Status.CurrentPrimary,
		}, &pod)).To(Succeed())
		image := ""
		for _, c := range pod.Spec.Containers {
			if c.Name == "postgres" {
				image = c.Image
			}
		}
		Expect(cl.Create(ctx, newPsqlClientPod(ns.Name, failoverClient, clusterName, image))).To(Succeed())
		Eventually(func() error {
			_, err := clientExec(ctx, fmt.Sprintf(
				"psql -X -h %s -U app -d app -c 'CREATE TABLE IF NOT EXISTS probe (id bigserial, via text)'",
				poolerHost()))
			return err
		}).WithTimeout(3 * time.Minute).WithPolling(3 * time.Second).Should(Succeed())
		for name, script := range map[string]string{"probe": probeScript, "session": sessionScript} {
			_, err := clientExec(ctx, fmt.Sprintf("cat >/tmp/%s.sh <<'EOF'\n%sEOF", name, script))
			Expect(err).NotTo(HaveOccurred())
		}
	})

	// measure runs both probes and a long-lived pooler session around disrupt.
	measure := func(ctx context.Context, disrupt func(oldPrimary string)) (pooler, direct probeResult) {
		GinkgoHelper()
		_, err := clientExec(ctx, fmt.Sprintf(`rm -f /tmp/stop /tmp/*.log /tmp/session.*[!h]
export PGCONNECT_TIMEOUT=2
nohup bash /tmp/probe.sh pooler %[1]s >/dev/null 2>&1 &
nohup bash /tmp/probe.sh direct %[2]s >/dev/null 2>&1 &
nohup bash /tmp/session.sh %[1]s >/dev/null 2>&1 &`, poolerHost(), directHost()))
		Expect(err).NotTo(HaveOccurred())
		time.Sleep(10 * time.Second)
		out, err := clientExec(ctx, "cat /tmp/session.out")
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Fields(out)).To(And(Not(BeEmpty()), HaveEach("f")), "the session starts on the primary")

		oldPrimary := getCluster(ctx).Status.CurrentPrimary
		start := time.Now()
		disrupt(oldPrimary)
		waitNewPrimary(ctx, oldPrimary)
		GinkgoWriter.Printf("new primary after %s\n", time.Since(start).Round(time.Second))

		By("waiting for the old session to be closed")
		Eventually(func() error {
			_, err := clientExec(ctx, "cat /tmp/session.end")
			return err
		}).WithTimeout(4 * time.Minute).WithPolling(time.Second).Should(Succeed())
		out, err = clientExec(ctx, "cat /tmp/session.end; grep -c t /tmp/session.out || true; cat /tmp/session.err")
		Expect(err).NotTo(HaveOccurred())
		GinkgoWriter.Printf("session closed about %s after the start; end, reads from the demoted instance, error:\n%s\n",
			time.Since(start).Round(time.Second), out)

		waitReady(ctx)
		By("waiting for new writes through both Services")
		read := func(name string) probeResult {
			GinkgoHelper()
			out, err := clientExec(ctx, "cat /tmp/"+name+".log")
			Expect(err).NotTo(HaveOccurred())
			return parseProbe(out)
		}
		recovered := time.Now()
		for _, name := range []string{"pooler", "direct"} {
			Eventually(func(g Gomega) {
				r := read(name)
				g.Expect(r.lastOK).To(BeTemporally(">", recovered), name+": "+r.lastError)
			}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
		}
		_, err = clientExec(ctx, "touch /tmp/stop; sleep 6")
		Expect(err).NotTo(HaveOccurred())

		pooler, direct = read("pooler"), read("direct")
		GinkgoWriter.Printf("pooler: interruption %s, %d writes, %d errors, last: %s\n",
			pooler.interruption, pooler.ok, pooler.errors, pooler.lastError)
		GinkgoWriter.Printf("direct: interruption %s, %d writes, %d errors, last: %s\n",
			direct.interruption, direct.ok, direct.errors, direct.lastError)

		out, err = clientExec(ctx, fmt.Sprintf(
			"psql -X -h %s -U app -d app -tAc 'SELECT pg_is_in_recovery()'", poolerHost()))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).To(Equal("f"), "new sessions must reach the primary")
		Expect(pooler.interruption).To(BeNumerically("<=", direct.interruption+30*time.Second),
			"the pooler must not make the interruption much longer")
		return pooler, direct
	}
	written := func(ctx context.Context, via string) int {
		GinkgoHelper()
		out, err := clientExec(ctx, fmt.Sprintf(
			"psql -X -h %s -U app -d app -tAc \"SELECT count(*) FROM probe WHERE via = '%s'\"", directHost(), via))
		Expect(err).NotTo(HaveOccurred())
		n, err := strconv.Atoi(strings.TrimSpace(out))
		Expect(err).NotTo(HaveOccurred())
		return n
	}

	It("should move clients to the new primary on a switchover and on a pod loss", func(ctx SpecContext) {
		By("switching over")
		pooler, direct := measure(ctx, func(oldPrimary string) {
			replica, found := getPodNameByRole(ctx, cl, ns.Name, clusterName, "replica")
			Expect(found).To(BeTrue())
			Expect(replica).NotTo(Equal(oldPrimary))
			// The same status change as `kubectl cnpg promote`.
			Eventually(func(g Gomega) {
				c := getCluster(ctx)
				c.Status.TargetPrimary = replica
				c.Status.TargetPrimaryTimestamp = time.Now().UTC().Format(metav1.RFC3339Micro)
				c.Status.Phase = cnpgv1.PhaseSwitchover
				c.Status.PhaseReason = "Switching over to " + replica
				g.Expect(cl.Status().Update(ctx, c)).To(Succeed())
			}).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Succeed())
		})
		Expect(written(ctx, "pooler")).To(BeNumerically(">=", pooler.ok), "acknowledged writes must survive a switchover")
		Expect(written(ctx, "direct")).To(BeNumerically(">=", direct.ok))

		By("losing the primary pod")
		measure(ctx, func(oldPrimary string) { forceDelete(ctx, oldPrimary) })
	})

	It("should keep serving without the plugin and fail over when it is back", func(ctx SpecContext) {
		scale := func(ctx context.Context, replicas int32) {
			GinkgoHelper()
			deployments := clientset.AppsV1().Deployments(pluginNamespace)
			Eventually(func(g Gomega) {
				s, err := deployments.GetScale(ctx, pluginDeployment, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred())
				s.Spec.Replicas = replicas
				_, err = deployments.UpdateScale(ctx, pluginDeployment, s, metav1.UpdateOptions{})
				g.Expect(err).NotTo(HaveOccurred())
			}).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Succeed())
			Eventually(func(g Gomega) {
				d, err := deployments.Get(ctx, pluginDeployment, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(d.Status.ObservedGeneration).To(BeNumerically(">=", d.Generation))
				g.Expect(d.Status.Replicas).To(Equal(replicas))
				g.Expect(d.Status.AvailableReplicas).To(Equal(replicas))
			}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
		}
		deployment, err := clientset.AppsV1().Deployments(pluginNamespace).Get(ctx, pluginDeployment, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		replicas := ptr.Deref(deployment.Spec.Replicas, 1)

		By("replacing the plugin leader")
		lease, err := clientset.CoordinationV1().Leases(pluginNamespace).Get(ctx, "pg-doorman.cnpg.io", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		holder := ptr.Deref(lease.Spec.HolderIdentity, "")
		leader, _, _ := strings.Cut(holder, "_")
		Expect(leader).NotTo(BeEmpty())
		Expect(clientset.CoreV1().Pods(pluginNamespace).Delete(ctx, leader,
			metav1.DeleteOptions{GracePeriodSeconds: ptr.To(int64(0))})).To(Succeed())
		var generation int64
		Eventually(func(g Gomega) {
			var cr pgdoormanv1alpha1.PgDoorman
			g.Expect(cl.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: configName}, &cr)).To(Succeed())
			cr.Spec.General.ConnectTimeout = "4s"
			g.Expect(cl.Update(ctx, &cr)).To(Succeed())
			generation = cr.Generation
		}).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())
		start := time.Now()
		Eventually(func(g Gomega) {
			var cr pgdoormanv1alpha1.PgDoorman
			g.Expect(cl.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: configName}, &cr)).To(Succeed())
			g.Expect(cr.Status.ObservedGeneration).To(Equal(generation))
		}).WithTimeout(2 * time.Minute).WithPolling(time.Second).Should(Succeed())
		GinkgoWriter.Printf("config rendered by the new leader after %s\n", time.Since(start).Round(time.Second))

		By("stopping the plugin")
		scale(ctx, 0)
		DeferCleanup(func(ctx SpecContext) { scale(ctx, replicas) })
		write := func() error {
			_, err := clientExec(ctx, fmt.Sprintf(
				"psql -X -h %s -U app -d app -c \"INSERT INTO probe(via) VALUES ('outage')\"", poolerHost()))
			return err
		}
		Consistently(write).WithTimeout(15 * time.Second).WithPolling(time.Second).Should(Succeed())

		By("losing the primary while the plugin is down")
		oldPrimary := getCluster(ctx).Status.CurrentPrimary
		forceDelete(ctx, oldPrimary)
		start = time.Now()
		for time.Since(start) < 40*time.Second && getCluster(ctx).Status.CurrentPrimary == oldPrimary {
			time.Sleep(time.Second)
		}
		c := getCluster(ctx)
		GinkgoWriter.Printf("after %s without the plugin: primary %s -> %s, phase %q\n",
			time.Since(start).Round(time.Second), oldPrimary, c.Status.CurrentPrimary, c.Status.Phase)

		By("starting the plugin again")
		scale(ctx, replicas)
		start = time.Now()
		Eventually(write).WithTimeout(5 * time.Minute).WithPolling(time.Second).Should(Succeed())
		GinkgoWriter.Printf("writes work %s after the plugin is back, primary %s\n",
			time.Since(start).Round(time.Second), getCluster(ctx).Status.CurrentPrimary)
		waitReady(ctx)
	})
})
