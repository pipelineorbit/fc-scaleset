package agent

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
)

// Files in the state directory.
const (
	// lockFileName is the same lock the single service takes, so neither can
	// share a state directory with the other.
	lockFileName     = "lock"
	agentDirName     = "agent"
	identityFileName = "identity.json"
	runFileName      = "run"
)

// Identity is the server's identity, in <stateDir>/agent/identity.json. The
// file holds the server's token, so only root can read it.
type Identity struct {
	// ServerToken is the agent's bearer token. The controller only has its
	// hash.
	ServerToken string `json:"serverToken"`
	// JoinTokenID is the join token the server token was sent with. A join
	// is only retried with the same pair.
	JoinTokenID string `json:"joinTokenID"`
	// ServerID is empty until the controller has answered a join.
	ServerID string            `json:"serverID,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
	// CA is the controller's CA certificate (DER) from the join token, which
	// the agent trusts from then on, or nil to trust caFile or the system's
	// roots.
	CA []byte `json:"ca,omitempty"`
}

// Joined reports whether the controller has answered the join.
func (id *Identity) Joined() bool { return id.ServerID != "" }

// lockStateDir creates the state directory and takes its lock, held until
// the file is closed, so two agents can't share it.
func lockStateDir(stateDir string) (*os.File, error) {
	if err := mkdirAllSynced(stateDir, 0o755); err != nil {
		return nil, fmt.Errorf("failed to create the state directory: %w", err)
	}
	path := filepath.Join(stateDir, lockFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("failed to open %s: %w", path, err)
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, fmt.Errorf("failed to restrict %s: %w", path, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another agent or fc-scaleset service is using %s", stateDir)
		}
		return nil, fmt.Errorf("failed to lock %s: %w", path, err)
	}
	return f, nil
}

// agentDir is <stateDir>/agent, which only root can enter.
func agentDir(stateDir string) (string, error) {
	dir := filepath.Join(stateDir, agentDirName)
	if err := mkdirAllSynced(dir, 0o700); err != nil {
		return "", fmt.Errorf("failed to create %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", fmt.Errorf("failed to restrict %s: %w", dir, err)
	}
	return dir, nil
}

// loadIdentity reads the identity, or returns nil if there's none yet.
func loadIdentity(dir string) (*Identity, error) {
	path := filepath.Join(dir, identityFileName)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the server's identity: %w", err)
	}
	var id Identity
	if err := json.Unmarshal(raw, &id); err != nil || id.ServerToken == "" || id.JoinTokenID == "" {
		return nil, fmt.Errorf("%s is damaged: delete it, and the server on the controller, and join again", path)
	}
	return &id, nil
}

func saveIdentity(dir string, id *Identity) error {
	raw, err := json.Marshal(id)
	if err != nil {
		return err
	}
	if err := writeFileSynced(filepath.Join(dir, identityFileName), raw); err != nil {
		return fmt.Errorf("failed to save the server's identity: %w", err)
	}
	return nil
}

// nextRun adds one to the saved run number, saves it on disk before it's
// used, and picks a random run ID.
func nextRun(dir string) (agentapi.Run, error) {
	path := filepath.Join(dir, runFileName)
	var n int64
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return agentapi.Run{}, fmt.Errorf("failed to read the run number: %w", err)
	default:
		n, err = strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil || n < 0 {
			return agentapi.Run{}, fmt.Errorf("%s is damaged: it must hold the last run number", path)
		}
	}
	n++
	if err := writeFileSynced(path, []byte(strconv.FormatInt(n, 10)+"\n")); err != nil {
		return agentapi.Run{}, fmt.Errorf("failed to save the run number: %w", err)
	}
	id := make([]byte, 4)
	rand.Read(id)
	return agentapi.Run{Number: n, ID: hex.EncodeToString(id)}, nil
}

// writeFileSynced replaces path with data, mode 0600, and makes sure both the
// file and its directory entry are on disk before it returns.
func writeFileSynced(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(dir)
}

// mkdirAllSynced is os.MkdirAll that also syncs the parent of every
// directory it creates, so the new entries survive a power loss: the
// identity saved in them must, once the controller has its token's hash.
func mkdirAllSynced(path string, mode os.FileMode) error {
	path = filepath.Clean(path)
	if info, err := os.Stat(path); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("%s isn't a directory", path)
		}
		return nil
	}
	if parent := filepath.Dir(path); parent != path {
		if err := mkdirAllSynced(parent, 0o755); err != nil {
			return err
		}
	}
	if err := os.Mkdir(path, mode); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return err
	}
	// The mode asked for, whatever the umask: fcs-image has to reach the
	// images under the state directory.
	if err := os.Chmod(path, mode); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// runDir holds the host-wide locks the agent and the single service share.
var runDir = "/run/fc-scaleset"

// lockHost takes the locks that make the agent the only user of the
// guests' network on this server: one agent per server, since there's one
// inet fc_scaleset table, and the tap prefix's lock that the single service
// takes too. It fails if another fc-scaleset service holds any tap lock.
func lockHost(prefix string) (io.Closer, error) {
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return nil, err
	}
	agent, err := flockFile(filepath.Join(runDir, "agent.lock"))
	if err != nil {
		return nil, errors.New("another agent is running on this server: there's one per server")
	}
	taps, err := flockFile(filepath.Join(runDir, "tap-"+prefix+".lock"))
	if err != nil {
		agent.Close()
		return nil, fmt.Errorf("another fc-scaleset service uses the tap prefix %q", prefix)
	}
	if err := otherTapUsers(prefix); err != nil {
		taps.Close()
		agent.Close()
		return nil, err
	}
	return closers{taps, agent}, nil
}

// otherTapUsers fails if another process holds a tap lock other than
// prefix's: a single service, whose rules share the agent's table.
func otherTapUsers(prefix string) error {
	locks, _ := filepath.Glob(filepath.Join(runDir, "tap-*.lock"))
	for _, path := range locks {
		if path == filepath.Join(runDir, "tap-"+prefix+".lock") {
			continue
		}
		f, err := flockFile(path)
		if err != nil {
			other := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "tap-"), ".lock")
			return fmt.Errorf("an fc-scaleset service with the tap prefix %q runs on this server, and its network rules share the agent's table: stop it", other)
		}
		f.Close()
	}
	return nil
}

type closers []io.Closer

func (c closers) Close() error {
	var errs []error
	for _, x := range c {
		errs = append(errs, x.Close())
	}
	return errors.Join(errs...)
}

// flockFile takes an exclusive lock on path, held until the file is closed.
func flockFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
