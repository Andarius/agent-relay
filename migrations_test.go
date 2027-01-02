package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func legacyDatabase(t *testing.T, path, store string) *sql.DB {
	t.Helper()
	script, err := os.ReadFile(filepath.Join("testdata", store+"-legacy.sql"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(string(script)); err != nil {
		t.Fatal(err)
	}
	return db
}

func checkVersion(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var got int
	if err := db.QueryRow("PRAGMA user_version").Scan(&got); err != nil || got != want {
		t.Fatalf("schema version = %d, want %d: %v", got, want, err)
	}
}

func checkUpgrade(t *testing.T, db *sql.DB, store string) {
	t.Helper()
	steps, err := migrations.ReadDir("migrations/" + store)
	if err != nil {
		t.Fatal(err)
	}
	checkVersion(t, db, len(steps))
	var status string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&status); err != nil || status != "ok" {
		t.Fatalf("integrity check: %q, %v", status, err)
	}
}

func TestOldStoreGetsCardColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relay.db")
	db := legacyDatabase(t, path, "relay")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Insert(t.Context(), msgID, "in", "linux-mini", "hi", "", cardID); err != nil {
		t.Fatal(err)
	}
	store.Close()
	checkUpgrade(t, db, "relay")

	// Also adopt a database from releases that already wrote cards.
	if _, err := db.Exec("PRAGMA user_version = 0"); err != nil {
		t.Fatal(err)
	}
	store, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	got, err := store.TakeInbox(t.Context(), false, 10, "")
	if err != nil || len(got) != 2 || got[0].Body != "question" || got[1].Card != cardID {
		t.Fatalf("relay mail after upgrade = %+v, %v", got, err)
	}
	checkUpgrade(t, db, "relay")
}

func TestLocalUpgradePreservesNotificationsAndUnreadMail(t *testing.T) {
	dir := t.TempDir()
	db := legacyDatabase(t, filepath.Join(dir, "local.db"), "local")
	store := openRequestStore(t, dir)
	senders, err := store.ClaimUnnotified(t.Context(), []string{"bob"})
	if err != nil || len(senders) != 1 || senders[0] != "alice" {
		t.Fatalf("first notification = %v, %v", senders, err)
	}
	store.Close()
	checkUpgrade(t, db, "local")

	// Also adopt an unversioned mailbox that already sent a notification.
	if _, err := db.Exec("PRAGMA user_version = 0"); err != nil {
		t.Fatal(err)
	}
	store = openRequestStore(t, dir)
	if got, err := store.ClaimUnnotified(t.Context(), []string{"bob"}); err != nil || len(got) != 0 {
		t.Fatalf("duplicate notification = %v, %v", got, err)
	}
	got, err := store.PeekUnread(t.Context(), "bob")
	if err != nil || len(got) != 1 || got[0].Body != "question" {
		t.Fatalf("local mail after upgrade = %+v, %v", got, err)
	}
	checkUpgrade(t, db, "local")
}

func TestCurrentSchemaOpensDuringWrite(t *testing.T) {
	dir := t.TempDir()
	store := openRequestStore(t, dir)
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(insertLocalMessage, "uncommitted", "alice", "bob", "question", now()); err != nil {
		t.Fatal(err)
	}
	reader := openRequestStore(t, dir)
	if got, err := reader.PeekUnread(t.Context(), "bob"); err != nil || len(got) != 0 {
		t.Fatalf("read during write = %v, %v", got, err)
	}
}

func TestMigrationFailureRollsBack(t *testing.T) {
	dir := t.TempDir()
	db := legacyDatabase(t, filepath.Join(dir, "local.db"), "local")
	// Force step 003 to fail after the column was added in step 002.
	if _, err := db.Exec("CREATE INDEX local_conversations ON local_messages (sender)"); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenLocalStore(dir); err == nil || !strings.Contains(err.Error(), "003_conversations.sql") {
		t.Fatalf("expected the failing migration name, got %v", err)
	}
	checkVersion(t, db, 0)
	var columns int
	if err := db.QueryRow("SELECT count(*) FROM pragma_table_info('local_messages') WHERE name = 'notified_at'").Scan(&columns); err != nil || columns != 0 {
		t.Fatalf("partially applied migration: %d columns, %v", columns, err)
	}
	if _, err := db.Exec("DROP INDEX local_conversations"); err != nil {
		t.Fatal(err)
	}
	s := openRequestStore(t, dir)
	if got, err := s.PeekUnread(t.Context(), "bob"); err != nil || len(got) != 1 {
		t.Fatalf("mail after retry = %+v, %v", got, err)
	}
}

func TestNewerDatabaseIsLeftAlone(t *testing.T) {
	dir := t.TempDir()
	db := legacyDatabase(t, filepath.Join(dir, "local.db"), "local")
	if _, err := db.Exec("PRAGMA user_version = 9999"); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenLocalStore(dir); err == nil || !strings.Contains(err.Error(), "9999") {
		t.Fatalf("expected unsupported version, got %v", err)
	}
	checkVersion(t, db, 9999)
}
