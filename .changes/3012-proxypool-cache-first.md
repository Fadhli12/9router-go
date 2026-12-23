### Proxy pool lookups reflect changes from other processes

`GetProxyPool` checks the database on every lookup, so independent edits,
disables, and deletes take effect on the next lookup in SQLite and PostgreSQL.
Unchanged rows reuse the parsed pool and its round-robin cursor without another
JSON decode.
