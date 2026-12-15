package db

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPerformBackupCreatesValidSQLiteFile(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "source.sqlite")
	raw, err := OpenDatabase(dbPath)
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	defer raw.Close()

	if _, err := raw.Exec(`CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO t (v) VALUES ('hello')`); err != nil {
		t.Fatalf("insert: %v", err)
	}

	repo := NewRepo(raw)
	destDir := filepath.Join(tmpDir, "backups")
	dest, err := repo.PerformBackup(destDir, 7)
	if err != nil {
		t.Fatalf("PerformBackup: %v", err)
	}

	if !strings.HasPrefix(filepath.Base(dest), "9router_backup_") || !strings.HasSuffix(dest, ".db") {
		t.Fatalf("unexpected backup name %q", dest)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("backup file missing: %v", err)
	}

	check, err := sql.Open("sqlite", dest)
	if err != nil {
		t.Fatalf("open backup: %v", err)
	}
	defer check.Close()
	var v string
	if err := check.QueryRow(`SELECT v FROM t LIMIT 1`).Scan(&v); err != nil {
		t.Fatalf("query backup: %v", err)
	}
	if v != "hello" {
		t.Fatalf("backup content = %q, want %q", v, "hello")
	}
}

func TestPerformBackupPrunesOldFiles(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "source.sqlite")
	raw, err := OpenDatabase(dbPath)
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	defer raw.Close()
	repo := NewRepo(raw)

	destDir := filepath.Join(tmpDir, "backups")
	if err := os.MkdirAll(destDir, 0755); err != nil {
		t.Fatal(err)
	}

	old := filepath.Join(destDir, "9router_backup_20200101_000000.db")
	recent := filepath.Join(destDir, "9router_backup_29990101_000000.db")
	other := filepath.Join(destDir, "unrelated.db")
	for _, p := range []string{old, recent, other} {
		if err := os.WriteFile(p, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(old, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	if _, err := repo.PerformBackup(destDir, 7); err != nil {
		t.Fatalf("PerformBackup: %v", err)
	}

	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old backup should be pruned, stat err = %v", err)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Fatalf("recent backup should remain: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("unrelated file should remain: %v", err)
	}
}

// TestStartBackupWorkerDoesNotBackUpOnCancelledContext pins the shutdown
// contract: a worker whose context is already cancelled must not run the
// immediate first backup. It used to run unconditionally, so a worker that the
// scheduler started late -- after the fx OnStop hook had cancelled it and
// closed the database -- still called os.MkdirAll on the backup directory and
// logged "scheduled backup failed" for the closed handle. That write is what
// races t.TempDir's RemoveAll in the internal/app tests.
func TestStartBackupWorkerDoesNotBackUpOnCancelledContext(t *testing.T) {
	tmpDir := t.TempDir()
	raw, err := OpenDatabase(filepath.Join(tmpDir, "source.sqlite"))
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	defer raw.Close()
	repo := NewRepo(raw)
	destDir := filepath.Join(tmpDir, "backups")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	errCh := make(chan error, 1)
	done := repo.StartBackupWorker(ctx, destDir, 7, func(err error) { errCh <- err })

	// Wait for the worker to exit instead of sleeping: once done is closed no
	// backup can still be in flight, so the assertions below are deterministic.
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not exit for an already-cancelled context")
	}

	// A backup that ran would have reported its error before exiting.
	select {
	case err := <-errCh:
		t.Fatalf("cancelled worker ran a backup: %v", err)
	default:
	}

	entries, err := os.ReadDir(destDir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read backup dir: %v", err)
	}
	if len(entries) > 0 {
		t.Fatalf("cancelled worker left %d entries in the backup dir", len(entries))
	}
}

// TestStartBackupWorkerDoneClosesOnCancel pins the join contract: cancelling
// the context must let a caller wait until the worker has exited, so it can
// close the database or remove the backup directory without racing it.
func TestStartBackupWorkerDoneClosesOnCancel(t *testing.T) {
	tmpDir := t.TempDir()
	raw, err := OpenDatabase(filepath.Join(tmpDir, "source.sqlite"))
	if err != nil {
		t.Fatalf("OpenDatabase: %v", err)
	}
	defer raw.Close()
	repo := NewRepo(raw)

	ctx, cancel := context.WithCancel(context.Background())
	done := repo.StartBackupWorker(ctx, filepath.Join(tmpDir, "backups"), 7, nil)
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not exit after its context was cancelled")
	}
}
