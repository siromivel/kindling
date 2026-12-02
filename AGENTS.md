# AGENTS.md

This file provides guidance to LLMs when working with code in this repository.

## What this is

kindling is a Go CLI (`cmd/kindling`) plus a pinned Docker Compose stack for self-hosting an LLM router. Users describe connections, models and endpoints in `kindling.yaml`, and `kindling apply` reconciles the router to match, Terraform-style (`plan` / `apply` / `-prune`). There are two routers: the MLflow 3.17 AI Gateway (the default), driven through its DB-backed REST API (`/api/3.0/mlflow/gateway/...`; the deprecated YAML `mlflow gateway start` path is deliberately unsupported), and the LiteLLM 1.111 proxy, driven through its management API with models stored in its database.

## Commands

```sh
go test ./...                                                 # unit tests (no Docker)
go test ./internal/mlflow -run TestPrune -v                   # a single test
go test -tags integration -timeout 15m -v ./cmd/kindling      # real MLflow and LiteLLM stacks in Docker
KINDLING_IT_KEEP=1 go test -tags integration ...              # leave the stack running for debugging
```

CI (`.github/workflows/ci.yml`) runs `gofmt -l .` (must print nothing), `go vet -tags integration ./...`, unit tests, then the integration test. Pass `-tags integration` to vet, or the integration test file won't be checked.

Run the integration test after bumping the pinned image tags/digests in `routers/*/env.example` or the `Dockerfile`. When you bump LiteLLM, check its security advisories, verify the image with the `cosign` command in its release notes, and re-check `maskValue` against `get_masked_values` in `litellm_logging.py`. When you bump MLflow, also re-check the `--allowed-hosts` list in the compose template against `mlflow.server.security_utils.get_default_allowed_hosts()`.

## Architecture

The data flows: `kindling.yaml` + `.env` → `spec.Spec` → `backend.Backend.Plan` → ordered `[]backend.Change` → `Plan.Apply`.

- **`internal/spec`** does not depend on any router. It handles parsing (strict: `KnownFields(true)`), `${VAR}` / `${VAR:-default}` interpolation, and validation. `Env` reads `.env`, and process environment variables override it, as in docker compose. `ConnectionTypes` in `connections.go` is the registry of connection types and their api_key/base_url rules. Keep router-specific concepts out of this package; `DefaultRouterURLs` is the only list of routers in it.
- **`internal/backend`** holds the interface each router implements: `RequiredEnv` (container settings the spec needs), `Plan`, and what the CLI and edge need to know (`ApplyNote`, `InferenceURL`, `TraceExporter`). A `Change` carries its own `Run` closure, and changes must run in plan order.
- **`internal/mlflow`** maps kindling concepts onto MLflow: connection → *secret*, model → *model definition*, endpoint → *endpoint* with PRIMARY/FALLBACK model mappings. Things to know about the planner (`backend.go`):
  - It runs in dependency order: secrets → models → endpoints, then prune in reverse (endpoints → models → secrets). `Run` closures write newly created IDs back into `secretIDs`/`modelIDs` so later changes can resolve them. That is why request builders are closures (`req := func() ...`) evaluated at run time.
  - **Ownership:** everything kindling creates gets `created_by: kindling`. Objects with a matching name that kindling didn't create are an error, never modified. Prune only touches kindling-owned objects.
  - **Credential drift:** secrets can't be read back. `maskValue` mirrors MLflow's `_mask_string_value`, so plaintext from the spec is compared against MLflow's masked values. `-rotate-secrets` skips this comparison and re-sends every key.
  - MLflow update semantics: an empty map or unset field means "unchanged", so to clear `api_base` you send it explicitly as blank. Provider changes can't be done in place.
  - `needsPrivateNetwork` predicts MLflow's SSRF guard. `RequiredEnv` turns that into `MLFLOW_GATEWAY_API_BASE_ALLOW_PRIVATE_IPS` / `..._ALLOWED_SCHEMES`. When those settings are missing, `apply` writes them into `.env` and stops (returns `errReported`), and the user restarts the stack.
  - `openai-compatible` connections are stored as provider `openai`. Keyless connections get the placeholder key `kindling-no-api-key`.
- **`internal/mlflow/fake_test.go`** is an in-memory fake of the gateway REST API that follows MLflow's update semantics. Unit tests for the reconciler run against it. If you change client behavior, keep the fake faithful to real MLflow, and confirm with the integration test.
- **`internal/litellm`** maps connection → *credential* and endpoint → a *group of deployments* sharing the endpoint's name, one per route/fallback model. There's no object for a model. Things to know:
  - Routes have `order: 1` and a `weight`; fallbacks have `order: 2, 3, ...`. Don't use LiteLLM's `fallbacks` router setting or separate fallback groups: LiteLLM skips a fallback group that the client's key isn't granted, and `no-log` (how `usage_tracking: false` works) is per deployment.
  - **Ownership** is `managed_by: kindling` in `credential_info`/`model_info`, plus `kindling_model` on deployments. (`created_by` is LiteLLM's own.) Deployments kindling doesn't own can have params of any shape, so `ListDeployments` doesn't decode them.
  - **Credential drift** compares LiteLLM's mask *and* a PBKDF2 hash kindling keeps in `credential_info`. LiteLLM stores that field unencrypted, so the hash must keep depending on the master key, which is not in the database.
  - Updates merge, and null means "unchanged", so always send every param kindling sets. `api_base: ""` clears it.
  - LiteLLM deletes credentials that are in use, so prune checks for users kindling doesn't own.
  - `/model/info` is an error on a router with no models; use `/v2/model/info`.
  - The master key comes from `Env` and only `Plan` needs it. The edge builds a backend without it. `TraceExporter` is nil.
- **Middleware (the edge, `kindling serve`)** is a proxy in front of the router, configured by `kindling.yaml`'s `middleware` section. `plan`/`apply` never touch it.
  - `internal/spec/middleware.go` holds the schema, validation, `Middleware.Chain(endpoint)` (the effective stages after overrides) and `RouteFingerprint`. `explain.go` is `validate -explain`, golden-tested in `testdata/explain.golden` (`go test ./internal/spec -run Golden -update`). `Stage`/`Override` record their YAML keys, so per-type and unknown keys are validation errors rather than parse errors.
  - `internal/middleware` owns the OpenAI types (`ChatRequest` keeps unknown fields raw in `Params`), the `Stage` interface plus a no-op `Base`, and `Chain`/`Run`. A run executes the request phase in order and the response phase in reverse, only over stages before one that short-circuited. Fail-open stages are skipped for the rest of the request. A run records one span per stage per phase. Spans go to MLflow as OTLP/JSON (`/v1/traces`, experiment `kindling-edge`).
  - `pii` uses only Presidio's analyzer, and applies operators itself over **code-point** offsets. `ValidUTF8` normalizes each text once, and the analyzer and `Redact` must get that same string. Merged overlaps take the most protective operator. `FuzzRedactNoLeak` checks the leak property (`go test ./internal/middleware/pii -fuzz FuzzRedactNoLeak`), so run it after touching `redact.go`. `cache` keys include every parameter except an ignore list, plus `Authorization`, so it errs toward misses. `proxy` serves only `POST /v1/chat/completions` and flushes every SSE chunk.
  - `cmd/kindling/serve.go` `newEdge` builds one pii stage per policy and one shared cache stage, then a chain per endpoint. The edge parses with `spec.ParseForEdge`, which never expands connection credentials, and its container gets no `.env`.
  - `init` renders the router's `docker-compose.yaml.tmpl`, which includes `routers/postgres.yaml.tmpl` and `routers/edge.yaml.tmpl`. The edge appears only with a `middleware` section, and Presidio only with a pii stage. `init -compose` regenerates just the compose file. The edge image comes from the repo `Dockerfile`, and nothing is published yet.
- **`routers`** renders what `kindling init` writes. `routers/mlflow` and `routers/litellm` embed (`go:embed`) each router's compose template, `env.example` and starter `kindling.yaml`. `init` fills in random secrets and the `RequiredEnv` of the starter spec. It never overwrites `.env`, and an existing `kindling.yaml` decides which router it writes for. `checkKeptEnv` refuses to set up a router next to an `.env` that lacks its generated secrets (i.e. one made for another router), even with `-force`. That's a deliberate choice over merging settings into the kept `.env`; its comment lists what merging would have to handle, if users need it. `supportedRouters` in `cmd/kindling/main.go` ties a `router.type` to its files and backend.
- **`cmd/kindling/main.go`** uses the stdlib `flag` package and has a hand-rolled subcommand switch. Exit codes matter: 2 = `plan -detailed-exitcode` found changes (`errChanges`), 1 = any error, including bad flags (`parseFlags` deliberately avoids flag's default exit 2). `errReported` means the message was already printed.
- **`cmd/kindling/integration_test.go`** (`//go:build integration`) calls `runInit` / `runPlan` directly against a real compose stack on a free port. A stub OpenAI-compatible server inside the test stands in for model providers. `litellm_integration_test.go` does the same for LiteLLM with the edge. `middleware_integration_test.go` builds the edge image from the checkout (`kindling-it:latest`) and runs a second stack with Presidio and the edge. Scenarios that need injected faults or a store shared across restarts run `newEdge` in-process against the same MLflow.

## Project direction

- Build the happy path first. Don't add legacy or compat paths, or edge-case support, until users ask for them.
- Safety defaults are part of the product: images pinned by tag and digest, gateway bound to `127.0.0.1`, credentials encrypted with `MLFLOW_CRYPTO_KEK_PASSPHRASE`, private networking opt-in. Don't weaken them for convenience.
- `docs/specs/` holds design specs. The middleware v0 spec is implemented. Where the code deviates from it (no anonymizer container, cache key params), the README's Middleware section describes the current behavior.
