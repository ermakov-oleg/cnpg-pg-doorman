package reconciler

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/api/pkg/api/v1"
	"github.com/cloudnative-pg/cnpg-i/pkg/reconciler"
	machineryapi "github.com/cloudnative-pg/machinery/pkg/api"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/ermakov-oleg/cnpg-pg-doorman/api/v1alpha1"
	"github.com/ermakov-oleg/cnpg-pg-doorman/pkg/metadata"
)

const (
	testNamespace  = "ns"
	testCluster    = "pg-test"
	testConfigName = "doorman-cfg"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := cnpgv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func newImplementation(t *testing.T, objs ...client.Object) Implementation {
	t.Helper()
	cl := fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(objs...).Build()
	return Implementation{Client: cl}
}

func clusterWithPlugin() *cnpgv1.Cluster {
	return &cnpgv1.Cluster{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Cluster",
			APIVersion: "postgresql.cnpg.io/v1",
		},
		ObjectMeta: metav1.ObjectMeta{Name: testCluster, Namespace: testNamespace},
		Spec: cnpgv1.ClusterSpec{
			Plugins: []cnpgv1.PluginConfiguration{
				{
					Name:       metadata.PluginName,
					Parameters: map[string]string{"configName": testConfigName},
				},
			},
		},
	}
}

func clusterWithoutPlugin() *cnpgv1.Cluster {
	cluster := clusterWithPlugin()
	cluster.Spec.Plugins = nil
	return cluster
}

func clusterRequest(t *testing.T, cluster *cnpgv1.Cluster) *reconciler.ReconcilerHooksRequest {
	t.Helper()
	definition, err := json.Marshal(cluster)
	if err != nil {
		t.Fatal(err)
	}
	return &reconciler.ReconcilerHooksRequest{ResourceDefinition: definition}
}

func pgDoormanWithSecret(secretName string) *v1alpha1.PgDoorman {
	return &v1alpha1.PgDoorman{
		ObjectMeta: metav1.ObjectMeta{Name: testConfigName, Namespace: testNamespace},
		Spec: v1alpha1.PgDoormanSpec{
			ClusterRef: machineryapi.LocalObjectReference{Name: testCluster},
			Pools: map[string]v1alpha1.PoolSpec{
				"db": {
					Users: []v1alpha1.UserSpec{
						{
							Username: "app",
							PasswordSecretRef: machineryapi.SecretKeySelector{
								LocalObjectReference: machineryapi.LocalObjectReference{Name: secretName},
								Key:                  "password",
							},
						},
					},
				},
			},
		},
	}
}

func TestPreRequeuesWhenPgDoormanMissing(t *testing.T) {
	t.Setenv("SIDECAR_IMAGE", "wrapper:test")
	r := newImplementation(t)

	result, err := r.Pre(context.Background(), clusterRequest(t, clusterWithPlugin()))
	if err != nil {
		t.Fatalf("Pre returned error: %v", err)
	}
	if result.Behavior != reconciler.ReconcilerHooksResult_BEHAVIOR_REQUEUE {
		t.Errorf("behavior = %v, want BEHAVIOR_REQUEUE", result.Behavior)
	}
}

func TestPreContinuesForNonClusterKind(t *testing.T) {
	t.Setenv("SIDECAR_IMAGE", "wrapper:test")
	r := newImplementation(t)

	request := &reconciler.ReconcilerHooksRequest{
		ResourceDefinition: []byte(`{"kind":"Backup","apiVersion":"postgresql.cnpg.io/v1"}`),
	}
	result, err := r.Pre(context.Background(), request)
	if err != nil {
		t.Fatalf("Pre returned error: %v", err)
	}
	if result.Behavior != reconciler.ReconcilerHooksResult_BEHAVIOR_CONTINUE {
		t.Errorf("behavior = %v, want BEHAVIOR_CONTINUE", result.Behavior)
	}
}

func TestPreContinuesWithValidConfig(t *testing.T) {
	t.Setenv("SIDECAR_IMAGE", "wrapper:test")
	r := newImplementation(t, pgDoormanWithSecret("app-secret"))

	result, err := r.Pre(context.Background(), clusterRequest(t, clusterWithPlugin()))
	if err != nil {
		t.Fatalf("Pre returned error: %v", err)
	}
	if result.Behavior != reconciler.ReconcilerHooksResult_BEHAVIOR_CONTINUE {
		t.Errorf("behavior = %v, want BEHAVIOR_CONTINUE", result.Behavior)
	}
}

// Pooler problems hold the creation of a cluster but never a running one: an
// error from Pre stops the CNPG reconcile loop before failover handling.
func TestPreConfigProblems(t *testing.T) {
	foreign := pgDoormanWithSecret("app-secret")
	foreign.Spec.ClusterRef.Name = "other"
	badPort := clusterWithPlugin()
	badPort.Spec.Plugins[0].Parameters["poolerPort"] = "not-a-number"

	apiDown := fake.NewClientBuilder().WithScheme(newTestScheme(t)).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("api unavailable")
			},
		}).Build()

	for name, tc := range map[string]struct {
		impl    Implementation
		cluster *cnpgv1.Cluster
	}{
		"invalid parameters": {newImplementation(t, pgDoormanWithSecret("app-secret")), badPort},
		"foreign PgDoorman":  {newImplementation(t, foreign), clusterWithPlugin()},
		"API error":          {Implementation{Client: apiDown}, clusterWithPlugin()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("SIDECAR_IMAGE", "wrapper:test")
			if _, err := tc.impl.Pre(context.Background(), clusterRequest(t, tc.cluster)); err == nil {
				t.Error("cluster creation must be held")
			}

			tc.cluster.Status.CurrentPrimary = testCluster + "-1"
			result, err := tc.impl.Pre(context.Background(), clusterRequest(t, tc.cluster))
			if err != nil {
				t.Fatalf("a running cluster must not be blocked, got %v", err)
			}
			if result.Behavior != reconciler.ReconcilerHooksResult_BEHAVIOR_CONTINUE {
				t.Errorf("behavior = %v, want CONTINUE for a running cluster", result.Behavior)
			}
		})
	}
}

func TestPreContinuesWhenPluginDisabled(t *testing.T) {
	r := newImplementation(t)

	result, err := r.Pre(context.Background(), clusterRequest(t, clusterWithoutPlugin()))
	if err != nil {
		t.Fatalf("Pre returned error: %v", err)
	}
	if result.Behavior != reconciler.ReconcilerHooksResult_BEHAVIOR_CONTINUE {
		t.Errorf("behavior = %v, want BEHAVIOR_CONTINUE", result.Behavior)
	}
}

func TestPreContinuesWhenCRMissingOnRunningCluster(t *testing.T) {
	// A missing CR must never freeze a RUNNING cluster: REQUEUE stops the
	// whole reconcile (no failover, no pod replacement).
	t.Setenv("SIDECAR_IMAGE", "wrapper:test")
	r := newImplementation(t)
	c := clusterWithPlugin()
	c.Status.CurrentPrimary = testCluster + "-1"

	result, err := r.Pre(context.Background(), clusterRequest(t, c))
	if err != nil {
		t.Fatalf("Pre returned error: %v", err)
	}
	if result.Behavior != reconciler.ReconcilerHooksResult_BEHAVIOR_CONTINUE {
		t.Errorf("behavior = %v, want CONTINUE for a running cluster", result.Behavior)
	}
}

func TestPreRequeueAfterSetOnCreation(t *testing.T) {
	t.Setenv("SIDECAR_IMAGE", "wrapper:test")
	r := newImplementation(t)

	result, err := r.Pre(context.Background(), clusterRequest(t, clusterWithPlugin()))
	if err != nil {
		t.Fatalf("Pre returned error: %v", err)
	}
	if result.Behavior != reconciler.ReconcilerHooksResult_BEHAVIOR_REQUEUE {
		t.Fatalf("behavior = %v, want REQUEUE at creation", result.Behavior)
	}
	if result.RequeueAfter == 0 {
		t.Error("RequeueAfter must be set to avoid exponential workqueue backoff")
	}
}
