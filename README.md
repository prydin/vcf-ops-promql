# ops-query

`opsql`: the Prometheus PromQL engine on top of the VCF Operations REST API (`/suite-api`).

Current state: Phase 3, tuned for large inventories. The measurements are in
`docs/phase3-performance.md`. How the Ops API behaves is in `docs/phase0-findings.md`, with sample responses in `testdata/fixtures/`.

## Run opsql

Sign in once with the probe tool (see below), then:

```powershell
go run ./cmd/opsql
```

It serves on `http://127.0.0.1:9095`. In Grafana, add a **Prometheus** data source with that
URL and no authentication. Then try this in Explore, in code mode:

```
avg by (resource_kind) ({"cpu|usage_average", resource_kind="HostSystem"})
```

If Grafana runs on another machine or in a container, start opsql with `--listen 0.0.0.0:9095`
and use this machine's address. opsql has no login of its own yet, so anyone who can reach
that port can read what your Ops account can read.

The token from `probe login` lasts 6 hours. After a new login, opsql picks it up by itself.
With `OPS_HOST` and `OPS_TOKEN` set, the saved session is not used.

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

opsql remembers resources for 1 minute, property values for 5 minutes, and names for 10 minutes.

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

### Limits

| Flag | Default | |
|---|---|---|
| `--max-resources` | 5000 | resources that one selector may match |
| `--max-samples` | 50,000,000 | samples that one selector may read, and that one query may hold |
| `--timeout` | 2m | longest time for one query |
| `--concurrency` | 8 | calls to Ops at a time, for all queries. One read uses at most three quarters |
| `--batch-size` | 1000 | most resources in one stats call |
| `--latest` | off | answer instant queries for now from the latest values. It was not faster in the lab |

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

`fakeops` serves 10,000 made-up VMs, as slowly as the lab would:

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
