package db

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// openPoolCountingRepo opens a one-table database through the counting driver,
// so "did this call read the row?" becomes an exact number. proxyPools is not
// part of coreSchema, so the test creates the table itself.
func openPoolCountingRepo(t *testing.T) (*Repo, *queryCountDriver) {
	t.Helper()
	cd := newQueryCountDriver(filepath.Join(t.TempDir(), "data.sqlite"))
	database := sql.OpenDB(cd)
	t.Cleanup(func() { database.Close() })
	if _, err := database.Exec(`CREATE TABLE IF NOT EXISTS proxyPools (
		id TEXT PRIMARY KEY,
		isActive INTEGER DEFAULT 1,
		testStatus TEXT,
		data TEXT NOT NULL,
		createdAt TEXT NOT NULL,
		updatedAt TEXT NOT NULL
	);`); err != nil {
		t.Fatalf("create proxyPools: %v", err)
	}
	return NewRepo(database), cd
}

// A cache hit reuses the parsed pool and its round-robin cursor, but must
// still check the row because independent writers cannot invalidate the cache.
func TestGetProxyPoolReusesUnchangedPool(t *testing.T) {
	repo, cd := openPoolCountingRepo(t)
	created, err := repo.InsertProxyPool(ProxyPoolData{Name: "p", ProxyURL: "http://172.17.0.1:8001", Type: "http"})
	if err != nil {
		t.Fatalf("insert pool: %v", err)
	}
	id := created["id"].(string)

	if _, err := repo.GetProxyPool(id); err != nil {
		t.Fatalf("first GetProxyPool: %v", err)
	}
	cd.count = map[string]int{}

	cached, err := repo.GetProxyPool(id)
	if err != nil {
		t.Fatalf("second GetProxyPool: %v", err)
	}
	if n := cd.countFor("FROM proxyPools WHERE id"); n != 1 {
		t.Errorf("cache-hit GetProxyPool read the row %d times, want 1", n)
	}
	if again, err := repo.GetProxyPool(id); err != nil || again != cached {
		t.Errorf("repeat call returned a different *ProxyPool pointer (err=%v)", err)
	}

	// A write invalidates: the next read hits the row exactly once and sees
	// the new value, not the cached pool.
	if err := repo.UpdateProxyPool(id, map[string]any{"name": "renamed"}); err != nil {
		t.Fatalf("update pool: %v", err)
	}
	cd.count = map[string]int{}
	fresh, err := repo.GetProxyPool(id)
	if err != nil {
		t.Fatalf("GetProxyPool after update: %v", err)
	}
	if fresh.Name != "renamed" {
		t.Errorf("GetProxyPool after update returned name %q, want %q", fresh.Name, "renamed")
	}
	if n := cd.countFor("FROM proxyPools WHERE id"); n != 1 {
		t.Errorf("GetProxyPool after a write queried %d times, want 1", n)
	}

	// Deletion must also force the fresh query — the cached pointer for a
	// deleted pool must never be served.
	if err := repo.DeleteProxyPool(id); err != nil {
		t.Fatalf("delete pool: %v", err)
	}
	cd.count = map[string]int{}
	if _, err := repo.GetProxyPool(id); err == nil {
		t.Error("GetProxyPool served a deleted pool")
	}
	if n := cd.countFor("FROM proxyPools WHERE id"); n != 1 {
		t.Errorf("GetProxyPool after DeleteProxyPool queried %d times, want 1", n)
	}
}

func TestProxyPoolIndependentWritesOnBothEngines(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		checkProxyPoolIndependentWrites(t, filepath.Join(t.TempDir(), "pools.sqlite"))
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("TEST_PG_DSN")
		if dsn == "" {
			t.Skip("TEST_PG_DSN not set; needs a live PostgreSQL")
		}
		checkProxyPoolIndependentWrites(t, dsn)
	})
}

func checkProxyPoolIndependentWrites(t *testing.T, dsn string) {
	t.Helper()
	reader, err := OpenDatabase(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	if err := EnsureCoreSchema(reader); err != nil {
		t.Fatal(err)
	}
	writer, err := OpenDatabase(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	repo := NewRepo(reader)
	row, err := repo.InsertProxyPool(ProxyPoolData{Name: "original", ProxyURL: "http://proxy.invalid"})
	if err != nil {
		t.Fatal(err)
	}
	id := row["id"].(string)
	t.Cleanup(func() {
		if err := repo.DeleteProxyPool(id); err != nil {
			t.Errorf("cleanup pool: %v", err)
		}
	})
	if pool, err := repo.GetProxyPool(id); err != nil || !pool.IsActive {
		t.Fatalf("prime pool: %+v, %v", pool, err)
	}

	// Use the independent handle directly: another process cannot call the
	// reader's local invalidation methods. Do not change updatedAt.
	mustExec(t, writer, `UPDATE proxyPools SET isActive = FALSE WHERE id = ?`, id)
	if pool, err := repo.GetProxyPool(id); err != nil || pool.IsActive {
		t.Errorf("read after disable: %+v, %v; want inactive", pool, err)
	}
	mustExec(t, writer, `UPDATE proxyPools SET data = ? WHERE id = ?`, `{"name":"edited","proxyUrl":"http://edited.invalid"}`, id)
	if pool, err := repo.GetProxyPool(id); err != nil || pool.Name != "edited" {
		t.Errorf("read after edit: %+v, %v; want edited", pool, err)
	}
	mustExec(t, writer, `DELETE FROM proxyPools WHERE id = ?`, id)
	if pool, err := repo.GetProxyPool(id); pool != nil || !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("read after delete: %+v, %v; want sql.ErrNoRows", pool, err)
	}
}
