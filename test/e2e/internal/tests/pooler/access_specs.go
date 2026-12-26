//go:build e2e

package pooler

import (
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	pgdoormanv1alpha1 "github.com/ermakov-oleg/cnpg-pg-doorman/api/v1alpha1"
	internalClient "github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/client"
	"github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/command"
	"github.com/ermakov-oleg/cnpg-pg-doorman/test/e2e/internal/namespace"
)

var _ = Describe("pg_doorman client access", Label("operations"), func() {
	It("should enforce TLS, access rules and the role filter of the auth function", func(ctx SpecContext) {
		const clusterName, configName, clientName = "test-access", "cr-access", "access-client"
		cl, clientset, restConfig, err := internalClient.NewClient()
		Expect(err).NotTo(HaveOccurred())
		ns, err := namespace.CreateUniqueNamespace(ctx, cl, "access")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) { _ = cl.Delete(ctx, ns) })

		createClusterAndWait(ctx, cl, ns, clusterName, configName)
		podName := getPodName(ctx, cl, ns.Name, clusterName)
		appPassword := getAppPassword(ctx, cl, ns.Name, clusterName)

		By("starting a client pod")
		var pod corev1.Pod
		Expect(cl.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: podName}, &pod)).To(Succeed())
		image := ""
		for _, c := range pod.Spec.Containers {
			if c.Name == "postgres" {
				image = c.Image
			}
		}
		Expect(cl.Create(ctx, newPsqlClientPod(ns.Name, clientName, clusterName, image))).To(Succeed())
		var clientPod corev1.Pod
		Eventually(func(g Gomega) {
			g.Expect(cl.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: clientName}, &clientPod)).To(Succeed())
			g.Expect(clientPod.Status.Phase).To(Equal(corev1.PodRunning))
			g.Expect(clientPod.Status.PodIP).NotTo(BeEmpty())
		}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())

		run := func(pod, container, script string) error {
			stdout, stderr, err := command.ExecuteInContainer(ctx, clientset, restConfig,
				command.ContainerLocator{NamespaceName: ns.Name, PodName: pod, ContainerName: container},
				nil, []string{"sh", "-c", script})
			if err != nil {
				return fmt.Errorf("%w: %s", err, stderr)
			}
			GinkgoWriter.Println(strings.TrimSpace(stdout))
			return nil
		}
		host := poolerServiceName(clusterName) + "." + ns.Name + ".svc"
		fromClient := func(sslmode string) func() error {
			return func() error {
				return run(clientName, "psql",
					fmt.Sprintf("PGSSLMODE=%s psql -h %s -U app -d app -tAc 'SELECT 1'", sslmode, host))
			}
		}
		fromInstance := func(port int, user, password string) func() error {
			return func() error {
				return run(podName, "postgres", fmt.Sprintf(
					"PGPASSWORD=%s PGCONNECT_TIMEOUT=5 psql -h 127.0.0.1 -p %d -U %s -d app -tAc 'SELECT 1'",
					password, port, user))
			}
		}
		updateConfig := func(mutate func(*pgdoormanv1alpha1.GeneralSpec)) {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				var cr pgdoormanv1alpha1.PgDoorman
				g.Expect(cl.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: configName}, &cr)).To(Succeed())
				mutate(cr.Spec.General)
				g.Expect(cl.Update(ctx, &cr)).To(Succeed())
			}).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())
		}
		eventually := func(check func() error, m OmegaMatcher) {
			GinkgoHelper()
			Eventually(check).WithTimeout(3 * time.Minute).WithPolling(3 * time.Second).Should(m)
		}

		By("accepting clients with and without TLS by default")
		eventually(fromClient("verify-full"), Succeed())
		Expect(fromClient("disable")()).To(Succeed())

		By("refusing superuser and replication roles")
		Expect(run(podName, "postgres", `psql -U postgres -d app -v ON_ERROR_STOP=1 `+
			`-c "CREATE ROLE e2e_plain LOGIN PASSWORD 'secret'" `+
			`-c "CREATE ROLE e2e_super LOGIN SUPERUSER PASSWORD 'secret'" `+
			`-c "CREATE ROLE e2e_repl LOGIN REPLICATION PASSWORD 'secret'" `+
			`-c "GRANT CONNECT ON DATABASE app TO e2e_plain, e2e_repl"`)).To(Succeed())
		eventually(fromInstance(6432, "e2e_plain", "secret"), Succeed())
		for _, role := range []string{"e2e_super", "e2e_repl"} {
			Expect(fromInstance(5432, role, "secret")()).To(Succeed(), "direct login of "+role)
			Expect(fromInstance(6432, role, "secret")()).NotTo(Succeed(), "pooler login of "+role)
		}

		By("rejecting the address of the client pod")
		updateConfig(func(g *pgdoormanv1alpha1.GeneralSpec) {
			g.PgHBA = []string{
				"host all e2e_plain,app " + clientPod.Status.PodIP + "/32 reject",
				"hostssl all all 0.0.0.0/0 scram-sha-256",
			}
		})
		eventually(fromClient("verify-full"), Not(Succeed()))
		Expect(fromInstance(6432, "app", appPassword)()).To(Succeed())

		By("allowing only the client pod: other addresses match no rule")
		updateConfig(func(g *pgdoormanv1alpha1.GeneralSpec) {
			g.PgHBA = []string{"hostssl app app " + clientPod.Status.PodIP + "/32 scram-sha-256"}
		})
		eventually(fromClient("verify-full"), Succeed())
		Expect(fromInstance(6432, "app", appPassword)()).NotTo(Succeed())

		By("reporting an invalid rule and keeping the last configuration")
		updateConfig(func(g *pgdoormanv1alpha1.GeneralSpec) {
			g.PgHBA = []string{"host all all 0.0.0.0/0 trust"}
		})
		Eventually(func(g Gomega) {
			var cr pgdoormanv1alpha1.PgDoorman
			g.Expect(cl.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: configName}, &cr)).To(Succeed())
			rendered := ""
			for _, c := range cr.Status.Conditions {
				if c.Type == "Rendered" {
					rendered = string(c.Status) + " " + c.Message
				}
			}
			g.Expect(rendered).To(And(HavePrefix("False"), ContainSubstring("without a password")))
		}).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())
		Expect(fromClient("verify-full")()).To(Succeed())

		By("rejecting plaintext clients with tlsMode require")
		updateConfig(func(g *pgdoormanv1alpha1.GeneralSpec) {
			g.PgHBA = nil
			g.TLSMode = "require"
		})
		// The rule for the client pod still allows only TLS until the change is
		// applied, so wait for an address that the rules rejected.
		eventually(fromInstance(6432, "app", appPassword), Succeed())
		eventually(fromClient("verify-full"), Succeed())
		Expect(fromClient("disable")()).NotTo(Succeed())
	})
})
