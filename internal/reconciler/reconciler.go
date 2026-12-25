package reconciler

import (
	"context"
	"fmt"

	cnpgv1 "github.com/cloudnative-pg/api/pkg/api/v1"
	"github.com/cloudnative-pg/cnpg-i-machinery/pkg/pluginhelper/decoder"
	"github.com/cloudnative-pg/cnpg-i-machinery/pkg/pluginhelper/object"
	"github.com/cloudnative-pg/cnpg-i/pkg/reconciler"
	"github.com/cloudnative-pg/machinery/pkg/log"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ermakov-oleg/cnpg-pg-doorman/api/v1alpha1"
	"github.com/ermakov-oleg/cnpg-pg-doorman/internal/config"
	"github.com/ermakov-oleg/cnpg-pg-doorman/internal/metrics"
)

// Implementation implements the ReconcilerHooks service.
type Implementation struct {
	Client client.Client
	reconciler.UnimplementedReconcilerHooksServer
}

// GetCapabilities declares support for Cluster reconciliation.
func (r Implementation) GetCapabilities(
	_ context.Context,
	_ *reconciler.ReconcilerHooksCapabilitiesRequest,
) (*reconciler.ReconcilerHooksCapabilitiesResult, error) {
	return &reconciler.ReconcilerHooksCapabilitiesResult{
		ReconcilerCapabilities: []*reconciler.ReconcilerHooksCapability{
			{Kind: reconciler.ReconcilerHooksCapability_KIND_CLUSTER},
		},
	}, nil
}

// Pre is called before Cluster reconciliation. It only holds the creation of a
// cluster until its pooler configuration is usable and changes nothing itself.
func (r Implementation) Pre(
	ctx context.Context,
	request *reconciler.ReconcilerHooksRequest,
) (*reconciler.ReconcilerHooksResult, error) {
	return metrics.Observe(ctx, "reconciler.Pre", func() (*reconciler.ReconcilerHooksResult, error) {
		return r.pre(ctx, request)
	})
}

func (r Implementation) pre(
	ctx context.Context,
	request *reconciler.ReconcilerHooksRequest,
) (*reconciler.ReconcilerHooksResult, error) {
	kind, err := object.GetKind(request.GetResourceDefinition())
	if err != nil {
		return nil, err
	}
	if kind != "Cluster" {
		return continueReconciliation(), nil
	}

	var cluster cnpgv1.Cluster
	if err := decoder.DecodeObjectLenient(request.GetResourceDefinition(), &cluster); err != nil {
		return nil, err
	}

	logger := log.FromContext(ctx).WithValues("cluster", cluster.Name, "namespace", cluster.Namespace)

	pluginConfig := config.NewFromCluster(&cluster)
	if !pluginConfig.Enabled {
		return continueReconciliation(), nil
	}

	err = r.checkConfig(ctx, &cluster, pluginConfig)
	if err == nil {
		return continueReconciliation(), nil
	}

	// A RUNNING cluster must never be frozen by the pooler: an error or a
	// REQUEUE stops the whole reconcile loop (no failover, no switchover, no
	// pod replacement). Pods keep the last rendered config.
	if cluster.Status.CurrentPrimary != "" {
		logger.Error(err, "pooler configuration problem, continuing for a running cluster")
		return continueReconciliation(), nil
	}

	// At creation time the config is a hard prerequisite. The CR may simply
	// not exist yet (GitOps ordering): the explicit RequeueAfter avoids the
	// workqueue exponential backoff climbing to ~17 minutes before it appears.
	if apierrs.IsNotFound(err) {
		logger.Warning("PgDoorman CR not found, requeuing cluster creation",
			"configName", pluginConfig.ConfigName)
		return &reconciler.ReconcilerHooksResult{
			Behavior:     reconciler.ReconcilerHooksResult_BEHAVIOR_REQUEUE,
			RequeueAfter: 10,
		}, nil
	}

	logger.Error(err, "pooler configuration problem, blocking cluster creation")
	return nil, err
}

// checkConfig verifies the plugin parameters and that the referenced PgDoorman
// exists and belongs to the cluster.
func (r Implementation) checkConfig(
	ctx context.Context,
	cluster *cnpgv1.Cluster,
	pluginConfig *config.PluginConfiguration,
) error {
	if err := pluginConfig.Validate(); err != nil {
		return err
	}

	var pgDoorman v1alpha1.PgDoorman
	if err := r.Client.Get(ctx, client.ObjectKey{
		Namespace: cluster.Namespace,
		Name:      pluginConfig.ConfigName,
	}, &pgDoorman); err != nil {
		return err
	}

	if pgDoorman.Spec.ClusterRef.Name != cluster.Name {
		return fmt.Errorf("PgDoorman %q belongs to cluster %q (spec.clusterRef), not %q",
			pgDoorman.Name, pgDoorman.Spec.ClusterRef.Name, cluster.Name)
	}
	return nil
}

func continueReconciliation() *reconciler.ReconcilerHooksResult {
	return &reconciler.ReconcilerHooksResult{
		Behavior: reconciler.ReconcilerHooksResult_BEHAVIOR_CONTINUE,
	}
}

// Post is a no-op post-reconciliation hook.
func (r Implementation) Post(
	_ context.Context,
	_ *reconciler.ReconcilerHooksRequest,
) (*reconciler.ReconcilerHooksResult, error) {
	return continueReconciliation(), nil
}
