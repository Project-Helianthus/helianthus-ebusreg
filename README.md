# helianthus-ebusreg

`helianthus-ebusreg` is the registry and projection layer for Helianthus eBUS integrations. It turns discovered devices into typed planes, exposes method/schema metadata, and provides routing helpers for invoke and broadcast flows.

## Purpose and Scope

### What belongs in this repository

- Device discovery, scan flow, and registry indexing (`registry/`).
- Method/schema modeling and selector decoding (`schema/`).
- Invoke and broadcast routing (`router/`).
- Default provider wiring and Vaillant plane implementations (`providers/`, `vaillant/`).
- Mapping of eBUS data and operations to SemReg through the SemReg driver contract (`github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver`, `semreg/v1/roweval`, and the exposed `semreg/v1`, `semreg/v1/catalog`, `semreg/v1/operation` and `semreg/v1/packs/thermal` packages).

### What does not belong in this repository

- Byte-level transport, framing, and low-level bus primitives (use `helianthus-ebusgo`).
- Gateway runtime/API process wiring and live deployment orchestration (use `helianthus-gateway`).
- Protocol-independent photovoltaic semantics (owned by `helianthus-semreg`, `packs/pv`).
  The unused duplicate `pv/` package has been removed; native eBUS registry,
  identity, and projection behavior remains owned here.

## Status and Maturity

- Active, CI-validated library with stable package-level tests.
- Suitable for contributor onboarding and issue-focused feature work.
- Live adapter smoke runs are executed from `helianthus-gateway`; this repo provides the registry/projection core used there.

## Helianthus Dependency Chain

Imports point down only. Hosts import the driver and SemReg; the driver imports its transport and the SemReg contract.

```text
host (helianthus-gateway, other hosts) -> helianthus-ebusreg (driver) -> helianthus-ebusgo (transport)
                                              |
                                              +-> github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver
                                              +-> github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval
                                              +-> github.com/Project-Helianthus/helianthus-semreg/semreg/v1
                                              +-> github.com/Project-Helianthus/helianthus-semreg/semreg/v1/catalog
                                              +-> github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation
                                              +-> github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal
```

`scripts/tests/driver_imports_test.py` checks this direction.

## Method Metadata Contract

Method safety/routing metadata is exposed via `registry.ResolveMethodMetadata(method)`.

- `mutability`: `read_only`, `mutating`, or `unknown`
- `danger`: `safe`, `dangerous`, or `unknown`
- `routable`: `true` or `false`

Backward-compatible defaults for legacy `registry.Method` implementations:

- `mutability`: inferred from `ReadOnly()` (`true` -> `read_only`, `false` -> `mutating`)
- `danger`: inferred from mutability (`read_only` -> `safe`, otherwise -> `dangerous`)
- `routable`: defaults to `true`

Methods can override defaults by implementing optional interfaces in `registry`:
`MethodMutabilityProvider`, `MethodDangerProvider`, and `MethodRoutableProvider`.

### Method Contract Semantics

Normalization semantics are stable and test-backed:

| Input | Result |
|---|---|
| no mutability provider + `ReadOnly()==true` | `mutability=read_only` |
| no mutability provider + `ReadOnly()==false` | `mutability=mutating` |
| explicit mutability provider (`unknown/read_only/mutating`) | provider value is preserved |
| invalid mutability provider value | fallback to `ReadOnly()` inference |
| no danger provider | derived from mutability (`read_only -> safe`, otherwise `dangerous`) |
| explicit danger provider (`safe/dangerous`) | provider value is preserved |
| danger provider returns `unknown` or invalid | fallback to derived danger |
| no routable provider | `routable=true` |
| explicit routable provider | provider value is preserved |

## Passive B516 Energy Date Contract

The Vaillant `system` plane decodes the two B516/`0x10` selector date bytes
as one little-endian packed word: `day = word & 0x1F`,
`month = (word >> 5) & 0x0F`, `year = 2000 + (word >> 9)`.
These are absolute dates, independent of the registry's wall clock.

| Projected field | Go value type | Validity |
|---|---|---|
| `year` | `uint16` | Valid daily, monthly, or yearly window (structural range 2000–2127) |
| `month` | `uint8` | Valid daily or monthly window |
| `day` | `uint8` | Valid daily window |

Daily windows require a real Gregorian date, including leap-year validation.
Monthly windows require month 1–12 and day zero; yearly windows require month
and day zero. Malformed dates publish invalid `year`, `month`, and `day`
values while retaining unrelated fields, raw bytes, and independently decoded
response `wh`. Total observations (`period = "all"`) have invalid date fields:
total request date bytes are ignored, and an echoed reply date is not the
energy window. Unknown time bases also have invalid date fields.

**Consumer API change:** `year` replaces `year_kind`; `year_kind` is no longer
published. For example, `00 32` always identifies 2025 and `00 34` always
identifies 2026. The gateway consumer must use the absolute year for dated
energy merge keys. A consumer that needs current/previous labels must derive
them from an explicit reference date. The corresponding gateway changes in
`graphql/energy_merge.go` and `graphql/semantic_live.go` are a separate item;
this registry change alone does not complete downstream integration.

`payload` and `selector` retain copied wire bytes (`selector`: 8 request bytes
or 7 response bytes). `selector_w`, `selector_v`, and `selector_q` remain
`uint8` raw nibble diagnostics for compatibility; they do not encode relative
years or separate month banks. Response `wh` decoding and rejection of
non-zero return codes remain unchanged. Exact 8-byte requests with both
index fields `0xFF` and exact 11-byte successful read replies remain the
supported layouts; padded replies and other B516 subcommands are outside
this decoder's scope.

Evidence class: Hypothesis. Candidate status: pending validation.
Month-level hardware validation and the historical years a regulator actually
answers remain open; decoding the packed range does not prove device support.
Provenance is not published.

## Shared Service Projections

For MCP and GraphQL service-layer reuse, `registry` exposes projection helpers:

- `ProjectRegistryDevices(iter EntryIterator)`
- `ProjectDeviceEntry(entry DeviceEntry)`
- `ProjectPlane(plane Plane)`
- `ProjectMethod(method Method)`

Projected method data includes frame template bytes plus normalized method metadata (`mutability`, `danger`, `routable`) through `ResolveMethodMetadata`.

Deterministic ordering guarantees for projected views:

- devices: `address` ascending, then manufacturer/device/hardware/serial (case-insensitive)
- planes: name ascending (case-insensitive)
- methods: name ascending (case-insensitive), then template `(primary, secondary)`

## Quickstart (copy/paste)

### 1) Clone and baseline checks

```bash
git clone https://github.com/Project-Helianthus/helianthus-ebusreg.git
cd helianthus-ebusreg
go test ./...
go vet ./...
go build ./...
```

### 2) CI-parity test run

```bash
./scripts/ci_local.sh
go test -race -count=1 ./...
```

### 3) Repository notes

```bash
# library-only repo; no main packages are expected
go list -f '{{if eq .Name "main"}}{{.ImportPath}}{{end}}' ./... | sed '/^$/d'
```

## Local Smoke-Test Configuration Examples

`helianthus-ebusreg` is consumed by a runtime service, but these are the core values you typically set during local smoke wiring:

```yaml
scan:
  initiator: 0x10
  targets: [0x08, 0x09, 0x15]
providers:
  - vaillant_system
  - vaillant_heating
  - vaillant_dhw
  - vaillant_solar
invoke_defaults:
  source: 0x10
  target: 0x08
```

Equivalent Go wiring in this repository:

```go
deviceRegistry := registry.NewDeviceRegistry(vaillantproviders.Default())
entries, err := registry.Scan(ctx, bus, deviceRegistry, 0x10, []byte{0x08, 0x09, 0x15})
if err != nil {
	return err
}

eventRouter := router.NewBusEventRouter(bus)
eventRouter.SetPlanes(planesFromEntries(entries))
```

## Native invocation

The eBUS instance root exposes one native `invoke` method. Raw discovery
advertises scope `ebusreg` and schema `ebusreg.invoke`. Manual calls keep the 0.6
policy for intent, confirmation, and idempotency.

An existing typed host entry point binds the same method reference and scope
through SemReg's `BindTypedMethod` with schema `ebusreg.invoke.typed`. That
binding accepts `address`, `plane`, `method`, and `params` and returns the
established typed result. Hosts select the binding when wiring their typed
entry point.

## Focused Validation Commands

| Area | Command |
|---|---|
| terminology gate (CI parity) | `if grep -RInwi --exclude-dir=.git -E 'm[a]ster|s[l]ave' .; then echo "Found legacy terminology."; exit 1; fi` |
| compile | `go build ./...` |
| vet | `go vet ./...` |
| all tests (CI parity) | `go test -race -count=1 ./...` |
| registry scan/indexes | `go test ./registry -count=1` |
| router invoke/broadcast | `go test ./router -count=1` |
| schema selectors/loaders | `go test ./schema -count=1` |
| Vaillant providers/planes | `go test ./vaillant/... -count=1` |
| lint (if installed locally) | `golangci-lint run` |
| TinyGo CI parity | `mains=$(go list -f '{{if eq .Name "main"}}{{.ImportPath}}{{end}}' ./... | sed '/^$/d'); if [ -z "$mains" ]; then echo "No main packages found; skipping TinyGo build."; else for pkg in $mains; do tinygo build -target esp32 "$pkg"; done; fi` |

## Link Map

### Core repos

- `helianthus-ebusgo`: https://github.com/Project-Helianthus/helianthus-ebusgo
- `helianthus-gateway`: https://github.com/Project-Helianthus/helianthus-gateway

### Architecture and smoke docs

- Architecture overview: https://github.com/Project-Helianthus/helianthus-docs-ebus/blob/main/architecture/overview.md
- Architecture decisions: https://github.com/Project-Helianthus/helianthus-docs-ebus/blob/main/architecture/decisions.md
- Smoke test flow: https://github.com/Project-Helianthus/helianthus-docs-ebus/blob/main/development/smoke-test.md
- Protocol overview: https://github.com/Project-Helianthus/helianthus-docs-ebus/blob/main/protocols/ebus-overview.md

### Issues and workflow conventions

- Issue tracker: https://github.com/Project-Helianthus/helianthus-ebusreg/issues
- Keep one issue-focused branch (example: `issue-70-readme-refresh`).
- Keep PR scope aligned to issue acceptance criteria.
- Include closing keyword in PR body (example: `Fixes #70`).
