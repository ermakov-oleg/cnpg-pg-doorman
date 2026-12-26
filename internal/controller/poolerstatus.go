package controller

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cnpgv1 "github.com/cloudnative-pg/api/pkg/api/v1"
	corev1 "k8s.io/api/core/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/ermakov-oleg/cnpg-pg-doorman/api/v1alpha1"
	"github.com/ermakov-oleg/cnpg-pg-doorman/internal/config"
	"github.com/ermakov-oleg/cnpg-pg-doorman/internal/wrapper"
)

const (
	// PoolersReadyCondition reports whether the poolers accept connections. The
	// pods stay Ready without a pooler, so nothing else in the cluster shows it.
	PoolersReadyCondition = "PoolersReady"

	poolerPollInterval = 30 * time.Second
	// offlinePollInterval is shorter, to report a recovery soon.
	offlinePollInterval = 10 * time.Second
	poolerCheckTimeout  = 3 * time.Second
	maxPoolerReason     = 200
)

// PoolerCheck asks the sidecar at the address about its pooler. The reason is
// empty while the pooler accepts connections. An error means that the sidecar
// gave no answer.
type PoolerCheck func(ctx context.Context, address string) (reason string, err error)

// PoolerStatusReconciler polls the sidecars and reports the PoolersReady
// condition of the PgDoorman.
type PoolerStatusReconciler struct {
	client.Client
	Recorder record.EventRecorder
	Check    PoolerCheck
}

// Reconcile polls the poolers of one PgDoorman.
func (r *PoolerStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var pgDoorman v1alpha1.PgDoorman
	if err := r.Get(ctx, req.NamespacedName, &pgDoorman); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	var cluster cnpgv1.Cluster
	err := r.Get(ctx, types.NamespacedName{
		Namespace: pgDoorman.Namespace,
		Name:      pgDoorman.Spec.ClusterRef.Name,
	}, &cluster)
	if client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}

	original := pgDoorman.DeepCopy()
	previous := meta.FindStatusCondition(original.Status.Conditions, PoolersReadyCondition)
	interval := poolerPollInterval
	var changed, wentOffline bool
	var condition metav1.Condition
	if err != nil || config.NewFromCluster(&cluster).ConfigName != pgDoorman.Name {
		changed = meta.RemoveStatusCondition(&pgDoorman.Status.Conditions, PoolersReadyCondition)
	} else {
		condition = r.poll(ctx, &cluster)
		condition.ObservedGeneration = pgDoorman.Generation
		changed = meta.SetStatusCondition(&pgDoorman.Status.Conditions, condition)
		if condition.Status == metav1.ConditionFalse {
			interval = offlinePollInterval
			wentOffline = previous == nil || previous.Status != metav1.ConditionFalse
		}
	}

	if changed {
		// The rendering controller writes conditions of the same list.
		patch := client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})
		if err := r.Status().Patch(ctx, &pgDoorman, patch); err != nil {
			if apierrs.IsConflict(err) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	if wentOffline && r.Recorder != nil {
		r.Recorder.Event(&pgDoorman, corev1.EventTypeWarning, condition.Reason, condition.Message)
	}
	return ctrl.Result{RequeueAfter: interval}, nil
}

func (r *PoolerStatusReconciler) poll(ctx context.Context, cluster *cnpgv1.Cluster) metav1.Condition {
	condition := func(status metav1.ConditionStatus, reason, message string) metav1.Condition {
		return metav1.Condition{Type: PoolersReadyCondition, Status: status, Reason: reason, Message: message}
	}
	instances := cluster.Status.InstancesReportedState
	if len(instances) == 0 {
		return condition(metav1.ConditionUnknown, "NoInstances", "the cluster reports no instances")
	}

	var (
		wg                   sync.WaitGroup
		mu                   sync.Mutex
		offline, unreachable []string
	)
	for pod, state := range instances {
		wg.Go(func() {
			reason, err := r.Check(ctx, state.IP)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				// No error text: it differs between polls and would rewrite the
				// status every time.
				unreachable = append(unreachable, string(pod))
			case reason != "":
				offline = append(offline, fmt.Sprintf("%s: %s", pod, reason))
			}
		})
	}
	wg.Wait()
	slices.Sort(offline)
	slices.Sort(unreachable)

	switch {
	case len(offline) > 0:
		return condition(metav1.ConditionFalse, "PoolerOffline", strings.Join(offline, "; "))
	case len(unreachable) > 0:
		return condition(metav1.ConditionUnknown, "SidecarUnreachable", fmt.Sprintf(
			"no answer from the sidecar on port %d: %s", config.WrapperHealthPort, strings.Join(unreachable, ", ")))
	default:
		return condition(metav1.ConditionTrue, "PoolersReady",
			fmt.Sprintf("the poolers of all %d instances accept connections", len(instances)))
	}
}

// SetupWithManager wires the controller. It polls, so it needs no watch on the
// Cluster.
func (r *PoolerStatusReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("pooler-status").
		For(&v1alpha1.PgDoorman{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// A cluster whose pods do not answer holds a worker until the timeout.
		WithOptions(controller.Options{MaxConcurrentReconciles: 5}).
		Complete(r)
}

// NewPoolerCheck returns a PoolerCheck that asks the sidecar over HTTP.
func NewPoolerCheck(port int) PoolerCheck {
	httpClient := &http.Client{
		Timeout: poolerCheckTimeout,
		// No proxy: the address is a pod.
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return func(ctx context.Context, address string) (string, error) {
		if address == "" {
			return "", fmt.Errorf("the pod has no address")
		}
		url := "http://" + net.JoinHostPort(address, strconv.Itoa(port)) + wrapper.PoolerStatusPath
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return "", err
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		switch resp.StatusCode {
		case http.StatusOK:
			return "", nil
		case http.StatusServiceUnavailable:
			body, err := io.ReadAll(io.LimitReader(resp.Body, maxPoolerReason))
			if err != nil {
				return "", err
			}
			reason := strings.TrimSpace(strings.ToValidUTF8(string(body), ""))
			if reason == "" {
				reason = "offline"
			}
			return reason, nil
		default:
			return "", fmt.Errorf("unexpected status %s", resp.Status)
		}
	}
}
