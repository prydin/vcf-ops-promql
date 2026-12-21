# ops-query

`opsql`: the Prometheus PromQL engine on top of the VCF Operations REST API (`/suite-api`).

Current state: Phase 1, a first version that answers queries. How the Ops API behaves is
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

What a selector can contain:

| Label | Operators |
|---|---|
| metric name (stat key, e.g. `cpu\|usage_average`) | `=`, required |
| `resource_kind`, `adapter_kind`, `name`, `resource_id` | all |
| `state` | all. Only `started` resources are searched unless you use it, e.g. `state="deleted"` |
| any property, e.g. `"summary\|parentCluster"` | `=`, started resources only |

Not there yet: metric and label suggestions in Grafana, properties as labels in results,
other operators on properties, and instances as a label (use the full key, e.g.
`virtualDisk:scsi0:0|usage`).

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
