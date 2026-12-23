### Fork: proxy pool lookups reflect external writes

Unlike the cache-first optimization documented in upstream v1.9.20, this fork checks the database on every lookup. Independent edits, disables, and deletes take effect on the next lookup in SQLite and PostgreSQL. Unchanged rows reuse the parsed pool and its round-robin cursor without another JSON decode.
