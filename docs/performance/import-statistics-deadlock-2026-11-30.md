# Import, statistics and orphan-cleanup lock order

Measured on 30 November 2026 for the change described in
[docs/design/import-statistics-deadlock.md](../design/import-statistics-deadlock.md),
against `main` at 36be00e. Host: 20 cores, 38 GB RAM, PostgreSQL 17 in Docker,
Go 1.27.4. Each "main" and "branch" figure comes from the same harness run in
the same session window; ranges are two runs.

## Database harness

A throwaway test harness called `InsertAndGetProxiesWithWorkspace` and
`DeleteOrphanProxies` directly against an isolated PostgreSQL schema, using
only APIs both revisions share. No checker or statistics load ran beside it.

| Measurement | main | branch |
| --- | --- | --- |
| Re-import of a seeded 10,000-route pool, 400 batches of 250 routes: average per batch | 39–51 ms | 25–48 ms |
| Same, WAL written | 48.6 MB | 6.0–8.4 MB |
| Same, `proxies` rows updated | 100,000 | 0 |
| Same, dead `proxies` tuples afterwards | 51,248–58,209 | 0 |
| 100,000 new routes in 20 imports of 5,000 into one workspace | 60.3–60.7 s | 8.8–9.9 s |
| 2,000 new routes into 100 workspaces (scraper shape), first import | 15.9–16.5 s | 14.2–15.4 s |
| Same 2,000 routes into the same 100 workspaces again | 17.2–17.5 s | 8.4–8.7 s |
| One orphan-cleanup pass over 200,000 routes with 20,000 orphans | 0.44–0.76 s | 1.79–2.66 s |

Re-imports stop rewriting existing routes, so the WAL and dead tuples they
produced disappear. Batch latency on an idle database overlaps between the two
revisions; the larger effect under load is that statistics writes no longer
wait for imports.

The new-route speedup comes from the planning query, not from sorting. On
`main`, the planning query joined the workspace's `user_proxies` to `proxies`.
With PostgreSQL's slow-statement log enabled, three of the twenty batches spent
10.8 s, 11.1 s and 14.3 s in that query while the workspace grew faster than its
table statistics were refreshed. Feeding `main` hash-sorted input left the run
at 58.6 s. The new query starts from the unique `hash` index on `proxies`; with
fresh statistics both queries take a few milliseconds
(`EXPLAIN (ANALYZE, BUFFERS)` on 5,000 new hashes against a workspace managing
100,000 routes: 6.3 ms old, 3.3 ms new).

An earlier version of the branch queried each further workspace's management
with all input hashes. That made the 100-workspace first import 5% slower than
`main` (16.1 s against 15.3 s); further workspaces now query only routes that
already exist, and a first import issues no such queries.

Orphan cleanup is slower per pass because it pages through IDs and locks and
rechecks candidates instead of issuing one delete. At this rate a pass over a
million routes needs roughly 9–13 s, inside the proxy phase's half of the 45 s
run budget, and a longer pass continues in the next run.

## Load test

The `magpie` repository's k6 gate in smoke mode with 30-minute read and write
suites and a 2-minute mixed soak, against a Docker stack with Compose's default
limits (backend 2 CPU and 1 GB) on an internal network without internet
access. The gate seeds a 10,000-route pool in RFC 5737 documentation networks
first, and the write suite re-imports 250 routes from it twice per second while
the checker runs. "main" is image 36be00e, "branch" the change.

| Write suite (3,601 imports) | main | branch |
| --- | --- | --- |
| Failed imports | 1 (`40P01`, import vs statistics insert) | 0 |
| PostgreSQL `deadlocks` counter | not recorded (1 in the log) | 0 |
| Average | 40.5 ms | 37.2 ms |
| p95 | 51.9 ms | 51.9 ms |
| Maximum | 1,008 ms (the deadlocked request) | 396 ms |

The five read scenarios (117,000 requests) had no failures on either revision,
and their p95 stayed between 8 and 13 ms. During the run the database gained
67,992 statistics rows on the branch and 47,687 on `main`. Each revision ran
once, and the original failure rate was one in 3,601, so the load test alone
is weak evidence. The tests in `internal/database/import_lock_order_postgres_test.go`
reproduce the lock conflict deterministically: on `main` both import and
statistics overlap tests block until their timeout.
