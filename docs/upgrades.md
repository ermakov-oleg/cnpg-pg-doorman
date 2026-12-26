# Upgrading the plugin

The plugin and the sidecar have separate versions. Upgrade the plugin first and keep the sidecar version, try the new sidecar in a few clusters, then make it the default for all others. This page shows how, and how to go back.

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

The default sidecar version is the chart value `sidecarImage.tag`. When it is empty, it follows the chart version: a plugin upgrade then replaces the pods of all clusters at once. For a staged upgrade, set it in your values file from the start:

```yaml
sidecarImage:
  tag: v0.5.0
```

1. **Upgrade the plugin**: update the CRD, then upgrade to the new chart version and leave `sidecarImage.tag` as it is. No PostgreSQL pod is replaced. Helm installs the CRD only once and never updates it:

   ```bash
   helm show crds oci://ghcr.io/ermakov-oleg/charts/cnpg-pg-doorman --version <new version> | kubectl apply --server-side --force-conflicts -f -
   ```

2. **Try the new sidecar** in the clusters you choose. CNPG replaces only their pods:

   ```yaml
   spec:
     plugins:
       - name: pg-doorman.cnpg.io
         parameters:
           configName: my-cluster-doorman
           sidecarImage: ghcr.io/ermakov-oleg/cnpg-pg-doorman-wrapper:<new version>
   ```

   ```bash
   kubectl get pods -n <namespace> -l cnpg.io/cluster=<name> \
     -o custom-columns='NAME:.metadata.name,SIDECAR:.spec.initContainers[?(@.name=="pg-doorman")].image'
   ```

   Check that the cluster is healthy, that clients connect through the pooler and that `pg_doorman_wrapper_config_stale` is `0`.

3. **Change the default**: set `sidecarImage.tag` to the new version. CNPG updates the remaining clusters. The clusters from step 2 keep their pods, also when you remove their `sidecarImage` parameter afterwards.

CNPG starts the update of all remaining clusters at the same time. To spread it, set `CLUSTERS_ROLLOUT_DELAY` in the [configuration of the CNPG operator](https://cloudnative-pg.io/documentation/current/operator_conf/), or continue with the parameter cluster by cluster before you change the default.

While the versions differ, do not use `PgDoorman` fields that are new in the plugin release: a pooler that starts with the older sidecar may reject them. Turn `inPlaceUpgrades` off for a staged upgrade. With it the new pg_doorman arrives in running sidecars together with the plugin.

`manifest.yaml` contains the CRD and always sets the sidecar image of its release as the default, so use the chart for a staged upgrade.

### Releases that change the container

A release can also change the injected container itself, for example its ports or volumes. The release notes say so. Such a plugin upgrade replaces the pods of all clusters even if the sidecar version stays. To release the clusters one by one, stop CNPG from comparing pod specifications before the upgrade, and remove the annotation cluster by cluster afterwards:

```bash
kubectl annotate cluster --all -n <namespace> cnpg.io/reconcilePodSpec=disabled
kubectl annotate cluster <name> -n <namespace> cnpg.io/reconcilePodSpec-
```

A pod that is created for another reason, such as a node drain, gets the new container anyway. Do not keep the annotation: it also holds back your own changes, such as new resource limits.

## Rollback

- **A cluster from step 2:** remove the `sidecarImage` parameter. The cluster returns to the default version.
- **One cluster after step 3:** set its `sidecarImage` parameter to the previous version.
- **All clusters:** set `sidecarImage.tag` back to the previous version. Roll back the plugin itself only after that.

Save the `PgDoorman` resources before you apply an older CRD (`kubectl get pgdoorman -A -o yaml`): Kubernetes drops the fields that the older CRD does not know when a resource is written the next time. Apply the CRD after the older plugin, and never delete the CRD, because that deletes all `PgDoorman` resources.
