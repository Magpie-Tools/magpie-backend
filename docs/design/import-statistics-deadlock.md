# Import, statistics and orphan-cleanup lock order

Agreed on 30 November 2026 by Claude Opus 5.5 and GPT-6.2 Astra after five
review rounds, and confirmed by the user for implementation. Measurements are
in [docs/performance/import-statistics-deadlock-2026-11-30.md](../performance/import-statistics-deadlock-2026-11-30.md).

## Problem

A 30-minute load test with the checker running lost one of 3,601 proxy imports
to `deadlock detected (SQLSTATE 40P01)`. The import upserted routes with
`ON CONFLICT (hash) DO UPDATE SET hash = excluded.hash` to get the IDs of
existing routes. Because `hash` has a unique index, PostgreSQL treats that as a
key update and takes an exclusive row lock on every existing route in the
batch. Each `proxy_statistics` insert checks its foreign key with `FOR KEY
SHARE` on the same route, and the two lock modes conflict. Imports lock routes
in input order and statistics in event order, so two transactions sharing two
routes could wait on each other. The scraper imports through the same function
for every subscribed workspace, so this path runs continuously in production.

The single-statement orphan cleanup had a related problem. It deleted routes in
whatever order its plan visited them, so it could deadlock with an import, and
a route that gained an owner while cleanup waited made its whole statement fail
with a foreign-key violation.

## Decision

Imports never take an exclusive lock on an existing route and never rewrite a
route their planning query found. Orphan cleanup never waits on a route lock.
The statistics transaction is unchanged.

## Import (`internal/database/database_proxy_ingestion.go`)

The import keeps one transaction per call and takes locks in this order:

1. Workspace subscription rows `FOR UPDATE`, in ascending workspace ID. A
   workspace without a subscription row stays unlimited and takes no lock.
2. Existing routes `FOR KEY SHARE`, in hash order (`resolveExistingRoutes`).
   One query per parameter-safe chunk of hash-sorted input both resolves route
   IDs and reads the first workspace's management through a `LEFT JOIN` on
   `user_proxies`. The lock is on the preserved side only (`OF p`) and only on
   PostgreSQL. It keeps a route from being deleted before commit and is
   compatible with statistics foreign-key checks and with non-key updates.
   Further workspaces reuse the query without the lock.
3. Routes the lookup did not find, inserted in hash order (`insertMissingRoutes`)
   with `ON CONFLICT (hash) DO UPDATE SET created_at = proxies.created_at
   RETURNING id, hash`. The conflict arm runs only when another transaction
   created the route after the lookup; assigning a non-key column takes
   `FOR NO KEY UPDATE` and returns the winner's ID. Returned rows are checked
   against their own hashes, and every input route must resolve to an ID before
   any association is written.
4. `user_proxies`, workspace by workspace. Only routes the planner found
   unmanaged go through the `ON CONFLICT DO NOTHING` insert. One credentials
   update covers the managed routes and any insert that lost a race, so
   management deleted after planning is not recreated.
5. Usage rows, refreshed after the association loop for the workspaces that
   inserted management, in ascending ID. Statistics ingestion also takes them
   after its larger writes.

Capacity is still allocated in input order under the subscription lock, and
results are returned in input order. There are no application retries: a
remaining `40P01` or `40001` is logged with its SQLSTATE and returned, because
it would mean a lock cycle with a writer that does not follow this order.

## Orphan cleanup (`internal/database/database_proxy_cleanup.go`)

`DeleteOrphanProxiesPage` runs one bounded page per READ COMMITTED transaction,
following the finite-scan pattern of `PruneObsoleteCheckerEvidencePage`:

1. Read at most `limit` route IDs after the cursor (default 5,000, an
   index-only range on the primary key). This bounds the IDs examined, not the
   orphans found.
2. Lock the orphans among exactly those IDs with `FOR UPDATE OF p SKIP LOCKED`.
   A route an import holds is skipped, so cleanup never waits on an import. An
   ID inside the range that commits later waits for the next pass.
3. Delete the locked routes in a new statement that rechecks both conditions
   (no owner, no statistics inside the alert window) on a fresh snapshot.
4. Commit, and advance the cursor to the last examined ID even when nothing
   qualified. An empty page or reaching the pass's upper ID ends the pass.

The cursor fixes the pass's upper ID and alert-window cutoff at its first page.
The maintenance job keeps it across scheduled runs while it holds leadership,
gives the proxy phase half of `PROXY_ORPHAN_CLEAN_MAX_RUN_DURATION` so the later
cleanup steps still run, and reports the routes removed by committed pages when
a later page fails. A new pass starts from the lowest ID, which revisits routes
an earlier pass skipped. SQLite keeps the previous single guarded delete.
`DeleteOrphanProxies` runs one complete pass.

## Operation count

Per import batch of N distinct routes for one workspace, compared with the
previous code:

| Case | Statements | Route row versions | Route locks |
| --- | --- | --- | --- |
| All routes new | unchanged (planning query changes shape) | unchanged (N inserts) | none on new rows |
| All routes existing and managed | −2 (no route insert, no association insert) | −N updates | N `KEY SHARE` instead of N exclusive |
| Existing route newly managed by the workspace | its association insert remains | none | `KEY SHARE` |
| Route created concurrently after planning | unchanged | +1 non-key version of the winning row | `NO KEY UPDATE` |

The import adds one in-memory sort of its distinct routes. The checker's
statistics transaction gains no query, lock, row write, Redis command, JSON
encode or cryptographic operation. Orphan cleanup now issues per page one ID
query, one locking query, at most one delete and one transaction, plus one
`MAX(id)` query per pass, instead of one delete per run.

## Interactions

- A statistics insert for a route cleanup has locked waits for that page to
  commit and then fails its foreign-key check. Cleanup never waits on the
  statistics transaction, so there is no cycle. The checker already keeps the
  failed prefix and filters deleted routes on its next flush. The case needs a
  route still being checked without statistics inside the alert window.
- Bulk delete removes `user_proxies`, not routes, and is unchanged.
- Dev-seed teardown keeps its own delete; it is not on the production path.

## Tests

`internal/database/import_lock_order_postgres_test.go` covers both directions
of import and statistics overlap (both tests block on the previous code), two
workspaces creating the same route at once, management deleted during a mixed
re-import, cleanup skipping routes an import holds, an import waiting for
cleanup and recreating the deleted routes, a page locking only the IDs it read,
a sparse inventory across pages with a skipped route revisited by the next
pass, the guarded delete's recheck, the conflict arm's SQL and index guard, and
ID mapping for 70,000 interleaved, reversed, duplicated and credential-variant
routes across two workspaces. `internal/jobs/maintenance/orphan_cleanup_test.go`
covers the phase budget, cursor carry-over and committed counts.

The agreed design described the recheck test with a pause between the locking
statement's snapshot and its row lock. With `SKIP LOCKED` that statement never
waits, so production SQL offers no point to pause it there. The recheck is
tested directly on the delete statement instead, with candidates that gained an
owner or a recent statistic.
