# ops-query

`opsql`: the Prometheus PromQL engine on top of the VCF Operations REST API (`/suite-api`).

Current state: Phase 2, queries with all matcher operators, properties as labels, and
suggestions in Grafana. How the Ops API behaves is
in `docs/phase0-findings.md`, with sample responses in `testdata/fixtures/`.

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

All labels take all four operators: `=`, `!=`, `=~` and `!~`.

| Label | Notes |
|---|---|
| metric name (stat key, e.g. `cpu\|usage_average`) | a pattern can match up to 200 names in up to 20 resource kinds |
| `resource_kind`, `adapter_kind`, `name`, `resource_id` | |
| `state` | only `started` resources are searched unless you use it, e.g. `state="deleted"` |
| `health` | `GREEN`, `YELLOW`, `ORANGE`, `RED` or `GREY`. Only in results if the query uses it |
| `instance` | see below |
| any property, e.g. `"summary\|parentCluster"` | started resources only. Only in results if the query uses it |

`status` and `tag:...` are reserved for later and give an error.

A property becomes a label as soon as the query mentions it, in a matcher, `by`, `on`,
`group_left`, `label_replace` and so on:

```
sum by ("summary|parentCluster") ({"cpu|usage_average", resource_kind="VirtualMachine"})
```

The label has the value the property has now, also for old samples.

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

opsql remembers resources for 1 minute, and names and property values for up to 10 minutes.

## Test

```powershell
go test ./...
```

With opsql running, this compares it with direct Ops calls:

```powershell
$env:OPSQL_URL='http://127.0.0.1:9095'; go test ./internal/api -run TestLive -v -count=1
```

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
