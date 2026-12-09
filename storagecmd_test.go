package main

import (
	"bytes"
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/pressly/goose/v3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/store"
	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
	"github.com/pipelineorbit/fc-scaleset/internal/store/migrations"
)

func storageCommand(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := &cobra.Command{Use: "controller", SilenceUsage: true, SilenceErrors: true}
	addStorageCommands(cmd)
	var out, stderr bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), stderr.String(), err
}

func storageStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), dir, store.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

func storageSQL(t *testing.T, path string) *sql.DB {
	t.Helper()
	dsn := (&url.URL{Scheme: "file", OmitHost: true, Path: path, RawQuery: "mode=rw&_pragma=foreign_keys(1)"}).String()
	c, err := sql.Open("sqlite", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	return c
}

func storageExec(t *testing.T, c *sql.DB, statement string, args ...any) {
	t.Helper()
	_, err := c.Exec(statement, args...)
	require.NoError(t, err)
}

func storageServer(t *testing.T, s *store.Store, id, name string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.Tx(ctx, func(q *db.Queries) error {
		return q.InsertServer(ctx, db.InsertServerParams{
			ID: id, Name: name, TokenHash: []byte("obviously-fake-hash-" + id),
			JoinTokenID: "fake-join", Labels: "{}", Dedicated: "[]", JoinedAt: 1,
		})
	}))
}

func storageCount(t *testing.T, c *sql.DB, table string) int {
	t.Helper()
	var n int
	require.NoError(t, c.QueryRow("SELECT count(*) FROM "+table).Scan(&n))
	return n
}

func TestStorageBackupAndStatusWithLiveController(t *testing.T) {
	dir := t.TempDir()
	s := storageStore(t, dir)
	ctx := context.Background()
	require.NoError(t, s.Tx(ctx, func(q *db.Queries) error {
		_, err := q.NextRevision(ctx)
		return err
	}))
	path := filepath.Join(t.TempDir(), "backup's copy.db")
	_, _, err := storageCommand(t, "backup", "--state-dir", dir, path)
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	copy := storageSQL(t, path)
	var rev int64
	require.NoError(t, copy.QueryRow("SELECT value FROM counters WHERE name = 'revision'").Scan(&rev))
	assert.Equal(t, int64(1), rev)
	require.NoError(t, copy.Close())
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	_, _, err = storageCommand(t, "backup", "--state-dir", dir, path)
	require.ErrorContains(t, err, "already exists")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)

	files := map[string][]byte{}
	for _, name := range []string{store.DatabaseFile, store.DatabaseFile + "-wal", store.DatabaseFile + "-shm"} {
		files[name], err = os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
	}
	out, _, err := storageCommand(t, "migrate", "status", "--state-dir", dir)
	require.NoError(t, err)
	assert.Contains(t, out, "applied")
	assert.Contains(t, out, "00005_job_identity.sql")
	for name, before := range files {
		after, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		// SQLite reader bookkeeping can update shm; database and WAL may not change.
		if name != store.DatabaseFile+"-shm" {
			assert.Equal(t, before, after, name)
		}
	}
	_, _, err = storageCommand(t, "restore", "--state-dir", dir, path)
	require.ErrorIs(t, err, store.ErrLocked)
}

func TestStorageStatusDoesNotInitializeOrMigrate(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		dir := t.TempDir()
		_, _, err := storageCommand(t, "migrate", "status", "--state-dir", dir)
		require.Error(t, err)
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, entries)
	})
	t.Run("uninitialized", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, store.DatabaseFile)
		require.NoError(t, os.WriteFile(path, nil, 0o600))
		_, _, err := storageCommand(t, "migrate", "status", "--state-dir", dir)
		require.Error(t, err)
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Zero(t, info.Size())
		_, err = os.Stat(filepath.Join(dir, store.LockFile))
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("pending", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, store.DatabaseFile)
		require.NoError(t, os.WriteFile(path, nil, 0o600))
		c := storageSQL(t, path)
		p, err := goose.NewProvider(goose.DialectSQLite3, c, migrations.FS, goose.WithDisableGlobalRegistry(true))
		require.NoError(t, err)
		_, err = p.UpTo(context.Background(), 1)
		require.NoError(t, err)
		require.NoError(t, c.Close())
		before, err := os.ReadFile(path)
		require.NoError(t, err)
		out, _, err := storageCommand(t, "migrate", "status", "--state-dir", dir)
		require.NoError(t, err)
		assert.Contains(t, out, "pending")
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	})
}

func TestStorageRestoreRevocationsAndHistory(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := storageStore(t, dir)
	storageServer(t, s, "retained", "keep")
	storageServer(t, s, "revoked", "gone")
	storageServer(t, s, "old-identity", "reused-name")
	c := storageSQL(t, filepath.Join(dir, store.DatabaseFile))
	storageExec(t, c, "INSERT INTO ca VALUES (1, 'fake-certificate', 'obviously-fake-private-key', 1)")
	storageExec(t, c, "INSERT INTO ui_sessions VALUES (?, 'fake-password', 1, 9999, 1)", []byte("fake-session-hash"))
	storageExec(t, c, "INSERT INTO join_tokens VALUES ('fake-join', ?, '{}', '[]', 1, 1, 9999)", []byte("fake-join-hash"))
	storageExec(t, c, `INSERT INTO runners (name, scale_set, server_id, server_name, phase, vcpus, memory_mib, disk_gib, created_at)
		VALUES ('history', 'linux', 'revoked', 'gone', 'terminated', 1, 1024, 10, 1)`)
	// Active runners on revoked servers are stopped as a server delete would.
	storageExec(t, c, `INSERT INTO runners (name, scale_set, server_id, server_name, phase, registration, vcpus, memory_mib, disk_gib, created_at)
		VALUES ('busy-registered', 'linux', 'revoked', 'gone', 'busy', 'registered', 1, 1024, 10, 1),
		       ('idle-unregistered', 'linux', 'old-identity', 'reused-name', 'idle', 'none', 1, 1024, 10, 1),
		       ('registering', 'linux', 'revoked', 'gone', 'registering', 'unknown', 1, 1024, 10, 1),
		       ('kept', 'linux', 'retained', 'keep', 'idle', 'registered', 1, 1024, 10, 1)`)
	path := filepath.Join(t.TempDir(), "backup.db")
	_, _, err := storageCommand(t, "backup", "--state-dir", dir, path)
	require.NoError(t, err)
	require.NoError(t, s.Tx(ctx, func(q *db.Queries) error {
		if _, err := q.DeleteServer(ctx, "revoked"); err != nil {
			return err
		}
		_, err := q.DeleteServer(ctx, "old-identity")
		return err
	}))
	storageServer(t, s, "new-identity", "reused-name")
	storageExec(t, c, "INSERT INTO events VALUES ('after-backup', 2, 'info', 'test', '', '', 'preserve this history')")
	require.NoError(t, c.Close())
	require.NoError(t, s.Close())
	oldBackupDir := filepath.Join(dir, store.BackupDir)
	require.NoError(t, os.MkdirAll(oldBackupDir, 0o700))
	oldBackup := filepath.Join(oldBackupDir, "previous.db")
	require.NoError(t, os.WriteFile(oldBackup, []byte("earlier backup"), 0o600))

	_, _, err = storageCommand(t, "restore", "--state-dir", dir, path)
	require.NoError(t, err)
	restored := storageStore(t, dir)
	ca, err := restored.Read.GetCA(ctx)
	require.NoError(t, err)
	assert.Equal(t, "fake-certificate", ca.Certificate)
	assert.Equal(t, "obviously-fake-private-key", ca.PrivateKey)
	all, err := restored.Read.ListServers(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1)
	assert.Equal(t, "retained", all[0].ID, "a reused server name must not resurrect its revoked identity")
	r := storageSQL(t, filepath.Join(dir, store.DatabaseFile))
	assert.Zero(t, storageCount(t, r, "ui_sessions"))
	assert.Zero(t, storageCount(t, r, "join_tokens"))
	assert.Equal(t, 5, storageCount(t, r, "runners"), "runner history survives revoked servers")
	var server sql.NullString
	require.NoError(t, r.QueryRow("SELECT server_id FROM runners WHERE name = 'history'").Scan(&server))
	assert.False(t, server.Valid)
	type runnerState struct {
		phase, desired, endReason string
		vmGone, server            bool
	}
	got := map[string]runnerState{}
	rows, err := r.Query("SELECT name, phase, desired, end_reason, vm_gone_at IS NOT NULL, server_id IS NOT NULL FROM runners WHERE name != 'history'")
	require.NoError(t, err)
	for rows.Next() {
		var name string
		var st runnerState
		require.NoError(t, rows.Scan(&name, &st.phase, &st.desired, &st.endReason, &st.vmGone, &st.server))
		got[name] = st
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, map[string]runnerState{
		"busy-registered":   {"stopping", "stopped", "stopped", true, false},
		"idle-unregistered": {"terminated", "stopped", "stopped", true, false},
		"registering":       {"stopping", "stopped", "stopped", true, false},
		"kept":              {"idle", "running", "", false, true},
	}, got, "registrations left are removed by workers; none stays active without a server")
	preserved, err := filepath.Glob(filepath.Join(oldBackupDir, "before-restore-*", store.DatabaseFile))
	require.NoError(t, err)
	require.Len(t, preserved, 1)
	currentBackup := storageSQL(t, preserved[0])
	assert.Equal(t, 1, storageCount(t, currentBackup, "events"), "preserve current history, not just the restored history")
	info, err := os.Stat(preserved[0])
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	earlier, err := os.ReadFile(oldBackup)
	require.NoError(t, err)
	assert.Equal(t, "earlier backup", string(earlier))
	source := storageSQL(t, path)
	assert.Equal(t, 1, storageCount(t, source, "ui_sessions"), "the source backup is not edited")
	assert.Equal(t, 3, storageCount(t, source, "servers"))
}

func TestStorageRestoreRequiresRevocationAcknowledgement(t *testing.T) {
	sourceDir := t.TempDir()
	s := storageStore(t, sourceDir)
	storageServer(t, s, "id-keep", "keep")
	storageServer(t, s, "id-revoke", "revoke")
	path := filepath.Join(t.TempDir(), "backup.db")
	require.NoError(t, s.Backup(context.Background(), path))
	require.NoError(t, s.Close())

	for _, damaged := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "damaged"}[damaged], func(t *testing.T) {
			for _, action := range []string{"keep", "delete"} {
				t.Run(action, func(t *testing.T) {
					dir := t.TempDir()
					dbPath := filepath.Join(dir, store.DatabaseFile)
					if damaged {
						require.NoError(t, os.WriteFile(dbPath, []byte("unreadable sqlite database"), 0o600))
					}
					_, stderr, err := storageCommand(t, "restore", "--state-dir", dir, path)
					var ack *store.RestoreAcknowledgement
					require.ErrorAs(t, err, &ack)
					assert.Contains(t, stderr, `"keep"`)
					assert.Contains(t, stderr, `"revoke"`)
					assert.NotContains(t, stderr, "obviously-fake-hash")
					args := []string{"restore", "--state-dir", dir, path}
					if action == "keep" {
						args = append(args, "--keep-servers")
					} else {
						args = append(args, "--delete-server", "revoke")
					}
					_, _, err = storageCommand(t, args...)
					require.NoError(t, err)
					restored := storageStore(t, dir)
					all, err := restored.Read.ListServers(context.Background())
					require.NoError(t, err)
					if action == "keep" {
						assert.Len(t, all, 2)
					} else {
						require.Len(t, all, 1)
						assert.Equal(t, "keep", all[0].Name)
					}
					if damaged {
						files, err := filepath.Glob(filepath.Join(dir, store.BackupDir, "before-restore-*", store.DatabaseFile))
						require.NoError(t, err)
						require.Len(t, files, 1)
						raw, err := os.ReadFile(files[0])
						require.NoError(t, err)
						assert.Equal(t, "unreadable sqlite database", string(raw))
					}
				})
			}
		})
	}
}

func TestStorageRestoreRejectsInvalidSourceWithoutChangingCurrent(t *testing.T) {
	for _, damage := range []string{"corruption", "schema", "newer", "foreign-key", "trigger"} {
		t.Run(damage, func(t *testing.T) {
			dir := t.TempDir()
			current := storageStore(t, dir)
			storageServer(t, current, "current", "current")
			require.NoError(t, current.Close())
			sourceDir := t.TempDir()
			s := storageStore(t, sourceDir)
			require.NoError(t, s.Close())
			source := filepath.Join(sourceDir, store.DatabaseFile)
			if damage == "corruption" {
				require.NoError(t, os.WriteFile(source, []byte("not sqlite; obviously-fake-private-key"), 0o600))
			} else {
				c := storageSQL(t, source)
				switch damage {
				case "schema":
					storageExec(t, c, "DROP TABLE ui_sessions")
				case "newer":
					storageExec(t, c, "INSERT INTO goose_db_version(version_id, is_applied) VALUES (999, 1)")
				case "foreign-key":
					storageExec(t, c, "PRAGMA foreign_keys=OFF")
					storageExec(t, c, `INSERT INTO runners (name, scale_set, server_id, phase, vcpus, memory_mib, disk_gib, created_at)
						VALUES ('orphan', 'linux', 'missing', 'idle', 1, 1024, 10, 1)`)
				case "trigger":
					storageExec(t, c, `CREATE TRIGGER sqlitexrestore AFTER DELETE ON join_tokens
						BEGIN INSERT INTO ca VALUES (1, 'fake', 'obviously-fake-private-key', 1); END`)
				}

				require.NoError(t, c.Close())
			}
			before, err := os.ReadFile(filepath.Join(dir, store.DatabaseFile))
			require.NoError(t, err)
			_, stderr, err := storageCommand(t, "restore", "--state-dir", dir, "--keep-servers", source)
			require.Error(t, err)
			assert.NotContains(t, err.Error()+stderr, "obviously-fake-private-key")
			after, err := os.ReadFile(filepath.Join(dir, store.DatabaseFile))
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

func TestStorageRestoreOlderSchema(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, store.DatabaseFile)
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	c := storageSQL(t, path)
	p, err := goose.NewProvider(goose.DialectSQLite3, c, migrations.FS, goose.WithDisableGlobalRegistry(true))
	require.NoError(t, err)
	_, err = p.UpTo(context.Background(), 1)
	require.NoError(t, err)
	require.NoError(t, c.Close())
	target := t.TempDir()
	_, _, err = storageCommand(t, "restore", "--state-dir", target, "--keep-servers", path)
	require.NoError(t, err)
	out, _, err := storageCommand(t, "migrate", "status", "--state-dir", target)
	require.NoError(t, err)
	assert.Contains(t, out, "pending", "restore does not silently migrate an older backup")
	s := storageStore(t, target)
	status, err := s.Status(context.Background())
	require.NoError(t, err)
	for _, m := range status {
		assert.True(t, m.Applied, "normal startup applies remaining migrations")
	}
}

func TestStorageRestoreAcknowledgementFlags(t *testing.T) {
	dir := t.TempDir()
	s := storageStore(t, dir)
	storageServer(t, s, "delete", "delete")
	storageServer(t, s, "keep", "keep")
	path := filepath.Join(t.TempDir(), "backup.db")
	require.NoError(t, s.Backup(context.Background(), path))
	require.NoError(t, s.Close())

	_, _, err := storageCommand(t, "restore", "--state-dir", dir, "--keep-servers", "--delete-server", "delete", path)
	require.ErrorContains(t, err, "cannot be combined")
	_, _, err = storageCommand(t, "restore", "--state-dir", dir, "--delete-server", "typo", path)
	require.ErrorContains(t, err, `server "typo" is not in the backup`)
	_, _, err = storageCommand(t, "restore", "--state-dir", dir, "--delete-server", "delete", path)
	require.NoError(t, err)
	restored := storageStore(t, dir)
	servers, err := restored.Read.ListServers(context.Background())
	require.NoError(t, err)
	require.Len(t, servers, 1)
	assert.Equal(t, "keep", servers[0].Name)
}

func TestStorageStatusNewerDatabase(t *testing.T) {
	dir := t.TempDir()
	s := storageStore(t, dir)
	require.NoError(t, s.Close())
	c := storageSQL(t, filepath.Join(dir, store.DatabaseFile))
	storageExec(t, c, "INSERT INTO goose_db_version(version_id, is_applied) VALUES (999, 1)")
	require.NoError(t, c.Close())
	out, _, err := storageCommand(t, "migrate", "status", "--state-dir", dir)
	require.NoError(t, err)
	assert.Contains(t, out, "999")
	assert.Contains(t, out, "(not in this build)")
}

func TestStorageRestorePreservesUncheckpointedCurrent(t *testing.T) {
	liveDir := t.TempDir()
	s := storageStore(t, liveDir)
	backup := filepath.Join(t.TempDir(), "backup.db")
	require.NoError(t, s.Backup(context.Background(), backup))
	c := storageSQL(t, filepath.Join(liveDir, store.DatabaseFile))
	storageExec(t, c, "INSERT INTO events VALUES ('uncheckpointed', 2, 'info', 'test', '', '', 'preserve WAL history')")
	dir := t.TempDir()
	// Copy a quiet, open database to reproduce files left by a crash, without
	// releasing its live connections and thereby checkpointing them first.
	for _, name := range []string{store.DatabaseFile, store.DatabaseFile + "-wal", store.DatabaseFile + "-shm"} {
		data, err := os.ReadFile(filepath.Join(liveDir, name))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0o600))
	}
	_, _, err := storageCommand(t, "restore", "--state-dir", dir, backup)
	require.NoError(t, err)
	preserved, err := filepath.Glob(filepath.Join(dir, store.BackupDir, "before-restore-*", store.DatabaseFile))
	require.NoError(t, err)
	require.Len(t, preserved, 1)
	old := storageSQL(t, preserved[0])
	assert.Equal(t, 1, storageCount(t, old, "events"), "preserve history that existed only in the current WAL")
	restored := storageSQL(t, filepath.Join(dir, store.DatabaseFile))
	assert.Zero(t, storageCount(t, restored, "events"), "the old WAL must not be replayed over the replacement")
}
