package controller

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/api/pkg/api/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/ermakov-oleg/cnpg-pg-doorman/api/v1alpha1"
	"github.com/ermakov-oleg/cnpg-pg-doorman/internal/wrapper"
)

func TestPoolersReadyCondition(t *testing.T) {
	ctx := context.Background()
	c := cluster()
	cr := pgDoorman("")
	meta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
		Type: "Rendered", Status: metav1.ConditionTrue, Reason: "Rendered",
	})
	recorder := record.NewFakeRecorder(10)
	answers := map[string]string{}
	r := &PoolerStatusReconciler{
		Client: fake.NewClientBuilder().WithScheme(newScheme(t)).
			WithStatusSubresource(&v1alpha1.PgDoorman{}).WithObjects(c, cr).Build(),
		Recorder: recorder,
		Check: func(_ context.Context, address string) (string, error) {
			if answers[address] == "timeout" {
				return "", errors.New("timeout")
			}
			return answers[address], nil
		},
	}
	key := types.NamespacedName{Namespace: ns, Name: crName}
	poll := func() *metav1.Condition {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		var got v1alpha1.PgDoorman
		if err := r.Get(ctx, key, &got); err != nil {
			t.Fatal(err)
		}
		if !meta.IsStatusConditionTrue(got.Status.Conditions, "Rendered") {
			t.Fatal("the Rendered condition was lost")
		}
		return meta.FindStatusCondition(got.Status.Conditions, PoolersReadyCondition)
	}
	expect := func(status metav1.ConditionStatus, reason, message string) {
		t.Helper()
		got := poll()
		if got == nil || got.Status != status || got.Reason != reason || !strings.Contains(got.Message, message) {
			t.Fatalf("condition = %+v, want %s %s %q", got, status, reason, message)
		}
	}
	setInstances := func(instances map[cnpgv1.PodName]cnpgv1.InstanceReportedState) {
		t.Helper()
		c.Status.InstancesReportedState = instances
		if err := r.Update(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	expect(metav1.ConditionUnknown, "NoInstances", "")

	setInstances(map[cnpgv1.PodName]cnpgv1.InstanceReportedState{"pg-1": {IP: "a"}, "pg-2": {IP: "b"}})
	expect(metav1.ConditionTrue, "PoolersReady", "all 2 instances")

	answers["b"] = "timeout"
	expect(metav1.ConditionUnknown, "SidecarUnreachable", "8081: pg-2")

	answers["a"] = "no config"
	expect(metav1.ConditionFalse, "PoolerOffline", "pg-1: no config")
	expect(metav1.ConditionFalse, "PoolerOffline", "pg-1: no config")
	if len(recorder.Events) != 1 {
		t.Errorf("events = %d, want one for the whole outage", len(recorder.Events))
	}

	clear(answers)
	expect(metav1.ConditionTrue, "PoolersReady", "")

	c.Spec.Plugins = nil
	setInstances(c.Status.InstancesReportedState)
	if got := poll(); got != nil {
		t.Errorf("condition = %+v, want none for a cluster without the plugin", got)
	}
}

func TestPoolerCheck(t *testing.T) {
	tests := map[string]struct {
		code    int
		body    string
		reason  string
		wantErr bool
	}{
		"up":              {code: http.StatusOK, body: "ok"},
		"offline":         {code: http.StatusServiceUnavailable, body: "no config\n", reason: "no config"},
		"offline, silent": {code: http.StatusServiceUnavailable, reason: "offline"},
		"other server":    {code: http.StatusNotFound, wantErr: true},
		"redirect":        {code: http.StatusFound, wantErr: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != wrapper.PoolerStatusPath {
					t.Errorf("path = %s", r.URL.Path)
				}
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(tt.code)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()
			host, portText, _ := net.SplitHostPort(server.Listener.Addr().String())
			port, _ := strconv.Atoi(portText)

			reason, err := NewPoolerCheck(port)(context.Background(), host)
			if reason != tt.reason || (err != nil) != tt.wantErr {
				t.Errorf("got %q, %v", reason, err)
			}
		})
	}
	if _, err := NewPoolerCheck(1)(context.Background(), ""); err == nil {
		t.Error("a pod without an address must be an error")
	}
}
