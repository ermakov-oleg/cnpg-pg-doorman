# Rehearsal before production

This exercise shows how the pooler behaves in your environment before application traffic depends on it. It takes about an hour. Use a disposable cluster and synthetic data. The e2e suite runs the same steps with the same manifests.

## 1. Record the versions

The e2e tests of a release cover the minimum versions from the [README](../README.md#prerequisites) and the current ones from [Taskfile.yml](../Taskfile.yml) (`E2E_KUBERNETES_VERSION`, `CNPG_VERSION`, `E2E_POSTGRES_VERSION`). The pg_doorman version is part of the sidecar image. Write down what you run:

```bash
kubectl version
kubectl get deployment -n cnpg-system \
  -o custom-columns='NAME:.metadata.name,IMAGE:.spec.template.spec.containers[*].image'
```

Install a fixed plugin version, not `latest`, and keep `inPlaceUpgrades` at `false`, so that nothing changes during the exercise.

## 2. Create the cluster

```bash
kubectl create namespace rehearsal
kubectl config set-context --current --namespace rehearsal
kubectl apply -f examples/rehearsal/cluster.yaml
kubectl wait cluster/rehearsal --for=condition=Ready --timeout=10m
kubectl wait pgdoorman/rehearsal-doorman --for=condition=Rendered --timeout=1m
kubectl apply -f examples/rehearsal/load.yaml
kubectl wait pod/load-client --for=condition=Ready --timeout=3m
```

Change the PostgreSQL image, the resources, the storage class, `max_connections` and the pool sizes to the values you plan for production.

`Rendered` only means that the configuration was written. Check fresh logins and writes through both Services:

```bash
for host in rehearsal-rw rehearsal-doorman-rw; do
  kubectl exec load-client -- env PGHOST=$host psql -c 'CREATE TABLE IF NOT EXISTS smoke (at timestamptz)' \
    -c 'INSERT INTO smoke VALUES (now()) RETURNING pg_is_in_recovery()'
done
```

## 3. Estimate the connections to PostgreSQL

pg_doorman opens a separate pool for every pair of database and role. On the primary it needs at most the sum over all databases in `spec.pools` of:

- `defaultPoolSize` for every role that logs in through `authQuery`, 40 by default;
- `poolSize` for every entry in `users`, 20 by default;
- `authQuery.poolSize` connections for the authentication queries, 2 by default.

For example, two databases with three roles each need up to 2 × (3 × 40 + 2) = 244 connections. While pg_doorman restarts, the old process can still hold its connections.

This sum, the direct connections of other clients and a reserve of about 20 for CNPG, monitoring and `superuser_reserved_connections` must stay below `max_connections` of PostgreSQL. To be able to go back to direct connections, `max_connections` must also fit all application connections without the pooler. Otherwise the rollback in step 6 does not work for the whole traffic.

## 4. Collect the metrics

With the Prometheus Operator, apply [examples/podmonitor-example.yaml](../examples/podmonitor-example.yaml) with the name of the cluster changed to `rehearsal`. It scrapes pg_doorman and the wrapper. Watch:

| What | Query |
| ---- | ----- |
| Waiting for a pooled connection, p99 | `histogram_quantile(0.99, sum by (le, user, database) (rate(pg_doorman_pools_wait_duration_seconds_bucket[5m])))` |
| Query duration, p99 | `histogram_quantile(0.99, sum by (le, user, database) (rate(pg_doorman_pools_query_duration_seconds_bucket[5m])))` |
| Clients and connections to PostgreSQL | `sum by (status) (pg_doorman_pools_clients)`, `sum by (status) (pg_doorman_pools_servers)` |
| Errors | `sum by (sqlstate) (rate(pg_doorman_pools_errors_total[5m]))` |
| Rejected clients | `sum by (reason) (rate(pg_doorman_listener_rejections_total[5m]))` |
| Pooler does not accept connections | `pg_doorman_wrapper_pooler_up == 0` |
| Configuration not applied | `pg_doorman_wrapper_config_stale == 1` |
| Restarts of the pg_doorman process | `increase(pg_doorman_wrapper_process_restarts_total[15m]) > 0` |
| Memory and CPU of the sidecar | `container_memory_working_set_bytes{container="pg-doorman"}`, `rate(container_cpu_usage_seconds_total{container="pg-doorman"}[5m])` |

## 5. Measure

`load.sh <seconds> [pgbench options]` runs short write transactions with `CLIENTS` clients and prints one line with the number of transactions, latency percentiles in milliseconds and errors. The number of clients is in `rehearsal-load-env`.

```bash
kubectl exec load-client -- env PGHOST=rehearsal-rw pgbench -i -s 10 -q
for host in rehearsal-rw rehearsal-doorman-rw; do
  kubectl exec load-client -- env PGHOST=$host bash /load/load.sh 60      # steady load
  kubectl exec load-client -- env PGHOST=$host bash /load/load.sh 30 -C   # a new connection per transaction
done
```

For orientation, one run of the e2e tests with 20 clients on a shared CI machine, where the clients, PostgreSQL and the pooler compete for the same 4 CPUs:

| | Direct | Pooler |
| --- | --- | --- |
| Steady load, p50 / p99 | 4.4 / 18 ms | 5.9 / 17 ms |
| Steady load, transactions per second | 3485 | 2964 |
| New connection per transaction, p50 / p99 | 80 / 266 ms | 65 / 118 ms |
| New connection per transaction, transactions per second | 146 | 234 |

Repeat it with the number of clients you expect, and with twice as many. Note for both paths p50, p95 and p99, `failed` and `aborted`, and the memory, CPU and connections of the sidecar at the peak. The difference between the two paths is the cost of the pooler. Replace the built-in transaction with your own (`load.sh 60 -f <file>`) if the application does something else, especially if it uses features that need a session, such as `LISTEN`, session advisory locks or `SET`.

## 6. Move traffic and move it back

Set the stop criteria before you start, for example:

- more failed transactions or connections than on the direct path;
- p99 more than an agreed amount above the direct path for 5 minutes;
- p99 of the wait for a pooled connection above 100 ms for 5 minutes: the pool is too small;
- sidecar memory above 80% of its limit, or any restart of the sidecar container;
- `pg_doorman_wrapper_config_stale` is `1` for more than 5 minutes.

The number of pods sets the share of traffic on each path:

```bash
kubectl scale deployment load-direct --replicas=4      # everything direct: enough capacity?
kubectl scale deployment load-pooler --replicas=1      # a quarter through the pooler
kubectl scale deployment load-direct --replicas=3
kubectl logs -f -l app=load-pooler --prefix            # and app=load-direct

time (kubectl scale deployment load-direct --replicas=4 &&
  kubectl rollout status deployment load-direct &&
  kubectl scale deployment load-pooler --replicas=0)   # everything back
```

Every line must show `status=0 failed=0 aborted=0`. Note the time of the last command: together with the time until somebody decides, this is your recovery time. For a real application the switch is the host name in its configuration, so measure how long its rollout takes.

Repeat the move while you delete the primary pod, and compare the interruption with the [README](../README.md#failover-and-switchover).

## 7. Revert the installation

Rehearse each way back once:

| Problem | Way back |
| ------- | -------- |
| The pooler, for one application | Point it back to `<cluster>-rw` |
| A `PgDoorman` change | Apply the previous manifest. A configuration that cannot be used is not applied in the first place |
| A sidecar version | [Roll back the image of one cluster](upgrades.md#rollback) |
| A plugin version | [Roll back the installation](upgrades.md#rollback), including the CRD |
| The plugin in one cluster | [Remove it](../README.md#removing-the-plugin). CNPG replaces the pods, so do it after the clients moved to `-rw` |

Delete the exercise with `kubectl delete namespace rehearsal`.

## Ready for production

- [ ] Peak connections fit into `max_connections`, with and without the pooler
- [ ] The sidecar memory limit fits the expected number of clients
- [ ] Alerts exist for the plugin Deployment, restarts of the sidecar, memory and `pg_doorman_wrapper_config_stale`
- [ ] Clients verify the certificate (`sslmode=verify-full`), and `pgHBA` restricts their addresses
- [ ] Clients reconnect after a failover
- [ ] The stop criteria are written down, and somebody knows how to move the traffic back
- [ ] The plugin version is pinned, and upgrades go [one cluster at a time](upgrades.md)
