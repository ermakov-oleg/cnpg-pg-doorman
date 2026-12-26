# cnpg-pg-doorman

A [CloudNativePG](https://cloudnative-pg.io/) plugin that injects [pg_doorman](https://github.com/ozontech/pg_doorman) connection pooler as a sidecar into PostgreSQL pods.

![Maturity: alpha](https://img.shields.io/badge/maturity-alpha-orange)
![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue)

## Overview

CloudNativePG provides connection pooling through its `Pooler` CRD, which deploys PgBouncer as a separate Deployment, but doesn't offer per-pod pooling as a sidecar. **cnpg-pg-doorman** uses the CNPG plugin API to inject a [pg_doorman](https://github.com/ozontech/pg_doorman) sidecar — a high-performance connection pooler written in Rust — into every PostgreSQL pod.

The plugin consists of two components:

- **Plugin Server** — a gRPC server the CNPG controller talks to. It injects the pg_doorman sidecar via lifecycle hooks, blocks cluster creation until the corresponding `PgDoorman` CR exists, and (leader-elected) renders the CR and its referenced Secrets into a per-cluster `<cluster>-doorman-config` Secret.
- **Wrapper sidecar** — supervises the pg_doorman process inside each PostgreSQL pod: applies configuration from the mounted Secret (SIGHUP hot-reload; non-reloadable fields restart the process, which closes client sessions), restarts it on crash, and drops pooler sessions when the instance is demoted. It has no Kubernetes client of its own, so PostgreSQL pods need zero RBAC.

```
┌──────────────────┐   gRPC   ┌──────────────────────────┐
│ CNPG Controller  │◄────────►│ pg-doorman Plugin Server │
│ Manager          │          │ (Deployment)             │
└────────┬─────────┘          └────────────┬─────────────┘
         │ manages                         │ renders PgDoorman CR
         ▼                                 ▼ and referenced Secrets
┌────────────────────────────────┐    ┌──────────────────────┐
│ PostgreSQL Pod                 │    │ <cluster>-doorman-   │
│                                │◄───┤ config Secret        │
│ Client ─► :6432 ────► :5432    │    └──────────────────────┘
│        (pg_doorman) (postgres) │
└────────────────────────────────┘
```

## Features

- **CRD-based configuration** — pooler settings are managed through the `PgDoorman` custom resource
- **Hot-reload** — configuration changes are applied without pod restarts
- **Dynamic authentication** — reuses PostgreSQL password verification via `auth_query`
- **Static user credentials** — passwords can be referenced from Kubernetes Secrets
- **Transaction & session pool modes** — configurable per database pool
- **Client TLS** — pg_doorman terminates TLS on the pooler port using the CNPG server certificate, so `sslmode=verify-full` clients work through the pooler Service
- **Client access rules** — TLS can be required, and `pg_hba` style rules restrict clients by address, database and user
- **Prometheus metrics** — built-in metrics endpoint for monitoring
- **In-place binary upgrades** — opt-in upgrades of the pg_doorman binary without pod restarts, see [docs/in-place-upgrades.md](docs/in-place-upgrades.md)

## Prerequisites

- Kubernetes 1.33+, the oldest version [tested with CloudNativePG 1.31](https://cloudnative-pg.io/documentation/current/supported_releases/)
- [CloudNativePG](https://cloudnative-pg.io/) 1.31+
- [cert-manager](https://cert-manager.io/)

## Installation

Every [GitHub Release](https://github.com/ermakov-oleg/cnpg-pg-doorman/releases) ships a `manifest.yaml` with image references pinned to the released multi-arch images on `ghcr.io`:

```bash
kubectl apply --server-side -f https://github.com/ermakov-oleg/cnpg-pg-doorman/releases/latest/download/manifest.yaml
```

This installs the CRD, RBAC, TLS certificates, and the plugin Deployment into the `cnpg-system` namespace.

### Install with Helm

The same manifests are packaged as a Helm chart, published to `ghcr.io` as an OCI artifact by every release:

```bash
helm install cnpg-pg-doorman oci://ghcr.io/ermakov-oleg/charts/cnpg-pg-doorman \
  --namespace cnpg-system --create-namespace
```

Image tags default to the chart `appVersion` (the release tag), so a released chart pulls the matching plugin and wrapper images. See `chart/values.yaml` for the configurable values (images, replicas, resources, PDB, scheduling).

The plugin must be installed into the namespace where the CloudNativePG operator runs (usually `cnpg-system`).

> **Note**: do not `kubectl apply -k` the raw `kubernetes/` directory — it is the development kustomization with local `:testing` image names and is guaranteed to ImagePullBackOff outside the e2e setup. Building your own images is covered in [Development](#development).

## Quick Start

Both the `PgDoorman` CR and the CNPG `Cluster` must be in the same namespace.

1. Create a `PgDoorman` resource with your pooler configuration:

```yaml
apiVersion: pg-doorman.cnpg.io/v1alpha1
kind: PgDoorman
metadata:
  name: my-cluster-doorman
spec:
  clusterRef:
    name: my-cluster
  pools:
    app:
      authQuery:
        user: doorman_auth
```

Without `passwordSecretRef` the plugin generates a `kubernetes.io/basic-auth`
Secret named `my-cluster-doorman-auth` with a random password for the
`doorman_auth` role — no secret material has to live in your manifests
(GitOps-friendly). See [Rotating the auth password](#rotating-the-auth-password).

To bring your own password instead, create the Secret yourself and point
`authQuery.passwordSecretRef` at it:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: my-cluster-doorman-auth
  labels:
    # Required: the render controller only accepts secrets labeled as
    # belonging to the cluster (confused-deputy guard).
    cnpg.io/cluster: my-cluster
type: kubernetes.io/basic-auth
stringData:
  username: doorman_auth
  password: "generate-a-strong-password-here"
```

The `username` must match `authQuery.user`, because CNPG applies the password
only to that role. On a mismatch the `PgDoorman` reports `Rendered=False` with the
reason `AuthSecretFailed`, and the pooler keeps its last config until you fix
the Secret or the user.

2. Create a CNPG `Cluster` that references the plugin:

```yaml
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: my-cluster
spec:
  instances: 3

  plugins:
    - name: pg-doorman.cnpg.io
      parameters:
        poolerPort: "6432"
        metricsPort: "9127"
        configName: "my-cluster-doorman"

  managed:
    services:
      additional:
        # CNPG creates the pooler Service and adds its DNS names to the
        # server certificate it issues.
        - selectorType: rw
          serviceTemplate:
            metadata:
              name: my-cluster-doorman-rw
            spec:
              ports:
                - name: pooler
                  port: 5432
                  targetPort: 6432 # the poolerPort plugin parameter
                  protocol: TCP
    roles:
      # CNPG keeps the doorman_auth password in sync with the Secret
      # (generated by the plugin, or your own), including rotation.
      - name: doorman_auth
        login: true
        inherit: false
        passwordSecret:
          name: my-cluster-doorman-auth

  postgresql:
    pg_hba:
      # doorman_auth authenticates with its password (from the Secret above)
      - host all doorman_auth 127.0.0.1/32 scram-sha-256

  bootstrap:
    initdb:
      database: app
      owner: app
      postInitSQL:
        - CREATE ROLE doorman_auth WITH LOGIN NOINHERIT
        # CNPG revokes CONNECT from PUBLIC
        - GRANT CONNECT ON DATABASE postgres TO doorman_auth
        # One transaction: PostgreSQL grants EXECUTE on new functions to
        # PUBLIC, so the function must never be visible before the REVOKE.
        # No dollar quoting: CNPG passes the SQL in the container command,
        # where Kubernetes turns $$ into $.
        - |
          BEGIN;
          CREATE OR REPLACE FUNCTION public.doorman_auth_query(username TEXT)
          RETURNS TABLE (usename name, passwd text)
          SECURITY DEFINER
          SET search_path = pg_catalog, pg_temp
          LANGUAGE SQL
          AS 'SELECT s.usename, s.passwd FROM pg_catalog.pg_shadow s
              WHERE s.usename = $1 AND NOT s.usesuper AND NOT s.userepl';
          REVOKE ALL ON FUNCTION public.doorman_auth_query(TEXT) FROM PUBLIC;
          GRANT EXECUTE ON FUNCTION public.doorman_auth_query(TEXT) TO doorman_auth;
          COMMIT;

  storage:
    size: 10Gi
```

> **Security note**: do NOT use a `trust` pg_hba rule for `doorman_auth`. The
> pod network namespace is shared with all sidecars, and the `SECURITY DEFINER`
> auth function exposes password hashes of every role — always require
> `scram-sha-256` with a real password as shown above.

#### Auth function privileges

`doorman_auth_query` runs with the privileges of its owner and returns password
hashes, so only the authentication role may execute it. PostgreSQL grants
`EXECUTE` on every new function to `PUBLIC`, see
[Writing SECURITY DEFINER Functions Safely](https://www.postgresql.org/docs/current/sql-createfunction.html#SQL-CREATEFUNCTION-SECURITY).

The example revokes that grant in the same transaction that creates the function.
To check the privileges, run this in the database that contains the function
(`postgres` in the example). The first column must be `t`, the second `f`:

```sql
SELECT has_function_privilege('doorman_auth', 'public.doorman_auth_query(text)', 'EXECUTE'),
       has_function_privilege('app', 'public.doorman_auth_query(text)', 'EXECUTE');
```

#### Database access

CloudNativePG does not let every role connect to the `postgres` and application
databases. Two kinds of role need `CONNECT`:

- `doorman_auth`, on the database set in `authQuery.database` (default `postgres`);
- every application role, on the databases it uses through the pooler. The owner
  of a database already has it.

The example grants it to `doorman_auth` at bootstrap, where the role is created
by `postInitSQL`. A role created only through `managed.roles` does not exist yet
at that point: run `GRANT CONNECT ON DATABASE postgres TO doorman_auth` as a
superuser after CNPG has created it.

#### Rotating the auth password

- If the plugin generated the Secret, delete it. The plugin creates it again with
  a new password.
- If you created the Secret, change its `password`.

CNPG sets the new password on the role, and pods receive it within about a
minute. Open connections stay, also inside a transaction. Until both sides have
the same password, a new login can fail with
`Authentication service unavailable`, so clients must retry.

#### Changing the auth role

This replaces the role itself. Clients see the same as during a password rotation.


1. As a superuser, create the new role and grant it the same access:

   ```sql
   CREATE ROLE doorman_auth_new LOGIN NOINHERIT;
   GRANT CONNECT ON DATABASE postgres TO doorman_auth_new;
   GRANT EXECUTE ON FUNCTION public.doorman_auth_query(TEXT) TO doorman_auth_new;
   ```

2. Add the role to `managed.roles` with the same `passwordSecret` and change
   `authQuery.user`. The plugin updates the `username` in the Secret it generated
   and keeps the password, then CNPG sets the password of the new role. If you
   created the Secret yourself, change its `username` too.
3. When logins through the pooler work, remove the old role.

See the [examples/](examples/) directory for more configuration samples.

### Connecting to pg_doorman

pg_doorman listens on port `6432` inside each PostgreSQL pod. The standard CNPG Services still point to PostgreSQL on port `5432`. The `<cluster>-doorman-rw` Service from the Quick Start (port `5432`, targeting the pooler on the primary instance) is a drop-in replacement for `<cluster>-rw`.

CNPG manages this Service through `spec.managed.services.additional`; the plugin does not create or change it. The name is yours to choose, but `targetPort` must match `poolerPort`. When you remove the plugin, remove the Service entry as well, otherwise it keeps pointing at a port nobody listens on.

For in-pod communication (e.g. from application sidecars), connect to `localhost:6432`.

> **TLS**: the certificate CNPG issues covers the names of its managed Services,
> so `sslmode=verify-full` works with `<service>`, `<service>.<namespace>` and
> `<service>.<namespace>.svc`. Clients verify it with `ca.crt` from the
> `<cluster>-ca` Secret. For other names, such as an external load balancer, use
> `spec.certificates.serverAltDNSNames`. A certificate of your own
> (`spec.certificates.serverTLSSecret`) must contain every name clients use for
> the pooler Service.

> **Certificate rotation**: when the server certificate changes, the wrapper
> checks the new certificate and key as a pair and restarts pg_doorman, because
> pg_doorman reads them only at start. An unusable pair keeps the current one and
> sets `pg_doorman_wrapper_config_stale` to `1`. CNPG renews its own certificates
> 7 days before they expire, by default every 83 days.

> **What closes client connections**: every restart of the pg_doorman process
> closes all client connections of that pod at once, also in the middle of a
> transaction. New connections fail until the process is up again, usually for
> less than a second. pg_doorman restarts when the server certificate,
> `workerThreads`, `maxConnections` or `tlsMode` changes, on an
> [in-place upgrade](#in-place-pg_doorman-upgrades) and when the instance is
> demoted. Other settings are applied without a restart. Clients must reconnect
> and retry the interrupted transaction.

> **Propagation latency**: configuration changes reach pods via the kubelet's
> Secret volume sync, typically within ~1 minute.

> **Failover behavior**: when an instance is demoted (failover/switchover), the
> wrapper restarts pg_doorman on that pod to drop long-lived client
> sessions — otherwise they would keep hitting the demoted (now read-only)
> instance forever. Clients must implement reconnect-on-error; on reconnect the
> Service routes them to the new primary.

> **Missing configuration**: PostgreSQL starts and stays ready without the
> pooler configuration. If the `<cluster>-doorman-config` Secret or the server
> TLS Secret is missing or invalid when a pod starts, the pooler of that pod
> stays offline and retries at least every 30 seconds. The pod and the cluster
> look healthy, but the `PgDoorman` reports `PoolersReady=False` with the names of
> the pods, and `Rendered` shows why the Secret cannot be rendered. See
> [Is the pooler up?](#is-the-pooler-up). A deleted Secret is rendered again automatically.

> **Rejected configuration**: the plugin tests every configuration with its own
> pg_doorman binary before it updates the `<cluster>-doorman-config` Secret. If
> pg_doorman rejects a value, the Secret keeps the last good configuration. Running
> poolers and pods that start later use that one. The `PgDoorman` reports
> `Rendered=False` with the reason `ConfigRejected` and the error from pg_doorman.
> The sidecar tests the configuration again with the binary that it runs, which
> matters when the sidecar image has another version of pg_doorman.

### Client access

pg_doorman connects to PostgreSQL through `localhost`. The `pg_hba` rules of the
cluster therefore see every pooled client as a local connection: rules for client
addresses, `hostssl` and `hostnossl` do not work for them. Set these restrictions
in the `PgDoorman` resource:

```yaml
spec:
  general:
    tlsMode: require # the default is allow
    pgHBA:
      - hostssl app app 10.0.0.0/8 scram-sha-256
      - hostssl pgdoorman admin 10.1.2.0/24 scram-sha-256
```

- **TLS.** By default the pooler accepts clients with and without TLS, like a
  CNPG cluster does. With `tlsMode: require` it rejects clients that connect with
  `sslmode=disable`. The libpq default, `sslmode=prefer`, uses TLS in both modes.
  Changing the mode restarts pg_doorman, and clients reconnect.
- **Rules** have the form `type database user address method`. The type is `host`,
  `hostssl` or `hostnossl`, database and user are `all` or a comma-separated list,
  the address is a CIDR range and the method is `scram-sha-256`, `md5` or `reject`.
  The first matching rule decides, a client without a matching rule is rejected.
  As in PostgreSQL, `md5` also accepts roles with a SCRAM password. Regular
  expressions and `cert` are not supported: pg_doorman has neither.
  New rules apply to new connections only.
- **PostgreSQL must accept the pooler.** If `spec.postgresql.pg_hba` of the
  `Cluster` ends with a `reject` rule, put
  `host all all 127.0.0.1/32 scram-sha-256` before it (`md5` if roles still have
  MD5 passwords). Otherwise PostgreSQL rejects every pooled client.
- **The admin console** is the database `pgdoorman` and needs its own rule. The
  rules also apply to connections from inside the pod.
- **An invalid rule** is not applied: `Rendered` becomes `False`, and the pooler
  keeps its last configuration.
- **Client addresses.** Inside the Kubernetes cluster the pooler normally sees the
  pod address. A load balancer or a node port can replace it with a node address,
  unless the Service sets `externalTrafficPolicy: Local`.

A NetworkPolicy can restrict access before the connection reaches the pooler. It
must allow `poolerPort` from the clients and keep the ports CNPG needs open.

Superusers and replication roles cannot log in through the pooler, because the
`auth_query` function from the Quick Start does not return them. Use the `<cluster>-rw`
Service for administration and replication. If you write your own function, keep
the `usesuper` and `userepl` conditions: with them, a leaked superuser password
cannot be used through the pooler. Roles listed in `pools.<db>.users` are not
checked by the function.

### Removing the plugin

Point clients back to `<cluster>-rw` first. Then remove the plugin from
`spec.plugins` (or set `enabled: false`) together with the pooler Service entry:
CNPG deletes the Service and replaces the pods one by one without the sidecar.

The `PgDoorman` then reports `Rendered=False` with the reason `NotInUse` and can
be deleted. The `<cluster>-doorman-config` and `<cluster>-doorman-auth` Secrets
stay until the Cluster is deleted: pods that are not replaced yet and
`managed.roles` still use them. When you enable the plugin again, both are reused.

### Failover and switchover

When the primary changes, clients behind the pooler Service see the same as
clients of `<cluster>-rw`: open sessions end, and new connections fail until the
new primary accepts writes. Measured by the e2e tests with two instances in kind,
as the longest time between two successful writes:

| Event | Pooler Service | `-rw` Service |
| ----- | -------------- | ------------- |
| Switchover | 4.0 s | 4.3 s |
| Loss of the primary pod | 3.1 s | 3.1 s |

These are not guarantees: a lost node or network partition also needs the time
CNPG takes to detect it. For the application this means:

- Reconnect after an error, with a connect timeout of a few seconds and a short
  pause between the attempts.
- Repeat a transaction only if that is safe: when the connection ends during
  `COMMIT`, the application does not know its result.

### What can delay a failover

The CNPG operator elects a new primary at the end of its reconcile loop, so an
error earlier in the loop delays the failover:

- **The plugin is unreachable.** CNPG calls the plugin's gRPC server on every
  reconcile of a cluster that uses it. Keep at least two replicas (the default)
  and alert on the availability of the plugin Deployment. The cluster shows the
  phase `Cluster cannot proceed to reconciliation due to an error while interacting with plugins`.
  Without the plugin the running clusters keep serving, but a lost primary is not
  replaced and its Services accept no writes. CNPG continues within seconds after
  the plugin is back. If the plugin cannot be restored, remove it from the
  `Cluster`, see [Removing the plugin](#removing-the-plugin).
- **A managed Service cannot be reconciled**, for example because its name is
  already taken by a Service of another owner. This applies to the pooler
  Service in the same way as to the Services CNPG creates itself. Alert on
  `controller_runtime_reconcile_errors_total{controller="cluster"}` of the CNPG
  operator. Plugin errors do not increment this counter.

An invalid or missing `PgDoorman` holds the creation of a new cluster only. For a
running cluster the plugin logs the problem and lets CNPG continue.

### Sidecar memory

The default limit of `512Mi` fits the default `maxConnections` of 2000. Measured
with TLS clients that run a 1 KB query every 5 seconds:

| Clients | Memory of the sidecar |
| ------- | --------------------- |
| 0       | 19 MiB                |
| 1000    | 104 MiB               |
| 2000    | 203 MiB               |
| 4000    | 380 MiB               |
| 8000    | 725 MiB               |

Plan the limit for more clients as the sum of:

- 20 MiB for the processes and the pg_doorman binary, which lies in a memory
  volume, plus 12 MiB for a second copy during an in-place upgrade;
- 256 MiB for query buffers. pg_doorman caps them itself at this size, and only
  large queries and results use them;
- 0.1 MiB per client connection.

For example, 8000 clients need `sidecarMemoryLimit: 1200Mi`. Set
`sidecarMemoryRequest` to the usage you see in normal operation: a pod above its
request is evicted earlier when the node runs out of memory.

### When the sidecar stops

The pooler runs in the PostgreSQL pod, and Kubernetes counts it in the readiness
of the pod. When the sidecar container stops, for example because it exceeds its
memory limit:

- PostgreSQL keeps running and is not restarted, but the pod is not Ready. Until
  the sidecar is back, the instance leaves **all** Services, including `-rw` and
  `-ro`. Open direct sessions stay, pooled sessions are closed.
- Kubernetes restarts the container. The first restart is immediate, repeated
  ones wait 10 seconds and then up to 5 minutes. In the e2e tests the pod was not
  Ready for less than a second after an exit and for 12 seconds after a second
  stop in a row.
- CNPG does not fail over while PostgreSQL itself is healthy, and does not
  replace a pod that is not Ready. If the sidecar cannot start at all, correct
  its parameters and delete the pod yourself.

A crash of the pg_doorman process alone does not stop the container: the wrapper
starts it again and the pod stays Ready.

Alert on restarts of the `pg-doorman` container, for example with kube-state-metrics:

```promql
increase(kube_pod_init_container_status_restarts_total{container="pg-doorman"}[15m]) > 0
```

and on its memory usage close to the limit (`container_memory_working_set_bytes`).

## Monitoring

### Is the pooler up?

A pooler that is down does not make the pod NotReady: that would take a healthy
PostgreSQL out of all Services. The state of the cluster therefore says nothing
about the pooler. Look at the `PgDoorman` instead:

```console
$ kubectl get pgdoorman
NAME                 RENDERED   POOLERS READY   AGE
my-cluster-doorman   True       False           12d
```

The plugin asks every sidecar about its pooler every 30 seconds and sets the
`PoolersReady` condition:

| Status    | Meaning |
| --------- | ------- |
| `True`    | The poolers of all instances accept connections |
| `False`   | At least one pooler is offline. The message names the pods and the reasons, and a Warning event is recorded |
| `Unknown` | A sidecar does not answer, for example because its pod has no sidecar yet. A NetworkPolicy must allow port `8081` of the database pods from the namespace of the plugin |

[examples/prometheusrule-example.yaml](examples/prometheusrule-example.yaml) has
alerts for poolers that are down, configurations that are not applied, crashes
and rejected clients. They use the metrics below and do not depend on the plugin.

### Metrics

pg_doorman exposes Prometheus metrics on the `metricsPort` (default `9127`),
declared as the named container port `pgd-metrics` on the sidecar. The
PodMonitor CNPG creates for the cluster scrapes only the postgres container —
add a separate scrape config for the pooler, e.g.
[examples/podmonitor-example.yaml](examples/podmonitor-example.yaml).

The wrapper exposes its own metrics on the health port `8081` (`/metrics`,
container port `pgd-wrapper`, scraped by the same example):
`pg_doorman_wrapper_pooler_up`, `pg_doorman_wrapper_reloads_total{result}`, `pg_doorman_wrapper_process_restarts_total`
and `pg_doorman_wrapper_config_stale`. Rendering state is reported on the
`PgDoorman` resource itself: the `Rendered` condition, `status.observedGeneration`
and Events (`kubectl describe pgd <name>`).

## Configuration Reference

### Plugin Parameters

Parameters passed via `spec.plugins[].parameters` in the CNPG Cluster:

| Parameter     | Default | Description                              |
| ------------- | ------- | ---------------------------------------- |
| `poolerPort`  | `6432`  | Port pg_doorman listens on               |
| `metricsPort` | `9127`  | Port for Prometheus metrics              |
| `configName`  | —       | **Required.** Name of the `PgDoorman` CR to watch |
| `sidecarCpuRequest`    | `100m`  | Sidecar CPU request                |
| `sidecarMemoryRequest` | `128Mi` | Sidecar memory request             |
| `sidecarCpuLimit`      | —       | Sidecar CPU limit (unset by default: a hard CPU cap throttles pooled traffic) |
| `sidecarMemoryLimit`   | `512Mi` | Sidecar memory limit; `none` removes it. See [Sidecar memory](#sidecar-memory) |
| `logLevel`             | `info`  | Log level of pg_doorman and the wrapper (`error`/`warn`/`info`/`debug`/`trace`) |
| `sidecarImage`         | `sidecarImage` of the chart | Sidecar image of this cluster, for a [staged upgrade or a rollback](docs/upgrades.md) |
| `inPlaceUpgrades`      | `false` | Upgrade the pg_doorman binary of running sidecars without a pod restart |

### PgDoorman CRD

#### Top-level

| Field        | Description |
| ------------ | ----------- |
| `clusterRef` | **Required, immutable.** Name of the CNPG `Cluster` this configuration belongs to. Admission rejects a Cluster whose `configName` points at a PgDoorman owned by another cluster. |

#### Pool Settings (`spec.pools.<db>`)

| Field             | Default       | Description                                |
| ----------------- | ------------- | ------------------------------------------ |
| `poolMode`        | `transaction` | Pooling mode (`transaction` or `session`)  |
| `defaultPoolSize` | `40`          | Data pool size per auth_query user (`auth_query.pool_size`) |
| `authQuery`       | —             | Auth query configuration (see below)       |
| `users`           | —             | Static user credentials list (see below)   |

#### Auth Query (`spec.pools.<db>.authQuery`)

| Field                | Default                                              | Description                            |
| -------------------- | ---------------------------------------------------- | -------------------------------------- |
| `user`               | —                                                    | **Required.** PostgreSQL user for auth queries |
| `query`              | `SELECT * FROM public.doorman_auth_query($1)` | SQL query for authentication           |
| `database`           | `postgres`                                           | Database to run auth queries against   |
| `poolSize`           | `2`                                                  | Executor connections for auth queries (`auth_query.workers`) |
| `passwordSecretRef`  | —                                                    | Secret reference for auth user password |

#### Static User (`spec.pools.<db>.users[]`)

| Field               | Default | Description                            |
| -------------------- | ------- | -------------------------------------- |
| `username`           | —       | **Required.** PostgreSQL username      |
| `passwordSecretRef`  | —       | **Required.** Secret reference for user password |
| `poolSize`           | `20`    | Pool size for this user                |

#### General Settings (`spec.general`)

| Field              | Default     | Description                        |
| ------------------ | ----------- | ---------------------------------- |
| `maxConnections`   | `2000`      | Maximum client connections. Raise it together with the memory limit, see [Sidecar memory](#sidecar-memory) |
| `workerThreads`    | `4`         | Number of worker threads            |
| `connectTimeout`   | `3s`        | Backend connection timeout          |
| `idleTimeout`      | `5m`        | Idle connection timeout             |
| `serverLifetime`   | `5m`        | Backend connection max lifetime     |
| `tlsMode`          | `allow`     | `allow` accepts clients with and without TLS, `require` rejects clients without TLS. See [Client access](#client-access) |
| `pgHBA`            | —           | Access rules for client connections. Without rules, any address may log in. See [Client access](#client-access) |
| `adminUsername`    | `admin`     | Admin console username              |
| `adminPasswordSecretRef` | —   | Secret reference for the admin console password. When unset, the wrapper generates a random per-pod password. |

#### Prometheus (`spec.prometheus`)

| Field     | Default | Description                      |
| --------- | ------- | -------------------------------- |
| `enabled` | `true`  | Enable Prometheus metrics export |

> The metrics port is controlled by the `metricsPort` plugin parameter (default `9127`), not by the CRD.

## Before production

[docs/rehearsal.md](docs/rehearsal.md) is an exercise for a disposable cluster: check logins and writes, measure latency under load and a reconnect burst, move a part of the traffic to the pooler and back.

## Upgrading the plugin

A new sidecar image replaces the PostgreSQL pods of every cluster that uses the plugin. By default it comes with every plugin upgrade; set `sidecarImage.tag` in the chart values to keep it separate. [docs/upgrades.md](docs/upgrades.md) describes how to try a new sidecar in one cluster first, which versions work together and how to roll back.

## In-place pg_doorman upgrades

Opt-in per cluster via the plugin parameter `inPlaceUpgrades: "true"`. When the plugin is upgraded to a release that pins a newer pg_doorman, running sidecars download the new binary from the plugin (sha256-verified), validate it against the current config and restart the pg_doorman process. The pod and PostgreSQL keep running, but client connections through the pooler are closed and must reconnect.

See [docs/in-place-upgrades.md](docs/in-place-upgrades.md) for the full mechanics, security model, client-facing caveats, and how to pin the sidecar image tag so in-place upgrades actually get a chance to run.

## Development

```bash
# Build
go build ./...

# Run unit tests
go test ./internal/... -v

# Generate CRD manifests
task generate

# Run e2e tests (requires Docker, creates a kind cluster)
task e2e

# Compare chart and manifest RBAC (requires helm, kubectl, yq and jq)
task verify-chart

# Test a chart install in kind
task e2e-helm

# Check the binaries and images for known vulnerabilities (requires Docker)
task scan
```

[docs/releasing.md](docs/releasing.md) describes what a release must pass.

## License

Apache-2.0
