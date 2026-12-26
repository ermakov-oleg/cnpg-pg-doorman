//go:build e2e

package pooler

import (
	"os"

	machineryapi "github.com/cloudnative-pg/machinery/pkg/api"

	cnpgv1 "github.com/cloudnative-pg/api/pkg/api/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	pgdoormanv1alpha1 "github.com/ermakov-oleg/cnpg-pg-doorman/api/v1alpha1"
	"github.com/ermakov-oleg/cnpg-pg-doorman/internal/specs"
)

// e2eAdminPassword is provided via a Secret referenced from every fixture CR:
// without it the wrapper generates a random per-pod admin password the tests
// cannot know. The plaintext adminPassword API field is deliberately gone.
const (
	e2eAdminPassword       = "e2e-admin-password"
	e2eAdminPasswordSecret = "e2e-admin-password"
)

// newAdminPasswordSecret creates the Secret backing adminPasswordSecretRef,
// labeled for the cluster (the render controller rejects unlabeled secrets).
func newAdminPasswordSecret(namespace, clusterName string) *corev1.Secret {
	return newPasswordSecret(namespace, e2eAdminPasswordSecret, clusterName, e2eAdminPassword)
}

// authQueryFunctionSQL mirrors the README Quick Start: the SECURITY DEFINER
// function and its privileges are created in one transaction, so PUBLIC never
// gets to execute it. No dollar quoting: CNPG passes the SQL in the container
// command, where Kubernetes turns $$ into $.
const authQueryFunctionSQL = `BEGIN;
CREATE OR REPLACE FUNCTION public.doorman_auth_query(username TEXT)
RETURNS TABLE (usename name, passwd text)
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
LANGUAGE SQL
AS 'SELECT s.usename, s.passwd FROM pg_catalog.pg_shadow s
    WHERE s.usename = $1 AND NOT s.usesuper AND NOT s.userepl';
REVOKE ALL ON FUNCTION public.doorman_auth_query(TEXT) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.doorman_auth_query(TEXT) TO doorman_auth;
COMMIT;`

// postgresImage is set by the Taskfile. Empty means the default of CNPG.
func postgresImage() string {
	return os.Getenv("E2E_POSTGRES_IMAGE")
}

func newPgDoorman(namespace, name, clusterName string) *pgdoormanv1alpha1.PgDoorman {
	return &pgdoormanv1alpha1.PgDoorman{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: pgdoormanv1alpha1.PgDoormanSpec{
			ClusterRef: machineryapi.LocalObjectReference{Name: clusterName},
			General: &pgdoormanv1alpha1.GeneralSpec{
				WorkerThreads: ptr.To(2),
				AdminPasswordSecretRef: &machineryapi.SecretKeySelector{
					LocalObjectReference: machineryapi.LocalObjectReference{
						Name: e2eAdminPasswordSecret,
					},
					Key: "password",
				},
			},
			Pools: map[string]pgdoormanv1alpha1.PoolSpec{
				"app": {
					AuthQuery: &pgdoormanv1alpha1.AuthQuerySpec{
						User:     "doorman_auth",
						Database: "app",
					},
				},
			},
		},
	}
}

// poolerServiceName returns the pooler Service name used by the README.
func poolerServiceName(clusterName string) string {
	return clusterName + "-doorman-rw"
}

// poolerService mirrors the README Quick Start: CNPG owns the pooler Service.
func poolerService(clusterName string) cnpgv1.ManagedService {
	return cnpgv1.ManagedService{
		SelectorType: cnpgv1.ServiceSelectorTypeRW,
		ServiceTemplate: cnpgv1.ServiceTemplateSpec{
			ObjectMeta: cnpgv1.Metadata{Name: poolerServiceName(clusterName)},
			Spec: corev1.ServiceSpec{
				Ports: []corev1.ServicePort{{
					Name:       "pooler",
					Port:       5432,
					TargetPort: intstr.FromInt32(6432),
					Protocol:   corev1.ProtocolTCP,
				}},
			},
		},
	}
}

func newCluster(namespace, name, configName string) *cnpgv1.Cluster {
	return &cnpgv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: cnpgv1.ClusterSpec{
			ImageName: postgresImage(),
			Instances: 1,
			Plugins: []cnpgv1.PluginConfiguration{
				{
					Name: "pg-doorman.cnpg.io",
					Parameters: map[string]string{
						"poolerPort":  "6432",
						"metricsPort": "9127",
						"configName":  configName,
					},
				},
			},
			PostgresConfiguration: cnpgv1.PostgresConfiguration{
				PgHBA: []string{
					"host all doorman_auth 127.0.0.1/32 scram-sha-256",
					"host all doorman_auth ::1/128 scram-sha-256",
				},
			},
			// The doorman_auth password comes from the Secret the plugin
			// generates (no passwordSecretRef in the fixture CR), exercising
			// the generation path end-to-end in every scenario.
			Managed: &cnpgv1.ManagedConfiguration{
				Services: &cnpgv1.ManagedServices{
					Additional: []cnpgv1.ManagedService{poolerService(name)},
				},
				Roles: []cnpgv1.RoleConfiguration{
					{
						Name:    "doorman_auth",
						Login:   true,
						Inherit: ptr.To(false),
						PasswordSecret: &cnpgv1.LocalObjectReference{
							Name: specs.GeneratedAuthSecretName(name),
						},
					},
				},
			},
			Bootstrap: &cnpgv1.BootstrapConfiguration{
				InitDB: &cnpgv1.BootstrapInitDB{
					Database: "app",
					Owner:    "app",
					PostInitSQL: []string{
						"CREATE ROLE doorman_auth WITH LOGIN NOINHERIT",
					},
					PostInitApplicationSQL: []string{
						"GRANT CONNECT ON DATABASE app TO doorman_auth",
						authQueryFunctionSQL,
					},
				},
			},
			StorageConfiguration: cnpgv1.StorageConfiguration{
				Size: "1Gi",
			},
		},
	}
}

// newClusterWithInstances creates a Cluster with the given number of instances.
func newClusterWithInstances(namespace, name, configName string, instances int) *cnpgv1.Cluster {
	c := newCluster(namespace, name, configName)
	c.Spec.Instances = instances
	return c
}

// newClusterWithInPlaceUpgrades creates a Cluster that opts into in-place
// pg_doorman binary upgrades via the inPlaceUpgrades plugin parameter.
func newClusterWithInPlaceUpgrades(namespace, name, configName string) *cnpgv1.Cluster {
	c := newCluster(namespace, name, configName)
	c.Spec.Plugins[0].Parameters["inPlaceUpgrades"] = "true"
	return c
}

// newClusterWithMissingConfig creates a Cluster referencing a non-existent PgDoorman CR.
func newClusterWithMissingConfig(namespace, name string) *cnpgv1.Cluster {
	return newCluster(namespace, name, "non-existent-config")
}

// newClusterWithoutPlugin creates a Cluster with no pg-doorman plugin.
func newClusterWithoutPlugin(namespace, name string) *cnpgv1.Cluster {
	return &cnpgv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: cnpgv1.ClusterSpec{
			ImageName: postgresImage(),
			Instances: 1,
			Bootstrap: &cnpgv1.BootstrapConfiguration{
				InitDB: &cnpgv1.BootstrapInitDB{
					Database: "app",
					Owner:    "app",
				},
			},
			StorageConfiguration: cnpgv1.StorageConfiguration{
				Size: "1Gi",
			},
		},
	}
}

// newClusterWithInvalidParams creates a Cluster with invalid plugin parameters.
func newClusterWithInvalidParams(namespace, name, configName string) *cnpgv1.Cluster {
	c := newCluster(namespace, name, configName)
	c.Spec.Plugins[0].Parameters["poolerPort"] = "not-a-number"
	return c
}

// newPasswordSecret creates a Secret with a password key, labeled as owned by
// the cluster: the render controller only accepts labeled secrets.
func newPasswordSecret(namespace, name, clusterName, password string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{"cnpg.io/cluster": clusterName},
		},
		StringData: map[string]string{
			"password": password,
		},
	}
}

// newPgDoormanWithSecretRef creates a PgDoorman CR with admin password from a Secret.
func newPgDoormanWithSecretRef(namespace, name, clusterName, secretName string) *pgdoormanv1alpha1.PgDoorman {
	cr := newPgDoorman(namespace, name, clusterName)
	cr.Spec.General.AdminPasswordSecretRef = &machineryapi.SecretKeySelector{
		LocalObjectReference: machineryapi.LocalObjectReference{
			Name: secretName,
		},
		Key: "password",
	}
	return cr
}

// newPsqlClientPod creates a pod outside the cluster that trusts only the
// cluster CA, as an application would.
func newPsqlClientPod(namespace, name, clusterName, image string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PodSpec{
			TerminationGracePeriodSeconds: ptr.To(int64(0)),
			Containers: []corev1.Container{{
				Name:    "psql",
				Image:   image,
				Command: []string{"sleep", "infinity"},
				Env: []corev1.EnvVar{
					{Name: "PGSSLMODE", Value: "verify-full"},
					{Name: "PGSSLROOTCERT", Value: "/ca/ca.crt"},
					{Name: "PGCONNECT_TIMEOUT", Value: "5"},
					{Name: "PGPASSWORD", ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: clusterName + "-app"},
							Key:                  "password",
						},
					}},
				},
				VolumeMounts: []corev1.VolumeMount{{Name: "ca", MountPath: "/ca", ReadOnly: true}},
			}},
			Volumes: []corev1.Volume{{
				Name: "ca",
				VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
					SecretName: clusterName + "-ca",
					// The Secret holds the CA private key too.
					Items: []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
				}},
			}},
		},
	}
}
