# Phase 2a: Service

[← All phases](../PHASES.md)

| | |
|---|---|
| **Status** | ☐ |
| **Time budget** | 2.5 h |
| **Result / commit** | — |

## Scope
Postgres schema, replica HTTP API, quote persistence, replay, `compose.yaml`, `Dockerfile`

## Done when
`docker compose up` works; quote → replay matches. ✓ checkpoint after schema + persistence; ✓ after Compose

## Prompt
Phase 2a. Read DESIGN.md (Data model; Quote and replay). Build internal/postgres and internal/quotes, then commit. Then build internal/httpapi, cmd/p3 replica mode, compose.yaml and Dockerfile, then commit. Test quote → replay. Report briefly.

## Result
_Fill in after the phase passes: files changed, test result, commit hash, anything deferred._
