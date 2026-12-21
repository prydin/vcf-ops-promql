# vcf-ops-promql

`opsql`: the Prometheus PromQL engine on top of the VCF Operations REST API (`/suite-api`).

It speaks the Prometheus HTTP API, so Grafana's built-in Prometheus data source works with it.
How the Ops API behaves is in `docs/phase0-findings.md`, and measurements are in
`docs/phase3-performance.md`.

## Install

With Go 1.27 or later:

```powershell
go build -o bin/opsql.exe ./cmd/opsql
```

Or as a container: see [Docker](#docker).

## Run

With a service account, in PowerShell 7:

```powershell
$env:OPS_HOST='ops.example.com'; $env:OPS_USER='svc-opsql'; $env:OPS_PASSWORD=Read-Host -MaskInput 'Password'
```

```powershell
./bin/opsql.exe
```

It serves on `http://127.0.0.1:9095`. The account needs only read access in Ops.

For development, opsql can also use a token: from `OPS_TOKEN`, or from the session that
`probe login` saved (see below) if no service account is set. It cannot renew those.

## Docker

The image has only opsql and CA certificates, has no shell, and does not run as root. It has no
host, user or password: you give those when you start it.

```bash
export OPS_HOST=ops.example.com OPS_USER=svc-opsql
read -rs OPS_PASSWORD; export OPS_PASSWORD
docker run -d --name opsql -p 127.0.0.1:9095:9095 -e OPS_HOST -e OPS_USER -e OPS_PASSWORD prydin/vcfops-prom
```

`-e OPS_PASSWORD` without a value takes it from your shell, so it is not in the shell history. It
still shows in `docker inspect`. A file avoids that:

```bash
docker run -d --name opsql -p 127.0.0.1:9095:9095 --user "$(id -u):$(id -g)" \
  -v "$PWD/ops_password.secret:/run/secrets/ops_password:ro" \
  -e OPS_HOST -e OPS_USER -e OPS_PASSWORD_FILE=/run/secrets/ops_password prydin/vcfops-prom
```

`--user` lets opsql read a file that only you can read. Without it, opsql runs as user 65532.
`compose.example.yaml` does the same with Docker Compose. To use a YAML file, mount it and add
`--config /path/in/container.yaml` at the end.

| Variable | |
|---|---|
| `OPS_HOST` | Ops host name or URL. Required |
| `OPS_USER` | service account. Leave it out with `OPSQL_REQUIRE_LOGIN=true` |
| `OPS_PASSWORD` or `OPS_PASSWORD_FILE` | its password, or a file with it. Set only one |
| `OPS_AUTH_SOURCE` | auth source of the service account. Empty is a local account |
| `OPS_USER_AUTH_SOURCE` | auth source of users that sign in through Grafana |
| `OPS_CA_FILE` | PEM file with the CA of Ops, mounted into the container |
| `OPS_INSECURE` | `true` skips certificate checks |
| `OPSQL_LISTEN` | `0.0.0.0:9095` in the image |
| `OPSQL_...` | every other [setting](#settings), e.g. `OPSQL_REQUIRE_LOGIN`, `OPSQL_LOG_FORMAT`, `OPSQL_MAX_RESOURCES`, `OPSQL_TLS_CERT` |

`-p 127.0.0.1:9095:9095` serves only this machine. Before you serve others, read
[Who a query runs as](#who-a-query-runs-as).

### Build and push the image

In Bash, in the root of the repository. Commit first: the version is the git tag, or the commit if
there is no tag, with `-dirty` if there are changes.

```bash
VERSION=$(git describe --tags --always --dirty)
docker build --build-arg VERSION=$VERSION --build-arg REVISION=$(git rev-parse HEAD) \
  -t prydin/vcfops-prom:$VERSION -t prydin/vcfops-prom:latest .
docker push prydin/vcfops-prom:$VERSION
docker push prydin/vcfops-prom:latest
```

For Intel and ARM in one image. This needs buildx (`sudo apt install docker-buildx` on Ubuntu), and
builds and pushes in one step:

```bash
docker buildx create --name multi --driver docker-container --use   # once
docker buildx build --platform linux/amd64,linux/arm64 \
  --build-arg VERSION=$VERSION --build-arg REVISION=$(git rev-parse HEAD) \
  -t prydin/vcfops-prom:$VERSION -t prydin/vcfops-prom:latest --push .
```

## Who a query runs as

| The request has | It runs as |
|---|---|
| no credentials | the service account, or an error if there is none or `require-login` is on |
| a user name and password (HTTP Basic) | that Ops account |
| credentials that Ops rejects, or of another type | nobody: HTTP 401. It never falls back to the service account |

opsql exchanges names and passwords for Ops tokens, because Ops itself does not accept HTTP
Basic. It renews them by itself, keeps them in memory only, and never logs them. Accounts do
not share cached data.

- A rejected password is not tried again for 5 minutes, so that a dashboard with a wrong
  password does not lock the account. A different password is tried at once.
- A changed password or disabled account takes effect within an hour. The old password works
  until then.
- **Without `require-login`, anyone who can reach opsql can read what the service account can
  read.** Turn it on, or limit who can reach the port, before serving other machines.
- Passwords come in with every request. Use `tls-cert` and `tls-key` if they cross a network.

## Grafana

Add a **Prometheus** data source with the URL of opsql, e.g. `http://127.0.0.1:9095`, or
`http://<opsql>:9095/ops/<name>` with several Ops instances.

- **Service account:** no authentication.
- **As an Ops user:** choose *Basic authentication* and enter an Ops user name and password.

Grafana saves one login per data source, not per person. For different rights, make one data
source per team and limit who can use it. Running each query as the person who is signed in to
Grafana would need a login that Grafana and Ops share, and opsql does not support that yet.

Then try this in Explore, in code mode:

```
avg by (resource_kind) ({"cpu|usage_average", resource_kind="HostSystem"})
```

For long ranges, set *Min step* to `15m` or more; see [below](#fast-queries-over-long-ranges).

## Settings

Every setting is a flag, a variable, and a key in the YAML file of `--config`, in this order of
precedence. `max-resources` is `--max-resources`, `OPSQL_MAX_RESOURCES` and `max-resources: 5000`.
See `opsql.example.yaml`.

| Setting | Default | |
|---|---|---|
| `listen` | 127.0.0.1:9095 | address to serve on |
| `tls-cert`, `tls-key` | | PEM files, to serve HTTPS. Restart opsql after a renewal |
| `require-login` | false | refuse requests without credentials |
| `log-format`, `log-level` | text, info | `json` has durations in seconds |
| `lookback-delta` | 10m | how old a sample may be and still count as current |
| `timeout` | 2m | longest time for one query |
| `max-resources` | 5000 | resources that one selector may match |
| `max-samples` | 50,000,000 | samples that one selector may read, and that one query may hold |
| `allow-broad` | false | allow queries that do not say which resources they are about |
| `concurrency` | 8 | calls to each Ops at a time, for all queries. One read uses at most three quarters |
| `batch-size` | 1000 | most resources in one stats call |
| `resource-ttl`, `property-ttl`, `name-ttl` | 1m, 5m, 10m | how long to remember resources, property values and tags, and names |
| `rollups` | true | see [below](#fast-queries-over-long-ranges) |
| `latest` | false | answer instant queries for now from the latest values. It was not faster in the lab |

These describe the Ops server. Their variables start with `OPS_`, e.g. `OPS_AUTH_SOURCE`:

| Setting | |
|---|---|
| `host` | host name or URL |
| `user` | the service account |
| `password-file` | file with its password. Or set `OPS_PASSWORD`, or `password` in the YAML file. There is no flag, because others could see it |
| `auth-source` | auth source of the service account. Empty is a local account |
| `user-auth-source` | auth source of the users that sign in through opsql. Empty is local accounts |
| `ca-file` | PEM file with CA certificates to trust, besides those of the system |
| `insecure` | skip certificate checks. Someone in between could then read the passwords |

### Several Ops instances

List them under `instances` in the YAML file, with the settings above plus `name` and, instead of
`password`, optionally `password-env`. Each has its own path, `/ops/<name>`, and its own data
source in Grafana. The `OPS_` variables then have no effect.

There is no label for the instance, so one query cannot combine two of them. Separate paths keep
the accounts apart, and a query never waits for an Ops that it is not about. For users from two
auth sources, list the same host twice.

## Monitoring opsql

`/-/healthy` answers when opsql runs, and `/metrics` has metrics for Prometheus. Neither needs a
login.

| Metric | |
|---|---|
| `opsql_http_request_duration_seconds` | requests, by `ops`, `endpoint` and `code` |
| `opsql_ops_call_duration_seconds` | calls to Ops, by `ops`, `endpoint` and `code` |
| `opsql_ops_logins_total` | logins to Ops, by `ops` and `result`: `ok`, `rejected` or `error` |
| `opsql_cache_requests_total` | cache lookups, by `ops`, `cache` and `result`: `hit` or `miss` |

The log has a line for each query with the user, the query, the time and the calls to Ops.

## Queries

All of PromQL works, as in Prometheus 3. Quote metric names and labels with special characters,
as in `{"cpu|usage_average"}`. There are no recording rules, alerts, exemplars or remote read.

### Selectors

A query must say what it is about: at least one of `resource_kind`, `adapter_kind`, `name`,
`resource_id` and the [relationships](#relationships), with `=` or `=~`. Otherwise it would read every resource in Ops. `--allow-broad`
turns this off.

All labels take all four operators: `=`, `!=`, `=~` and `!~`.

| Label | Notes |
|---|---|
| metric name (stat key, e.g. `cpu\|usage_average`) | a pattern can match up to 200 names in up to 20 resource kinds |
| `resource_kind`, `adapter_kind`, `name`, `resource_id` | |
| `state` | only `started` resources are searched unless you use it, e.g. `state="deleted"` |
| `health` | `GREEN`, `YELLOW`, `ORANGE`, `RED` or `GREY`. Only in results if the query uses it |
| `instance` | see below |
| any property, e.g. `"summary\|parentCluster"` | started resources only. Only in results if the query uses it |

| `"tag:<category>"`, e.g. `"tag:Environment"` | vSphere tags, see below. Only in results if the query uses it |
| `__parent__`, `__child__`, `__ancestor__`, `__descendant__` | see below. Never in results |

`status` is reserved for later and gives an error.

A property becomes a label as soon as the query mentions it, in a matcher, `by`, `on`,
`group_left`, `label_replace` and so on:

```
sum by ("summary|parentCluster") ({"cpu|usage_average", resource_kind="VirtualMachine"})
```

The label has the value the property has now, also for old samples.

### Relationships

These select resources by the name of a related one:

| Matcher | Selects |
|---|---|
| `__parent__="x"` | the children of x |
| `__ancestor__="x"` | everything below x, up to 10 levels |
| `__child__="x"` | the parents of x |
| `__descendant__="x"` | everything above x, up to 10 levels |

```
topk(5, {"cpu|usage_average", resource_kind="VirtualMachine", __ancestor__="my-cluster"})
{"cpu|usage_average", resource_kind="HostSystem", __descendant__="my-vm"}
```

- They follow the relationships as they are now, also for old samples.
- `=~` takes a pattern. `!=` and `!~` select resources that have no such relative, and need
  another matcher that says what the query is about.
- Names are case-sensitive and need not be unique. If several resources have the name, the
  relatives of all of them are selected.
- Two of them can be met by different relatives.
- They only work in selectors. `by (__parent__)` gives an error, because a resource has many.

### Tags

`"tag:<category>"` has the name of the vSphere tag that the resource has in that category.
Several tags in one category are sorted and joined with commas, e.g. `dev,test`. To find one of
several, use `"tag:Environment"=~"(.*,)?dev(,.*)?"`. Categories and names are case-sensitive.

### Instances

A stat such as `virtualDisk:scsi0:0|usage` is the metric `virtualDisk|usage` with the label
`instance="scsi0:0"`. The full key also works as a metric name, then without the label.

Many stats have both a total and its instances. The total has no `instance` label, or
`instance="Aggregate of all instances"`. A query returns all of them, with a warning, because
a `sum` would count twice. Choose with `instance=""`, `instance="Aggregate of all instances"`
or `instance!="Aggregate of all instances"`.

### Suggestions

Metric and property names come from what is really collected. For up to 20 resources, opsql
looks at each of them. For more, it looks at 5 to 50 of each resource kind, fewer the more
kinds there are, so a name that few resources have can be missing. It still works in a query
when typed in full. A metric name pattern also searches every name that Ops defines for the
kind, but can miss an undefined one, such as `RingBuffer|eth3|pktsRxOk`, for the same reason.

In the search box for metrics, `|` is part of the name, so you can type `cpu|usage`. Names that
start with what you type come first.


### Fast queries over long ranges

For a range of days, use one of `avg_over_time`, `min_over_time`, `max_over_time`,
`sum_over_time` and `count_over_time`, with a range equal to the step:

```
avg by ("summary|parentCluster") (avg_over_time({"cpu|usage_average", resource_kind="VirtualMachine"}[1h]))
```

with a step of `1h`, or `[$__interval]` with a minimum step of `15m` in Grafana. Ops then sends
one value per hour instead of twelve. opsql does this only if the result is the same as from raw
samples:

- the buckets are at least 15 minutes, and start on a whole minute
- the range equals the step or is shorter by a whole fraction. All but `avg_over_time` can
  also have a longer range
- the query has no subquery

Anything else reads raw samples, which is slower but always works. `--rollups=false` turns
rollups off. A sample taken exactly on a whole minute, to the millisecond, can count in the next
bucket instead.

### Good to know

- Samples in Ops are about 5 minutes apart. Use ranges of at least `10m`, e.g. in `rate`.
- Properties, tags, relationships, `health` and `state` are as they are now, also for old samples.
- `topk` and similar are worked out by opsql, not by Ops, which ranks by average.
- Dashboards over 10,000 VMs were measured only on a synthetic server. Eight panels of one hour
  at once took about 4 seconds there.
- Tested with VCF Operations 9.1.2 only.

## Test

```powershell
go test ./...
```

With opsql running, this compares it with direct Ops calls:

```powershell
$env:OPSQL_URL='http://127.0.0.1:9095'; go test ./internal/api -run TestLive -v -count=1
```

This compares queries with and without rollups, on the lab:

```powershell
$env:OPSQL_LAB='1'; go test ./internal/api -run TestLiveRollups -v -count=1
```

`go vet` complains about the method `Seek`, which has the signature that Prometheus requires.

## Benchmark

`fakeops` serves 10,000 made-up VMs, as slowly as the lab would. With `--login user:password` it
also checks logins:

```powershell
go run ./cmd/fakeops
```

Then, in two other terminals:

```powershell
$env:OPS_TOKEN='fake'; go run ./cmd/opsql --host http://127.0.0.1:9400 --listen 127.0.0.1:9097 --max-resources 20000
```

```powershell
go run ./cmd/bench --url http://127.0.0.1:9097
```

`--together` runs all panels at once, as a dashboard does.

## Probe tool

```powershell
go run ./cmd/probe login --insecure
```

`login` reads `OPS_HOST`, `OPS_USER` and `OPS_PASSWORD`, and prompts for whatever is
not set (the password is not echoed). It also checks whether HTTP Basic auth works.
Only the resulting token is saved, in `~/.opsql/session.json`, never the password.

```powershell
go run ./cmd/probe call GET /api/versions/current
```

`call` sends one request with the saved token. It allows GET and the read-only
POST query endpoints only. `logout` releases the token and deletes the session file.

```powershell
go run ./cmd/probe run
```

`run` repeats the Phase 0 tests with the saved token. Add `query`, `data` or `edge` for one part.

`--insecure` skips TLS certificate checks, for labs with self-signed certificates.
