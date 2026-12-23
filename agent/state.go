// What survives a restart of the agent: the undelivered queue, and the marker
// the health check reads.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	stateFile = "queue.json"
	// maxSavedBytes bounds the snapshots written to disk; the newest are kept.
	maxSavedBytes = 16 << 20
	// maxStateBytes is the most that is read back; a bigger file is not ours.
	maxStateBytes = 64 << 20
	// maxResult matches what the server keeps of an action's output.
	maxResult = 64 << 10
	// healthWindow is how old the newest delivery may be.
	healthWindow = 3 * time.Minute
)

// stateDirectory is where the agent may keep files, "" for nowhere.
//
// note: systemd separates several state directories by ':'; the first is used.
func stateDirectory() string {
	if dir := os.Getenv("RAYMON_STATE"); dir != "" {
		return dir
	}
	dir, _, _ := strings.Cut(os.Getenv("STATE_DIRECTORY"), ":")
	return dir
}

// healthPath is the marker whose modification time is the newest delivery.
//
// note: without a state directory it lives in the temporary directory.
// why: the health check is another process and must find it either way.
func healthPath() string {
	if dir := stateDirectory(); dir != "" {
		return filepath.Join(dir, "health")
	}
	return filepath.Join(os.TempDir(), "raymontool-agent.health")
}

// healthy reports why the agent is not healthy at now, nil if it is.
//
// note: the marker is also written at start, which gives a new agent the same
// window.
func healthy(now time.Time) error {
	info, err := os.Stat(healthPath())
	if err != nil {
		// note: %w keeps the cause inspectable.
		return fmt.Errorf("no report recorded: %w", err)
	}
	if age := now.Sub(info.ModTime()); age > healthWindow {
		return fmt.Errorf("no report delivered for %s", age.Round(time.Second))
	}
	return nil
}

// writeAtomic replaces path with data, readable by the agent's user only.
// durable also syncs the file and its directory.
//
// note: CreateTemp makes a new 0600 file and Rename replaces a link instead of
// following it.
// why: a reader never sees half a file, and nothing planted at path is written
// through.
func writeAtomic(path string, data []byte, durable bool) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	// note: the only defer; after a successful rename there is nothing to remove.
	defer func() {
		if err != nil {
			_ = os.Remove(f.Name())
		}
	}()
	_, err = f.Write(data)
	if err == nil && durable {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return fmt.Errorf("replace: %w", err)
	}
	if !durable {
		return nil
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// queueState is the content of the state file.
type queueState struct {
	Snapshots []snapshot     `json:"snapshots,omitempty"`
	Results   []actionResult `json:"results,omitempty"`
}

// readState reads at most maxStateBytes of the state file in dir.
func readState(dir string) (queueState, error) {
	var state queueState
	// note: does not follow a link out of dir.
	f, err := os.OpenInRoot(dir, stateFile)
	if err != nil {
		return state, fmt.Errorf("open: %w", err)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxStateBytes+1))
	if err := errors.Join(err, f.Close()); err != nil {
		return state, fmt.Errorf("read: %w", err)
	}
	if len(raw) > maxStateBytes {
		return state, errors.New("file is too large")
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return queueState{}, fmt.Errorf("decode: %w", err)
	}
	return state, nil
}

// writeState stores state at path; an empty state removes the file.
func writeState(path string, state queueState) error {
	if len(state.Snapshots) == 0 && len(state.Results) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove: %w", err)
		}
		return nil
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	return writeAtomic(path, raw, true)
}

// restore loads what an earlier run could not deliver and keeps the queue in
// dir from now on. It must be called before loop starts.
//
// note: the IDs of restored results count as accepted.
// why: the server offers an action until it has the result; running it again
// would repeat it.
func (c *collector) restore(dir string) {
	c.stateDir = dir
	path := filepath.Join(dir, stateFile)
	// note: leftovers of a write the agent did not survive.
	if left, err := filepath.Glob(path + ".*.tmp"); err == nil {
		for _, name := range left {
			if err := os.Remove(name); err != nil {
				c.log.Warn("remove unfinished state file", "err", err)
			}
		}
	}
	state, err := readState(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onDisk = true
	if err != nil {
		c.log.Warn("ignoring unreadable state file", "path", path, "err", err)
		return
	}
	c.snapshots = state.Snapshots[max(0, len(state.Snapshots)-maxQueued):]
	c.results = state.Results[max(0, len(state.Results)-maxQueued):]
	for _, r := range c.results {
		c.accepted[r.ActionID] = true
	}
}

// save writes the queue if it changed since the last write. It does nothing
// without a collector or a state directory.
//
// note: saveMu is held over taking the copy and writing it; mu only for the copy.
// why: the report loop and the collector both save, and an older copy must not
// replace a newer one; a slow disk must not block the queue.
func (c *collector) save() {
	if c == nil || c.stateDir == "" {
		return
	}
	c.saveMu.Lock()
	// note: released after the deferred unlock of mu below (LIFO).
	defer c.saveMu.Unlock()
	c.mu.Lock()
	if !c.dirty {
		c.mu.Unlock()
		return
	}
	c.dirty = false
	state := queueState{Results: slices.Clone(c.results)}
	// note: the running action is stored as a result already.
	// why: if the agent dies now it must not run the action a second time.
	if c.running != nil {
		state.Results = append(state.Results, *c.running)
	}
	size, first := 0, len(c.snapshots)
	for first > 0 && size+len(c.snapshots[first-1].Smartctl) <= maxSavedBytes {
		first--
		size += len(c.snapshots[first].Smartctl)
	}
	state.Snapshots = slices.Clone(c.snapshots[first:])
	c.mu.Unlock()

	err := writeState(filepath.Join(c.stateDir, stateFile), state)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.dirty = true // note: tried again at the next save.
		c.log.Warn("save undelivered data", "err", err)
		return
	}
	c.onDisk = len(state.Snapshots) > 0 || len(state.Results) > 0
}

// settle brings an existing state file up to date after a delivery.
//
// why: what was delivered would otherwise be sent again after a crash.
func (c *collector) settle() {
	if c == nil {
		return
	}
	c.mu.Lock()
	onDisk := c.onDisk
	c.mu.Unlock()
	if onDisk {
		c.save()
	}
}
