# Kubernetes manifests

Plain manifests composed with [Kustomize](https://kustomize.io/) (built into `kubectl`).

```
k8s/
├── base/                     # environment-agnostic
│   ├── kustomization.yaml
│   ├── network-policies.yaml # default-deny ingress, then web app and gateway <- world, services <- gateway, pgbouncer <- db services,
│   │                         # the db services' search feeds <- search-svc, otel-collector <- the app's pods
│   ├── telemetry.env         # OTEL_* settings of every Go service (collector address, sampler)
│   ├── web-app/              # Deployment (nginx), Service, HTTPRoute (app host, /api -> api-gateway), HPA, PDB, ServiceAccount
│   ├── api-gateway/          # Deployment, Service, HTTPRoute, HPA, VPA, PDB, ServiceAccount, config.env
│   ├── users-svc/            # Deployment, Service, HPA, VPA, PDB, ServiceAccount, config.env
│   ├── posts-svc/
│   ├── comments-svc/
│   ├── mailer-svc/
│   ├── search-svc/           # Deployment, Service, HPA, VPA, PDB, ServiceAccount, config.env
│   ├── pgbouncer/            # Deployment, Service, PDB, ServiceAccount, config.env
│   └── otel-collector/       # OpenTelemetry Collector: Deployment, Service, PDB, ServiceAccount, config.yaml
├── components/
│   └── jaeger/               # Jaeger v2, in memory (Deployment, Service, NetworkPolicy, config.yaml): dev and staging
└── overlays/
    ├── dev/                  # namespace dev,  1-3 replicas per service, Jaeger, every trace kept
    ├── staging/              # namespace stg,  2-6 replicas, Jaeger, every trace kept
    └── prod/                 # namespace prod, 3-20 replicas, 10% of traces, external Jaeger
        ├── kustomization.yaml  # namespace, images, secrets, patches
        ├── namespace.yaml      # Pod Security "restricted" enforced
        ├── hpa-patch.yaml      # replica bounds
        ├── route-patch.yaml    # public hostnames (API and web app)
        └── secrets/*.env.example
```

## Cluster prerequisites

* Kubernetes 1.35 or later (in-place pod resize is GA there; 1.33/1.34 have it as beta).
* [metrics-server](https://github.com/kubernetes-sigs/metrics-server), for the HorizontalPodAutoscalers.
* [Vertical Pod Autoscaler](https://github.com/kubernetes/autoscaler/tree/master/vertical-pod-autoscaler) 1.6 or later, for `InPlaceOrRecreate`.
* A [Gateway API](https://gateway-api.sigs.k8s.io/) implementation with a Gateway named `public` in `gateway-system` that has an `https` listener. TLS is terminated there (for example with cert-manager's Gateway support). Change `parentRefs` in `base/api-gateway/httproute.yaml` and `base/web-app/httproute.yaml` if yours is named differently. The implementation must support `URLRewrite` and WebSocket upgrades (Envoy Gateway, Istio, Cilium, NGINX Gateway Fabric and most others do).
* A CNI that enforces NetworkPolicy (Calico, Cilium, ...).

## Deploy

The [Deploy workflow](../.github/workflows/deploy.yml) builds the images, pushes them to GitHub Container Registry and applies these overlays to dev, staging and prod after CI passes on `main`. The main [README](../README.md#continuous-delivery) lists the GitHub Environments and secrets it needs.

To apply an overlay by hand:

```bash
cd k8s/overlays/dev
for f in secrets/*.env.example; do cp "$f" "${f%.example}"; done   # then fill in the values
kustomize edit set image api-gateway=ghcr.io/benjsicam/react-golang-rest-microservices/api-gateway:<commit sha>   # and the other images
kubectl apply -k .
```

`kubectl diff -k .` shows what would change first. The `.env` files are git-ignored. In production, an operator such as External Secrets or Sealed Secrets is a better source for the `database`, `cache`, `entity-cache`, `jwt`, `smtp` and `opensearch` Secrets than files on disk.

Postgres and Redis are not part of these manifests: use managed services or their own operators/charts, and point the `database`, `cache` and `entity-cache` secrets at them. The two Redis secrets name two different instances, because they need opposite eviction policies:

* `cache` (api-gateway): rate limits, refresh sessions, per-account token versions, password reset tokens and the event bus (Redis pub/sub) behind the event streams. Set `maxmemory-policy noeviction`: an evicted token version would make revoked tokens valid again, and an evicted rate limit count would reset the limit.
* `entity-cache` (users-svc, posts-svc, comments-svc): the read cache of records by id. Set a `maxmemory` and `maxmemory-policy allkeys-lru`, and no persistence: everything in it can be read again from Postgres. `CACHE_TTL_SECONDS` in each service's `config.env` sets how long a record stays cached. In the `database` secret, `DB_HOST` stays `pgbouncer` and `DB_DIRECT_HOST`/`DB_DIRECT_PORT` name the Postgres server (see below).

OpenSearch is not part of these manifests either: use a managed service (Amazon OpenSearch Service, Aiven, ...) or the [OpenSearch Kubernetes operator](https://github.com/opensearch-project/opensearch-k8s-operator), version 3, and put its address and credentials in the `opensearch` secret (`OPENSEARCH_URL`, `OPENSEARCH_USERNAME`, `OPENSEARCH_PASSWORD`). Only search-svc uses it. Nothing in it needs a backup: search-svc creates the index when it is missing and fills it from the services' databases. Give search-svc's pods egress to it if your egress is restricted. While it is down, only searches fail: search-svc stops being ready, the gateway answers `GET /search` with 503, and the changes wait in the services' databases until it is back.

## Web app

The web app has a host of its own (`app.example.com`, `dev.app.example.com` and `stg.app.example.com` in the overlays' `route-patch.yaml`). Its HTTPRoute sends `/api/...` to api-gateway, with the prefix taken off (`/api/posts` is the gateway's `/posts`, event streams included), and every other path to the web-app pods, so the API is on the app's own origin: the `SameSite=Strict` cookies go with every request, and the gateway needs no `CORS_ORIGINS`. Each overlay sets the gateway's `PASSWORD_RESET_URL` to the reset page on its host; keep the two in step when you change the hostname. The gateway also stays reachable on its own host, for the Swagger UI (`/docs`) outside production and for other clients.

nginx runs as UID 101 with a read-only root filesystem (its pid and temporary files go to an `emptyDir` on `/tmp`), and needs about 64 MiB.

## Connection pooling

A `pgbouncer` Deployment ([PgBouncer](https://www.pgbouncer.org/) 1.26, `edoburu/pgbouncer` image) pools connections between the services and Postgres in transaction mode.

```
users-svc / posts-svc / comments-svc ──(queries)──> pgbouncer Service ──> Postgres (DB_DIRECT_HOST)
                     └──────────(goose migrations, at startup)──────────┘
```

* It reads the upstream address and credentials from the same `database` Secret (`DB_DIRECT_HOST`, `DB_DIRECT_PORT`, `DB_USERNAME`, `DB_PASSWORD`) and routes every database name to that server. Pool settings are in `base/pgbouncer/config.env`.
* **Sizing.** Each PgBouncer pod opens at most `MAX_DB_CONNECTIONS` (30) server connections, so Postgres sees at most replicas × 30. Replicas are fixed per overlay (dev 1, staging 2, prod 3) rather than autoscaled, because adding poolers adds server connections. Keep replicas × `MAX_DB_CONNECTIONS` below the database's `max_connections`, with headroom for migrations and admin sessions. One PgBouncer process handles thousands of queries per second on a single core.
* **Resiliency.** Service pods keep their connections to PgBouncer through a database restart or failover; queries queue for up to `QUERY_WAIT_TIMEOUT` (30 s) and server connections are recycled hourly (`SERVER_LIFETIME`) and re-resolve DNS every 30 s, so a moved endpoint is picked up. Readiness asks PgBouncer, not Postgres, so a database outage doesn't empty the Service.
* **Rolling restarts.** PgBouncer 1.23+ shuts down gracefully on SIGTERM, waiting for clients to leave; the services' pgx pools close idle connections, and `terminationGracePeriodSeconds` is 60.
* **Network policy.** `pgbouncer-ingress` admits only users-svc, posts-svc and comments-svc on port 5432. Egress stays open, as the services still reach Postgres directly for migrations.
* **TLS.** `SERVER_TLS_SSLMODE=prefer` encrypts the hop to Postgres when it offers TLS. Set `require` or `verify-full` (with a CA file mounted from a Secret) where your database enforces it.
* Hardened like the services: UID 70 (`postgres` in the image), read-only root filesystem, no capabilities. The entrypoint renders `pgbouncer.ini` and `userlist.txt` into a memory-backed `emptyDir` at `/etc/pgbouncer`.

## Tracing

Every Go service sends its spans over OTLP/gRPC to the `otel-collector` Service of its namespace (`base/telemetry.env`), and the collector forwards them to Jaeger. The main [README](../README.md#distributed-tracing) describes what is traced.

```
api-gateway, users-svc, posts-svc, comments-svc, search-svc, mailer-svc ──OTLP──> otel-collector ──OTLP──> jaeger (dev, stg) / your Jaeger (prod)
```

* **Collector.** The Kubernetes distribution of the [OpenTelemetry Collector](https://opentelemetry.io/docs/collector/) (`otel/opentelemetry-collector-k8s`), as a stateless Deployment (gateway mode). Its pipeline, in `base/otel-collector/config.yaml`: `memory_limiter` (80% of the container's memory, with `GOMEMLIMIT` set to the limit), deletion of credential headers, then an OTLP exporter with batching, gzip, a sending queue and retries. Where it sends is `TRACES_ENDPOINT` in the `otel-collector` ConfigMap. Its own metrics (spans accepted, refused, dropped, queued) are on port 8888 for Prometheus; the NetworkPolicy keeps that port closed until you open it to your Prometheus.
* **Resource attributes.** Each pod passes its name, UID, namespace, node, deployment and container to the SDK in `OTEL_RESOURCE_ATTRIBUTES` (downward API), so the collector needs no access to the Kubernetes API (no `k8sattributes` processor, no ClusterRole).
* **Trusted trace context.** The gateway continues the trace context of requests from trusted proxies only (`TRUST_PROXY`, 1 hop here: the Gateway's data plane). If your Gateway implementation traces requests itself (Envoy Gateway, Istio), its span becomes the parent of the gateway's. If it passes a client's `traceparent` header through untouched, strip that header at the Gateway (an `HTTPRoute` `RequestHeaderModifier` filter) so clients cannot choose trace ids or force sampling.
* **Sampling.** Head sampling in the services, `parentbased_traceidratio`: every trace in dev and staging, 10% in prod (`OTEL_TRACES_SAMPLER_ARG` in the overlay's `telemetry` ConfigMap). For tail sampling (keep every trace with an error or a slow span, sample the rest), add the `tail_sampling` processor; it needs every span of a trace on the same collector replica, so put a first tier of collectors with the `loadbalancing` exporter (routing by trace id) in front of it, or run one replica.
* **Jaeger in dev and staging.** `components/jaeger` runs Jaeger v2 with in-memory storage: one replica, the latest 50,000 traces (`JAEGER_MAX_TRACES`), lost on restart. The UI is not exposed: `kubectl -n dev port-forward svc/jaeger 16686`, then http://localhost:16686. Spans reach it from the collector only (`jaeger-ingress` NetworkPolicy).
* **Jaeger in prod.** Prod does not include the component: deploy Jaeger with durable storage (Elasticsearch, OpenSearch, Cassandra, or ClickHouse) with its [Helm chart](https://github.com/jaegertracing/helm-charts) or operator, usually in a namespace of its own shared by every app, and set `TRACES_ENDPOINT` in `overlays/prod/kustomization.yaml` to its OTLP gRPC receiver (`jaeger-collector.observability.svc.cluster.local:4317` there). Across the network, give the exporter TLS: set `TRACES_ENDPOINT_INSECURE=false` and mount the CA. Put the Jaeger UI behind your single sign-on: traces show the API's routes, timings and SQL.
* **Another backend.** The services only speak OTLP to the collector: to send traces to Grafana Tempo, Honeycomb, Datadog or another OTLP-capable backend instead of (or as well as) Jaeger, change the collector's exporters.

## Resources and autoscaling

Starting requests, sized from what each service does:

| Service      | CPU request | Memory (request = limit) | VPA memory range | Replicas dev / stg / prod |
|--------------|-------------|--------------------------|------------------|---------------------------|
| web-app      | 50m         | 64Mi                     | none             | 1-2 / 2-4 / 3-10          |
| api-gateway  | 250m        | 384Mi                    | 256Mi - 1Gi      | 1-3 / 2-6 / 3-20          |
| users-svc    | 150m        | 256Mi                    | 192Mi - 768Mi    | 1-3 / 2-4 / 3-12          |
| posts-svc    | 100m        | 256Mi                    | 192Mi - 768Mi    | 1-3 / 2-4 / 3-12          |
| comments-svc | 100m        | 256Mi                    | 192Mi - 768Mi    | 1-3 / 2-4 / 3-12          |
| mailer-svc   | 50m         | 160Mi                    | 128Mi - 512Mi    | 1-2 / 2-3 / 2-4           |
| search-svc   | 100m        | 192Mi                    | 128Mi - 512Mi    | 1-2 / 2-4 / 3-10          |
| pgbouncer    | 50m         | 64Mi (limit 128Mi)       | none             | 1 / 2 / 3 (fixed)         |
| otel-collector | 100m      | 256Mi                    | none             | 1 / 2 / 2 (fixed)         |
| jaeger       | 100m        | 1Gi                      | none             | 1 / 1 / none (fixed)      |

The gateway gets the most CPU because it validates every request, verifies JWTs, hashes passwords with bcrypt and fans out to every service.

**Horizontal and vertical scaling split by resource.** A VPA that changes CPU and memory requests fights an HPA that scales on CPU and memory utilization, because utilization is measured against those same requests: the VPA raises the request, utilization drops, the HPA removes pods, utilization climbs, and so on. So here:

* The **HPA scales on CPU only** (65-75% of the request). Request-serving work (JSON, JWTs, bcrypt, gRPC) is CPU bound, and CPU tracks load closely.
* The **VPA controls memory only** (`controlledResources: [memory]`), in `InPlaceOrRecreate` mode. Memory is a poor HPA signal for a garbage-collected runtime anyway: the heap grows toward its soft limit under load and shrinks lazily, so memory-based scale-down rarely happens.
* CPU has a request and no limit, which avoids CFS throttling latency; memory has limit = request, and the VPA keeps that ratio.
* `GOMEMLIMIT` is the container's memory limit (from `resourceFieldRef`): the Go garbage collector works harder as the heap nears it instead of the container getting OOM-killed, and it follows the VPA. `GOMAXPROCS` follows the CPU limit on its own (Go 1.25+); with no CPU limit it uses the node's cores.
* `GOMEMLIMIT` is read at startup, so `resizePolicy` restarts the container (not the pod) on a memory resize; CPU resizes need no restart.
* HPA behavior scales up fast (double or +2 pods every 30 s) and down slowly (5-minute window, at most half the pods per minute).

To see what the VPA would do to CPU as well without letting it act, add a second VPA with `updateMode: "Off"` and `controlledResources: [cpu]` pointing at the same Deployment, and read its recommendation.

## Hardening

* The Go services run as UID 65532 (`nonroot` of the distroless image, which has no shell or package manager) with a read-only root filesystem, no capabilities, no privilege escalation and the RuntimeDefault seccomp profile; namespaces enforce the `restricted` Pod Security Standard. `/tmp` is an `emptyDir`. The migrations are embedded in the binaries and need nothing on disk.
* Service account tokens are not mounted; no workload talks to the API server.
* Probes: a startup probe (up to 2 minutes, covering migrations), then liveness (`/healthz`, or gRPC health service `liveness`, which never touches the database) and readiness (`/readyz`, or the default gRPC health service, which checks the database).
* Rolling updates never drop below the current replica count (`maxUnavailable: 0`), a `preStop` sleep lets endpoints drain, and a PodDisruptionBudget allows one pod at a time to be evicted.
* Pods spread across zones and nodes (`topologySpreadConstraints`).
* Generated ConfigMaps and Secrets carry a content hash, so a config change rolls the pods that use it.

## Known limits

* **gRPC load balancing.** The gateway keeps one long-lived HTTP/2 connection to each service's ClusterIP. The services' gRPC servers close connections after 5 minutes (`MaxConnectionAge`, with a 30-second grace), so the gateway reconnects and pods the HPA adds get their share within minutes. For per-call balancing, run a mesh (Istio, Linkerd, Cilium) or make the Services headless, which the gateway's `round_robin` policy then spreads calls over.
* The gateway's `/readyz` fails when any backend is down, which takes every gateway pod out of rotation at once. That keeps errors explicit, but you may prefer readiness on the gateway alone and per-field errors for the failing backend.
