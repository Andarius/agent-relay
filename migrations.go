package main

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed migrations/*/*.sql
var migrations embed.FS

func openDatabase(path, store string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	// Concurrent first opens can return SQLITE_BUSY immediately while enabling WAL.
	for delay := 10 * time.Millisecond; ; delay *= 2 {
		err = migrate(db, store)
		if err == nil {
			return db, nil
		}
		e, ok := errors.AsType[*sqlite.Error](err)
		if !ok || e.Code()&0xff != sqlite3.SQLITE_BUSY || delay > 80*time.Millisecond {
			db.Close()
			return nil, fmt.Errorf("init %s schema: %w", store, err)
		}
		time.Sleep(delay)
	}
}

func migrate(db *sql.DB, store string) (err error) {
	dir := "migrations/" + store
	steps, err := migrations.ReadDir(dir)
	if err != nil {
		return err
	}
	for i, step := range steps {
		if !strings.HasPrefix(step.Name(), fmt.Sprintf("%03d_", i+1)) {
			return fmt.Errorf("expected migration %03d, found %s", i+1, step.Name())
		}
	}

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var version int
	readVersion := func() error {
		if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version < 0 || version > len(steps) {
			return fmt.Errorf("unsupported schema version %d (latest %d)", version, len(steps))
		}
		return nil
	}
	if err := readVersion(); err != nil || version == len(steps) {
		return err
	}

	// Another process may finish the upgrade while we wait for the writer lock.
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_, rollbackErr := conn.ExecContext(ctx, "ROLLBACK")
			err = errors.Join(err, rollbackErr)
		}
	}()
	if err := readVersion(); err != nil {
		return err
	}
	for _, step := range steps[version:] {
		file := dir + "/" + step.Name()
		if err := applyMigration(ctx, conn, file); err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		version++
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
			return err
		}
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}

func applyMigration(ctx context.Context, conn *sql.Conn, file string) error {
	// Unversioned databases may already have either of these columns.
	var table, column string
	switch file {
	case "migrations/local/002_notifications.sql":
		table, column = "local_messages", "notified_at"
	case "migrations/relay/002_cards.sql":
		table, column = "messages", "card"
	}
	if table != "" {
		var exists bool
		err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name = ?)", table, column).Scan(&exists)
		if err != nil || exists {
			return err
		}
	}
	script, err := migrations.ReadFile(file)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, string(script))
	return err
}
