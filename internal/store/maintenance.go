package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
	"github.com/pipelineorbit/fc-scaleset/internal/store/migrations"
)

const unknownMigration = "(not in this build)"

// restoreEUID is replaced in tests.
var restoreEUID = os.Geteuid

// StatusFile reports migrations without taking the controller's lock, creating
// a database, or applying migrations.
func StatusFile(ctx context.Context, dir string) ([]MigrationStatus, error) {
	conn, err := openMaintenance(filepath.Join(dir, DatabaseFile), true)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return fileStatus(ctx, conn)
}

func fileStatus(ctx context.Context, conn *sql.DB) ([]MigrationStatus, error) {
	// Do not use goose's Status here: it initializes the version table when
	// absent. Even an uninitialized database must remain untouched.
	rows, err := conn.QueryContext(ctx, "SELECT version_id, is_applied, tstamp FROM goose_db_version ORDER BY id")
	if err != nil {
		return nil, errors.New("cannot read the database's migration history")
	}
	defer rows.Close()
	applied := map[int64]MigrationStatus{}
	for rows.Next() {
		var m MigrationStatus
		if err := rows.Scan(&m.Version, &m.Applied, &m.AppliedAt); err != nil {
			return nil, errors.New("cannot read the database's migration history")
		}
		if m.Version != 0 {
			applied[m.Version] = m
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	names, err := migrations.FS.ReadDir(".")
	if err != nil {
		return nil, err
	}
	out := make([]MigrationStatus, 0, len(names))
	for _, entry := range names {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		v, err := strconv.ParseInt(strings.SplitN(entry.Name(), "_", 2)[0], 10, 64)
		if err != nil {
			return nil, err
		}
		m := applied[v]
		m.Version, m.Name = v, entry.Name()
		out = append(out, m)
		delete(applied, v)
	}
	for _, m := range applied {
		if m.Applied {
			m.Name = unknownMigration
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

func openMaintenance(path string, readOnly bool) (*sql.DB, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("cannot open the database: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("the database must be a regular file, not a symlink")
	}
	a := backup
	if !readOnly {
		a = writer
	}
	return sql.Open("sqlite", maintenanceDSN(path, a))
}

// RestoreOptions acknowledges revocations that cannot be inferred when the
// current database is missing or damaged. DeleteServers uses server names.
type RestoreOptions struct {
	DeleteServers []string
	KeepServers   bool
}

// RestoreAcknowledgement lists only public server names, never their tokens.
type RestoreAcknowledgement struct {
	Servers []string
}

func (e *RestoreAcknowledgement) Error() string {
	return "the current database is missing or unreadable; review the backup's servers and use --delete-server for revoked servers, or --keep-servers if none were revoked"
}

// RestoreFile stages and validates a backup, invalidates short-lived
// credentials, preserves the current database, and atomically installs the
// restored file. It holds the controller's lock throughout.
func RestoreFile(ctx context.Context, dir, source string, opts RestoreOptions) error {
	if !filepath.IsAbs(dir) {
		return errors.New("the state directory must be an absolute path")
	}
	if opts.KeepServers && len(opts.DeleteServers) != 0 {
		return errors.New("--keep-servers and --delete-server cannot be combined")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("the state directory must be a directory, not a symlink")
	}
	// Files restore creates belong to the user running it. As anyone else,
	// such as root, the controller couldn't open the restored database.
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != restoreEUID() {
		return fmt.Errorf("run restore as the state directory's owner (UID %d), for example with sudo -u fc-scaleset", st.Uid)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	lock, err := lockDir(dir)
	if err != nil {
		return err
	}
	defer lock.Close()

	path := filepath.Join(dir, DatabaseFile)
	source, err = filepath.Abs(source)
	if err != nil {
		return err
	}
	if source == path {
		return errors.New("the restore source must not be the current database")
	}
	input, err := openMaintenance(source, true)
	if err != nil {
		return fmt.Errorf("cannot open the restore source: %w", err)
	}
	defer input.Close()
	if err := validateRestore(ctx, input); err != nil {
		return fmt.Errorf("invalid restore source: %w", err)
	}
	stage, err := os.MkdirTemp(dir, ".restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := os.Chmod(stage, 0o700); err != nil {
		return err
	}
	staged := filepath.Join(stage, DatabaseFile)
	if err := vacuumInto(ctx, input, staged); err != nil {
		return err
	}
	// Validate the snapshot too: the source may have changed during copying.
	replacement, err := openMaintenance(staged, false)
	if err != nil {
		return err
	}
	defer replacement.Close()
	if err := validateRestore(ctx, replacement); err != nil {
		return fmt.Errorf("invalid restore snapshot: %w", err)
	}

	current, currentErr := openMaintenance(path, true)
	if currentErr == nil {
		defer current.Close()
		currentErr = validateRestore(ctx, current)
	}
	servers, err := replacement.QueryContext(ctx, "SELECT id, name, token_hash FROM servers ORDER BY name")
	if err != nil {
		return errors.New("cannot read the backup's server identities")
	}
	var names, revoked []string
	for servers.Next() {
		var id, name string
		var token []byte
		if err := servers.Scan(&id, &name, &token); err != nil {
			servers.Close()
			return errors.New("cannot read the backup's server identities")
		}
		names = append(names, name)
		if currentErr == nil {
			var exists bool
			err := current.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM servers WHERE id = ? AND token_hash = ?)", id, token).Scan(&exists)
			if err != nil {
				currentErr = err
			} else if !exists {
				revoked = append(revoked, id)
			}
		}
	}
	err = errors.Join(servers.Err(), servers.Close())
	if err != nil {
		return err
	}
	if currentErr != nil && !opts.KeepServers && len(opts.DeleteServers) == 0 {
		return &RestoreAcknowledgement{Servers: names}
	}
	for _, name := range opts.DeleteServers {
		found := false
		for _, candidate := range names {
			found = found || candidate == name
		}
		if !found {
			return fmt.Errorf("server %q is not in the backup", name)
		}
	}
	tx, err := replacement.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, statement := range []string{"DELETE FROM ui_sessions", "DELETE FROM join_tokens"} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return errors.New("cannot invalidate the backup's sessions and join tokens")
		}
	}
	q := db.New(tx)
	for _, name := range opts.DeleteServers {
		server, err := q.GetServerByName(ctx, name)
		if err != nil {
			return errors.New("cannot read a restored server")
		}
		revoked = append(revoked, server.ID)
	}
	if len(revoked) > 0 {
		rev, err := q.NextRevision(ctx)
		if err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		for _, id := range revoked {
			if err := revokeServer(ctx, q, id, now, rev); err != nil {
				return errors.New("cannot revoke a restored server")
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if err := checkpointClose(ctx, replacement); err != nil {
		return err
	}
	if err := syncFile(staged); err != nil {
		return err
	}

	// Keep every existing backup. A separate directory also holds the raw
	// files if the current database is too damaged for a consistent snapshot.
	history := filepath.Join(dir, BackupDir)
	if err := os.MkdirAll(history, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(history, 0o700); err != nil {
		return err
	}
	saved, err := os.MkdirTemp(history, "before-restore-"+time.Now().UTC().Format("20060102T150405Z")+"-")
	if err != nil {
		return err
	}
	if err := os.Chmod(saved, 0o700); err != nil {
		return err
	}
	if currentErr == nil {
		if err := vacuumInto(ctx, current, filepath.Join(saved, DatabaseFile)); err != nil {
			return fmt.Errorf("cannot preserve the current database: %w", err)
		}
		if err := current.Close(); err != nil {
			return err
		}
		c, err := openMaintenance(path, false)
		if err != nil {
			return err
		}
		if err := checkpointClose(ctx, c); err != nil {
			return err
		}
	} else {
		if current != nil {
			if err := current.Close(); err != nil {
				return err
			}
		}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := preserveRaw(path+suffix, filepath.Join(saved, DatabaseFile+suffix)); err != nil {
				return fmt.Errorf("cannot preserve the unreadable current database: %w", err)
			}
		}
	}
	if err := syncDir(saved); err != nil {
		return err
	}
	if err := syncDir(history); err != nil {
		return err
	}
	if err := syncDir(dir); err != nil {
		return err
	}
	// A stale WAL must never be replayed over the replacement. For a readable
	// current database checkpointClose has already made its main file durable.
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Rename(staged, path); err != nil {
		return fmt.Errorf("cannot install the restored database: %w", err)
	}
	return syncDir(dir)
}

// revokeServer deletes a server as the controller's server delete --force
// does: its runners stop, their microVMs count as gone, and those without a
// registration end. Its workers remove the remaining registrations. A bare
// delete would leave active runners with no server, which nothing cleans up.
func revokeServer(ctx context.Context, q *db.Queries, id string, now, rev int64) error {
	runners, err := q.ListServerRunners(ctx, &id)
	if err != nil {
		return err
	}
	for _, rn := range runners {
		switch rn.Phase {
		case "registering":
			_, err = q.StopRegisteringRunner(ctx, db.StopRegisteringRunnerParams{EndReason: "stopped", Now: now, Revision: rev, Name: rn.Name})
		case "starting", "idle", "busy":
			_, err = q.StopRunner(ctx, db.StopRunnerParams{EndReason: "stopped", Now: now, Revision: rev, Name: rn.Name})
		case "stopping":
			_, err = q.StopOverrunRunner(ctx, db.StopOverrunRunnerParams{Revision: rev, Name: rn.Name})
		}
		if err != nil {
			return err
		}
		if _, err := q.MarkVMGone(ctx, db.MarkVMGoneParams{Now: now, Name: rn.Name}); err != nil {
			return err
		}
		if _, err := q.TerminateRunner(ctx, db.TerminateRunnerParams{Now: now, Revision: rev, Name: rn.Name}); err != nil {
			return err
		}
	}
	_, err = q.DeleteServer(ctx, id)
	return err
}

func checkpointClose(ctx context.Context, conn *sql.DB) error {
	defer conn.Close()
	var busy, log, checkpointed int
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &log, &checkpointed); err != nil {
		return errors.New("cannot checkpoint the database before restoring")
	}
	if busy != 0 {
		return errors.New("the database is busy; stop other database readers before restoring")
	}
	return conn.Close()
}

func preserveRaw(source, target string) error {
	info, err := os.Lstat(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("current database files must be regular files")
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return errors.Join(out.Sync(), out.Close())
}

func validateRestore(ctx context.Context, conn *sql.DB) error {
	var integrity string
	if err := conn.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		return errors.New("database integrity check failed")
	}
	status, err := fileStatus(ctx, conn)
	if err != nil {
		return err
	}
	var version int64
	pending := false
	for _, m := range status {
		if m.Name == unknownMigration {
			return ErrNewerDatabase
		}
		if !m.Applied {
			pending = true
		} else {
			if pending {
				return errors.New("database migration history has a gap")
			}
			version = m.Version
		}
	}
	if version == 0 {
		return errors.New("database has no controller schema")
	}
	// Compare with trusted embedded migrations, including indexes, foreign
	// keys and triggers. Preparing current queries alone misses missing
	// constraints and cannot validate a backup from an older supported schema.
	expected, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return err
	}
	defer expected.Close()
	expected.SetMaxOpenConns(1)
	p, err := goose.NewProvider(goose.DialectSQLite3, expected, migrations.FS, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		return err
	}
	if _, err := p.UpTo(ctx, version); err != nil {
		return err
	}
	schema := func(c *sql.DB) ([][4]string, error) {
		rows, err := c.QueryContext(ctx, `SELECT type, name, tbl_name, coalesce(sql, '') FROM sqlite_schema
			WHERE name NOT GLOB 'sqlite_*' ORDER BY type, name`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out [][4]string
		for rows.Next() {
			var row [4]string
			if err := rows.Scan(&row[0], &row[1], &row[2], &row[3]); err != nil {
				return nil, err
			}
			out = append(out, row)
		}
		return out, rows.Err()
	}
	got, err := schema(conn)
	if err != nil {
		return errors.New("cannot inspect database schema")
	}
	want, err := schema(expected)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(got, want) {
		return errors.New("database schema does not match its embedded migrations")
	}
	rows, err := conn.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return errors.New("cannot check database foreign keys")
	}
	defer rows.Close()
	if rows.Next() || rows.Err() != nil {
		return errors.New("database foreign key check failed")
	}
	return nil
}
