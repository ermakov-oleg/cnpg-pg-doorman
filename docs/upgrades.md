# Upgrading the plugin

A plugin release usually changes the sidecar image. CNPG then sees a different pod specification in every cluster that uses the plugin and starts a rolling update in all of them, including a switchover or a restart of the primary. This page shows how to upgrade one cluster first.

## What starts a rolling update

| Change | Pods are replaced |
| ------ | ----------------- |
| Default sidecar image of the plugin (`sidecarImage` in the chart, `SIDECAR_IMAGE` in the plugin Secret) | In every cluster that does not set the `sidecarImage` parameter |
| A plugin release that changes the injected container or volumes | In every cluster |
| Parameters `sidecarImage`, `poolerPort`, `metricsPort`, `logLevel`, `sidecarCpu*`, `sidecarMemory*` | In that cluster |
| Parameters `configName`, `inPlaceUpgrades` | No |
| `PgDoorman` resource and the Secrets it refers to | No |

## Version skew

The plugin renders the configuration, and the wrapper in the sidecar applies it. After a plugin upgrade the running sidecars receive the new configuration before their pods are replaced, so both versions always work together for a while.

- A plugin release supports sidecar images of the same and of the previous minor release. Finish the rollout in all clusters before the next minor upgrade.
- A sidecar image newer than the plugin is not supported. Upgrade the plugin first, and roll the sidecars back before the plugin.
- The wrapper checks every new configuration before applying it. If its pg_doorman rejects the configuration, the pooler keeps running with the last accepted one and `pg_doorman_wrapper_config_stale` is `1`.
- The bundled pg_doorman version is a part of the sidecar image. With `inPlaceUpgrades` the plugin delivers the binary instead, see [in-place upgrades](in-place-upgrades.md#version-skew-during-a-plugin-rollout).

## Staged upgrade

1. Hold every cluster back:

   ```bash
   kubectl annotate cluster --all -n <namespace> cnpg.io/reconcilePodSpec=disabled
   ```

   With this annotation CNPG does not replace pods because of a changed pod specification. A pod that is created for another reason, such as a node drain or a new PostgreSQL image, still gets the new sidecar. To exclude that too, set the `sidecarImage` plugin parameter to the image the cluster runs now.

2. Update the CRD, then upgrade the plugin. Helm installs the CRD only once and never updates it:

   ```bash
   helm show crds oci://ghcr.io/ermakov-oleg/charts/cnpg-pg-doorman --version <new version> | kubectl apply --server-side --force-conflicts -f -
   ```

   With `manifest.yaml` the CRD is updated together with the plugin.

3. Release one cluster: remove the annotation, and the `sidecarImage` parameter if you set it.

   ```bash
   kubectl annotate cluster <name> -n <namespace> cnpg.io/reconcilePodSpec-
   kubectl get pods -n <namespace> -l cnpg.io/cluster=<name> \
     -o custom-columns='NAME:.metadata.name,SIDECAR:.spec.initContainers[?(@.name=="pg-doorman")].image'
   ```

   Check that the cluster is healthy, that clients connect through the pooler and that `pg_doorman_wrapper_config_stale` is `0`.

4. Release the remaining clusters in the same way.

Do not keep the annotation after the upgrade: it also holds back your own changes to the pod specification, such as new resource limits.

## Rollback

For one cluster, set `sidecarImage` to the previous image. CNPG replaces its pods, the other clusters are not affected:

```yaml
spec:
  plugins:
    - name: pg-doorman.cnpg.io
      parameters:
        configName: my-cluster-doorman
        sidecarImage: ghcr.io/ermakov-oleg/cnpg-pg-doorman-wrapper:<previous version>
```

For the whole installation, hold the clusters back as above, install the previous plugin release and release the clusters one by one.

Save the `PgDoorman` resources before you apply an older CRD (`kubectl get pgdoorman -A -o yaml`): Kubernetes drops the fields that the older CRD does not know when a resource is written the next time. Apply the CRD after the older plugin, and never delete the CRD, because that deletes all `PgDoorman` resources.
