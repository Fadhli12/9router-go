package db

import (
	"path/filepath"
	"testing"
)

// TestApiKeyColumnsProbeAnswersOnBothEngines pins the apiKeys column probe to
// the catalog of the engine it runs on: PRAGMA table_info is SQLite-only, and
// on PostgreSQL it is a syntax error. The fallback (full set) happened to be
// right on PG, but hid the failed probe behind an assumed answer.
//
// The probe reports lower-cased names on both engines: PostgreSQL folds
// unquoted identifiers, SQLite preserves the declared camelCase.
func TestApiKeyColumnsProbeAnswersOnBothEngines(t *testing.T) {
	run := func(t *testing.T, r *Repo) {
		t.Helper()
		present, err := apiKeysColumns(r.db)
		if err != nil {
			t.Fatalf("apiKeysColumns: %v", err)
		}
		for _, col := range []string{
			"id", "maxconcurrent", "allowedproviders", "limitmicros",
			"ratelimitrph", "ratelimitrpd", "note", "contextlimit",
		} {
			if !present[col] {
				t.Errorf("column %s not reported by the probe", col)
			}
		}
		if got := r.apiKeyColumnsFor(); got != apiKeyColumns {
			t.Errorf("apiKeyColumnsFor() resolved a reduced set on a fully bootstrapped database")
		}
	}
	t.Run("sqlite", func(t *testing.T) {
		run(t, openEphemeralSchemaDB(t))
	})
	t.Run("postgres", func(t *testing.T) {
		run(t, pgProbeRepo(t))
	})
}

// TestApiKeyColumnSetMiddleLegacySchema pins the middle set: a database that
// already carries the F-1 rate-limit and concurrency columns but none of the
// F-2 budget columns must resolve to apiKeyColumnsLegacy. The full read would
// fail on the missing budget columns, and the base read would silently drop
// the rate limits the operator configured.
func TestApiKeyColumnSetMiddleLegacySchema(t *testing.T) {
	conn, err := OpenDatabase(filepath.Join(t.TempDir(), "middle.sqlite"))
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	if _, err := conn.Exec(`CREATE TABLE apiKeys (
		id TEXT PRIMARY KEY,
		key TEXT UNIQUE NOT NULL,
		name TEXT,
		machineId TEXT,
		isActive INTEGER DEFAULT 1,
		createdAt TEXT NOT NULL,
		rateLimitRPM INTEGER DEFAULT 0,
		rateLimitTPM INTEGER DEFAULT 0,
		rateLimitConcurrency INTEGER DEFAULT 0,
		tokenQuota INTEGER DEFAULT 0,
		queueTimeoutMs INTEGER DEFAULT 0,
		keyHash TEXT DEFAULT '',
		lookupHash TEXT DEFAULT '',
		keyDisplay TEXT DEFAULT '',
		expiresAt TEXT DEFAULT '',
		lastUsedAt TEXT DEFAULT '',
		usedCount INTEGER DEFAULT 0,
		metadata TEXT DEFAULT '',
		planId TEXT DEFAULT '',
		maxConcurrent INTEGER DEFAULT 0,
		allowedProviders TEXT DEFAULT ''
	)`); err != nil {
		t.Fatalf("middle apiKeys setup: %v", err)
	}

	r := NewRepo(conn)
	if got := r.apiKeyColumnsFor(); got != apiKeyColumnsLegacy {
		t.Fatalf("apiKeyColumnsFor() on the middle schema resolved the wrong set")
	}
	if err := r.CreateApiKey("mid", "sk-middle-legacy-key-0000001", "middle", "m"); err != nil {
		t.Fatalf("CreateApiKey: %v", err)
	}
	// SetApiKeyRateLimit would name the hourly/daily columns the middle schema
	// does not have, so the stored limits are written directly.
	if _, err := conn.Exec(
		`UPDATE apiKeys SET rateLimitRPM = 11, rateLimitTPM = 22, rateLimitConcurrency = 33 WHERE id = 'mid'`,
	); err != nil {
		t.Fatalf("seed rate limits: %v", err)
	}

	keys, err := r.GetApiKeys()
	if err != nil {
		t.Fatalf("GetApiKeys on the middle schema: %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("GetApiKeys returned %d keys, want 1", len(keys))
	}
	if keys[0].RateLimitRPM == nil || *keys[0].RateLimitRPM != 11 {
		t.Errorf("RateLimitRPM = %v, want 11: the rate-limit columns must still be read", keys[0].RateLimitRPM)
	}
	if keys[0].LimitMicros != 0 {
		t.Errorf("LimitMicros = %d, want 0: the budget axes are absent from this schema", keys[0].LimitMicros)
	}
}
