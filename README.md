# ops-query

`opsql`: the Prometheus PromQL engine on top of the VCF Operations REST API (`/suite-api`).

Current state: Phase 0, checking how the Ops API really behaves. Findings go in
`docs/phase0-findings.md`, trimmed sample responses in `testdata/fixtures/`.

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
