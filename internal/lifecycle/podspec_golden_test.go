package lifecycle

import (
	"flag"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/google/go-cmp/cmp"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// CNPG replaces the PostgreSQL pods of every cluster when the injected spec
// changes, even if the sidecar version stays. This must never happen by
// accident: see "Releases that change the container" in docs/upgrades.md.
func TestInjectedPodSpecIsStable(t *testing.T) {
	spec := &corev1.PodSpec{}
	injectSidecar(spec, testPluginConfig(), testCluster())
	got, err := yaml.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}

	golden := filepath.Join("testdata", "pod-spec.yaml")
	if *update {
		if err := os.WriteFile(golden, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden) //nolint:gosec // test file
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(string(want), string(got)); diff != "" {
		t.Errorf("the injected pod spec changed: a plugin upgrade with this change replaces the PostgreSQL "+
			"pods of all clusters. If that is intended, mark the commit as breaking (feat!: or fix!:) and run "+
			"go test ./internal/lifecycle -update\n%s", diff)
	}
}
