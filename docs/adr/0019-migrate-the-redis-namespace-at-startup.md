# Migrate the Redis namespace at startup

Stop every Magpie backend that uses the shared Redis database before starting
any Maglane backend. Upgrade all instances together. Old instances can recreate
legacy keys and groups while upgraded instances use the new names.

On the first successful Redis connection, the backend acquires a renewable
lease, scans for `magpie:*` and uses `RENAMENX` to move keys to `maglane:`.
Redis preserves key types and expiry times. Other instances wait for the lease
before opening their Redis client. The proxy payloads and scheduling sets keep
their existing keys. Startup honors the moved queue bootstrap marker and rebuilds
the queues when that marker is absent. Pub/sub publishers and subscribers switch
names together.

For the default statistics stream, Redis preserves the entries and group during
the key rename. The migration creates the Maglane group at the old group's
last-delivered ID. It moves pending IDs to the new group in bounded atomic pages
and removes the old group after its pending list empties. The existing recovery
worker claims those entries. Already acknowledged entries stay behind the
cursor. PostgreSQL keeps the original default stream identity
`magpie:proxy_statistics:stream` for both replay deduplication and ledger
retirement, so an event committed before its acknowledgement still counts once.

If either statistics stream override is set, the configured key and group
stay in place. A single override keeps the legacy default for its unspecified
counterpart. The migration logs each key collision and leaves both keys in Redis.
A collision on the default statistics stream leaves the source data in the
legacy stream for operator reconciliation.

The operation is repeatable after an interruption. Only the first successful
connection in a process runs the scan. The migration adds zero cryptographic
operations, JSON encodes, Redis commands or database queries per proxy check.
