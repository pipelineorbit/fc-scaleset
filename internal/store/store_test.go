package store

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pipelineorbit/fc-scaleset/internal/store/db"
	"github.com/pipelineorbit/fc-scaleset/internal/store/migrations"
)

func open(t *testing.T, dir string, opts Options) *Store {
	t.Helper()
	s, err := Open(context.Background(), dir, opts)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	return s
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Mode().Perm()
}

func TestOpenRestrictsFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	s := open(t, dir, Options{})
	_, err := s.writer.Exec("UPDATE counters SET value = value WHERE name = 'revision'")
	require.NoError(t, err)

	assert.Equal(t, os.FileMode(0o700), mode(t, dir), "the state directory holds the CA key")
	files := []string{DatabaseFile, DatabaseFile + "-wal", DatabaseFile + "-shm", LockFile}
	for _, name := range files {
		assert.Equal(t, os.FileMode(0o600), mode(t, filepath.Join(dir, name)), name)
	}

	// Reopening restricts files left with a wider mode, as after a restore.
	require.NoError(t, s.Close())
	for _, name := range files {
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); err != nil {
			require.NoError(t, os.WriteFile(path, nil, 0o644))
		}
		require.NoError(t, os.Chmod(path, 0o644))
	}
	open(t, dir, Options{})
	for _, name := range files {
		assert.Equal(t, os.FileMode(0o600), mode(t, filepath.Join(dir, name)), name)
	}
}

func TestOpenRequiresAbsolutePath(t *testing.T) {
	_, err := Open(context.Background(), "relative/state", Options{})
	require.ErrorContains(t, err, "absolute path")
}

func TestOneControllerPerDatabase(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir, Options{})

	_, err := Open(context.Background(), dir, Options{})
	require.ErrorIs(t, err, ErrLocked)

	require.NoError(t, s.Close())
	open(t, dir, Options{})
}

func TestPragmas(t *testing.T) {
	s := open(t, t.TempDir(), Options{})
	for pragma, want := range map[string]string{
		"journal_mode": "wal",
		"synchronous":  "2", // FULL
		"foreign_keys": "1",
		"busy_timeout": "5000",
	} {
		var got string
		require.NoError(t, s.writer.QueryRow("PRAGMA "+pragma).Scan(&got))
		assert.Equal(t, want, got, pragma)
	}
}

func TestRevisionsAreUniqueAndCommitInOrder(t *testing.T) {
	s := open(t, t.TempDir(), Options{})
	ctx := context.Background()

	const n = 50
	var (
		mu   sync.Mutex
		seen []int64
		wg   sync.WaitGroup
	)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, s.Tx(ctx, func(q *db.Queries) error {
				rev, err := q.NextRevision(ctx)
				if err != nil {
					return err
				}
				// Each transaction holds the write lock to its end, so the
				// revisions it takes commit in order.
				mu.Lock()
				seen = append(seen, rev)
				mu.Unlock()
				return nil
			}))
		}()
	}
	wg.Wait()

	require.Len(t, seen, n)
	for i, rev := range seen {
		assert.Equal(t, int64(i+1), rev, "revisions commit in the order they're taken")
	}
	current, err := s.Read.CurrentRevision(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(n), current)
}

func TestTxRollsBackOnError(t *testing.T) {
	s := open(t, t.TempDir(), Options{})
	ctx := context.Background()
	boom := errors.New("boom")

	err := s.Tx(ctx, func(q *db.Queries) error {
		if _, err := q.NextRevision(ctx); err != nil {
			return err
		}
		return boom
	})
	require.ErrorIs(t, err, boom)

	current, err := s.Read.CurrentRevision(ctx)
	require.NoError(t, err)
	assert.Zero(t, current)
}

func TestTxReleasesTheWriterAfterAPanic(t *testing.T) {
	s := open(t, t.TempDir(), Options{})
	ctx := context.Background()

	func() {
		defer func() { assert.Equal(t, "boom", recover()) }()
		_ = s.Tx(ctx, func(q *db.Queries) error {
			if _, err := q.NextRevision(ctx); err != nil {
				return err
			}
			panic("boom")
		})
	}()

	// With the transaction still open, this would wait forever for the only
	// writer connection.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	require.NoError(t, s.Tx(ctx, func(q *db.Queries) error {
		rev, err := q.NextRevision(ctx)
		assert.Equal(t, int64(1), rev, "the panicking transaction was rolled back")
		return err
	}))
}

func TestReadersCantWrite(t *testing.T) {
	s := open(t, t.TempDir(), Options{})
	_, err := s.reader.Exec("UPDATE counters SET value = 7 WHERE name = 'revision'")
	require.Error(t, err)
}

func TestCAIsMadeOnce(t *testing.T) {
	s := open(t, t.TempDir(), Options{})
	ctx := context.Background()

	_, err := s.Read.GetCA(ctx)
	require.ErrorIs(t, err, sql.ErrNoRows)

	insert := func() error {
		return s.Tx(ctx, func(q *db.Queries) error {
			return q.InsertCA(ctx, db.InsertCAParams{Certificate: "cert", PrivateKey: "key", CreatedAt: s.Now()})
		})
	}
	require.NoError(t, insert())
	require.Error(t, insert(), "a second CA would orphan every agent")

	ca, err := s.Read.GetCA(ctx)
	require.NoError(t, err)
	assert.Equal(t, "cert", ca.Certificate)
}

func TestRefusesNewerDatabase(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir, Options{})
	_, err := s.writer.Exec("INSERT INTO goose_db_version (version_id, is_applied) VALUES (999, 1)")
	require.NoError(t, err)
	require.NoError(t, s.Close())

	_, err = Open(context.Background(), dir, Options{})
	require.ErrorIs(t, err, ErrNewerDatabase)
}

func TestBacksUpBeforeMigrating(t *testing.T) {
	dir := t.TempDir()
	now := func() time.Time { return time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC) }
	// Every real migration, then test ones after them.
	v1 := fstest.MapFS{}
	real, err := fs.Glob(migrations.FS, "*.sql")
	require.NoError(t, err)
	for _, name := range real {
		data, err := fs.ReadFile(migrations.FS, name)
		require.NoError(t, err)
		v1[name] = &fstest.MapFile{Data: data}
	}
	v1["90001_a.sql"] = &fstest.MapFile{Data: []byte("-- +goose Up\nCREATE TABLE a (x INTEGER);\nINSERT INTO a VALUES (1);\n")}
	s := open(t, dir, Options{Now: now, migrations: v1})
	require.NoError(t, s.Close())
	_, err = os.Stat(filepath.Join(dir, BackupDir))
	require.ErrorIs(t, err, os.ErrNotExist, "a new database has nothing to back up")

	v2 := maps.Clone(v1)
	v2["90002_b.sql"] = &fstest.MapFile{Data: []byte("-- +goose Up\nCREATE TABLE b (y INTEGER);\n")}
	s = open(t, dir, Options{Now: now, migrations: v2})

	backup := filepath.Join(dir, BackupDir, "before-migration-90001-20261208T100000Z.db")
	assert.Equal(t, os.FileMode(0o600), mode(t, backup))
	b, err := sql.Open("sqlite", dsn(backup, reader))
	require.NoError(t, err)
	defer b.Close()
	var x int
	require.NoError(t, b.QueryRow("SELECT x FROM a").Scan(&x))
	assert.Equal(t, 1, x)
	require.Error(t, b.QueryRow("SELECT y FROM b").Scan(&x), "the backup is from before the migration")

	status, err := s.Status(context.Background())
	require.NoError(t, err)
	require.Len(t, status, len(real)+2)
	for _, m := range status {
		assert.True(t, m.Applied, m.Name)
	}
	assert.Equal(t, "90002_b.sql", status[len(status)-1].Name)
}

func TestBackup(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir, Options{})
	ctx := context.Background()
	require.NoError(t, s.Tx(ctx, func(q *db.Queries) error {
		_, err := q.NextRevision(ctx)
		return err
	}))

	// A quote in the path must neither break nor inject into the SQL.
	out := filepath.Join(t.TempDir(), "controller's backups")
	require.NoError(t, os.Mkdir(out, 0o700))
	for name, backup := range map[string]func(string) error{
		"from the store": func(path string) error { return s.Backup(ctx, path) },
		// controller backup, run next to a controller that holds the lock
		"from the file": func(path string) error { return BackupFile(ctx, dir, path) },
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(out, name+".db")
			require.NoError(t, backup(path))
			assert.Equal(t, os.FileMode(0o600), mode(t, path))
			require.ErrorContains(t, backup(path), "already exists")

			c, err := sql.Open("sqlite", dsn(path, reader))
			require.NoError(t, err)
			defer c.Close()
			var rev int64
			require.NoError(t, c.QueryRow("SELECT value FROM counters WHERE name = 'revision'").Scan(&rev))
			assert.Equal(t, int64(1), rev)

			entries, err := os.ReadDir(out)
			require.NoError(t, err)
			for _, e := range entries {
				assert.NotContains(t, e.Name(), ".backup-", "no temporary directory left behind")
			}
		})
	}
}

func TestCloseWaitsForTransactions(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir, Options{})
	ctx := context.Background()
	inTx, release := make(chan struct{}), make(chan struct{})
	txDone := make(chan error, 1)
	go func() {
		txDone <- s.Tx(ctx, func(q *db.Queries) error {
			close(inTx)
			<-release
			_, err := q.NextRevision(ctx)
			return err
		})
	}()
	<-inTx
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()

	// While the transaction runs, the lock stays held.
	time.Sleep(50 * time.Millisecond)
	_, err := lockDir(dir)
	require.ErrorIs(t, err, ErrLocked)
	select {
	case <-closed:
		t.Fatal("Close returned while a transaction was in progress")
	default:
	}

	close(release)
	require.NoError(t, <-txDone, "the transaction commits")
	require.NoError(t, <-closed)
	assert.ErrorIs(t, s.Tx(ctx, func(*db.Queries) error { return nil }), ErrClosed)
	assert.NoError(t, s.Close(), "closing twice is harmless")
	lock, err := lockDir(dir)
	require.NoError(t, err)
	lock.Close()
}

func TestJobsGetSeenAtFromGitHubsTimes(t *testing.T) {
	dir := t.TempDir()
	initial, err := fs.ReadFile(migrations.FS, "00001_initial.sql")
	require.NoError(t, err)
	// A database from before 00002, made without the store, whose queries
	// need the new column.
	old, err := sql.Open("sqlite", dsn(filepath.Join(dir, DatabaseFile), writer))
	require.NoError(t, err)
	p, err := goose.NewProvider(goose.DialectSQLite3, old, fstest.MapFS{"00001_initial.sql": {Data: initial}}, goose.WithDisableGlobalRegistry(true))
	require.NoError(t, err)
	_, err = p.Up(context.Background())
	require.NoError(t, err)
	_, err = old.Exec(`INSERT INTO jobs (scale_set, runner_request_id, queued_at, finished_at) VALUES
		('linux', 1, 1000, 5000), ('linux', 2, NULL, 7000)`)
	require.NoError(t, err)
	require.NoError(t, old.Close())

	s := open(t, dir, Options{})
	rows, err := s.writer.Query("SELECT runner_request_id, seen_at FROM jobs ORDER BY runner_request_id")
	require.NoError(t, err)
	defer rows.Close()
	got := map[int64]int64{}
	for rows.Next() {
		var id, seen int64
		require.NoError(t, rows.Scan(&id, &seen))
		got[id] = seen
	}
	assert.Equal(t, map[int64]int64{1: 1000, 2: 7000}, got)
}

func TestRestoreRefusesAnotherUsersStateDirectory(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir, Options{})
	backup := filepath.Join(t.TempDir(), "backup.db")
	require.NoError(t, s.Backup(context.Background(), backup))
	require.NoError(t, s.Close())
	before, err := os.ReadFile(filepath.Join(dir, DatabaseFile))
	require.NoError(t, err)

	restoreEUID = func() int { return os.Geteuid() + 1 }
	t.Cleanup(func() { restoreEUID = os.Geteuid })
	err = RestoreFile(context.Background(), dir, backup, RestoreOptions{KeepServers: true})
	require.ErrorContains(t, err, "run restore as the state directory's owner")
	after, err := os.ReadFile(filepath.Join(dir, DatabaseFile))
	require.NoError(t, err)
	assert.Equal(t, before, after)
	_, err = os.Stat(filepath.Join(dir, BackupDir))
	assert.ErrorIs(t, err, fs.ErrNotExist, "nothing is staged or preserved")
}
