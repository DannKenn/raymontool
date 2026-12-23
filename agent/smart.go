// SMART collection and the queued smartctl actions of this machine's disks.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// note: a variable only so tests can point it at a directory of their own;
// nothing writes it at run time.
// why: they must run without mount namespaces, which CI containers forbid.
var byIDDir = "/dev/disk/by-id"

const (
	smartInterval = time.Hour
	smartTimeout  = 60 * time.Second
	// maxQueued bounds what is kept while the server is unreachable; the oldest go first.
	maxQueued = 256
)

// The server only names a device type, a standby policy or an action; the
// command line is built from these lists.
//
// why: they end up in a command run with raw disk access.
var (
	validDevices = []string{"auto", "ata", "scsi", "sat", "sat,12", "sat,16", "usbcypress", "usbjmicron", "usbsunplus", "usbinitio", "usbprolific", "marvell"}
	validNocheck = []string{"never", "sleep", "standby", "idle"}
	actionFlags  = map[string][]string{
		"test_short":      {"-t", "short"},
		"test_long":       {"-t", "long"},
		"test_conveyance": {"-t", "conveyance"},
		"test_abort":      {"-X"},
		"smart_on":        {"-s", "on"},
		"smart_off":       {"-s", "off"},
		"saveauto_on":     {"-S", "on"},
		"saveauto_off":    {"-S", "off"},
		"offlineauto_on":  {"-o", "on"},
		"offlineauto_off": {"-o", "off"},
	}
)

var (
	partSuffix = regexp.MustCompile(`-part\d+$`)
	wholeDisk  = regexp.MustCompile(`^(sd[a-z]+|hd[a-z]+|vd[a-z]+|xvd[a-z]+|nvme\d+n\d+|mmcblk\d+)$`)
	controller = regexp.MustCompile(`^nvme\d+`)
)

// runner executes smartctl and returns its combined stdout.
type runner func(ctx context.Context, args ...string) ([]byte, error)

// smartctl returns a runner for the binary at path.
//
// note: an exec.Cmd with an explicit argv, no shell; cancelling the context
// kills the process and WaitDelay releases the pipes.
// why: smartctl's exit status is a bit mask that is non-zero for perfectly
// usable output, so stdout is returned even when the error is non-nil.
func smartctl(path string) runner {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, smartTimeout)
		// note: cancels only this run's timer and watcher.
		defer cancel()
		var out bytes.Buffer
		cmd := &exec.Cmd{Path: path, Args: append([]string{path}, args...), Stdout: &out, WaitDelay: 5 * time.Second}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("start smartctl: %w", err)
		}
		stop := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
		defer stop() // runs before cancel (LIFO), so a finished run kills nothing
		if err := cmd.Wait(); err != nil {
			// note: %w keeps the exit status inspectable.
			return out.Bytes(), fmt.Errorf("smartctl: %w", err)
		}
		return out.Bytes(), nil
	}
}

type disk struct{ path, device string }

// diskKey collapses an NVMe controller and its namespaces: --scan names the former, by-id the latter.
func diskKey(target string) string {
	name := filepath.Base(target)
	if m := controller.FindString(name); m != "" {
		return m
	}
	return name
}

// enumerate lists whole disks by their stable by-id names, then whatever only
// `smartctl --scan` sees (disks behind RAID/SAS controllers). The IDs match
// what raymontool's own collector uses. complete is false when the scan gave no
// usable answer, so a scan-only disk may be missing from the list.
func (c *collector) enumerate(ctx context.Context) (disks map[string]disk, complete bool) {
	disks = map[string]disk{}
	seen := map[string]bool{}
	links, err := os.ReadDir(byIDDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		c.log.Warn("list disks", "err", err)
	}
	for _, entry := range links {
		if partSuffix.MatchString(entry.Name()) {
			continue
		}
		link := filepath.Join(byIDDir, entry.Name())
		target, err := filepath.EvalSymlinks(link)
		if err != nil || !wholeDisk.MatchString(filepath.Base(target)) || seen[diskKey(target)] {
			continue
		}
		seen[diskKey(target)] = true
		disks[entry.Name()] = disk{path: link}
	}

	// note: the scan is best effort; its exit status is a bit mask like any
	// other, so only output that cannot be used is a failure.
	raw, runErr := c.run(ctx, "--scan", "-j")
	var scan struct {
		Devices []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(raw, &scan); err != nil {
		// note: errors.Join keeps the start or exit error next to the parse error.
		if ctx.Err() == nil && c.logged.first("scan") {
			c.log.Warn("scan disks", "err", errors.Join(runErr, err))
		}
		return disks, false
	}
	c.logged.clear("scan")
	for _, d := range scan.Devices {
		target, err := filepath.EvalSymlinks(d.Name)
		if err != nil {
			target = d.Name
		}
		if d.Name == "" || seen[diskKey(target)] {
			continue
		}
		id := "scan-" + strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
				return r
			}
			return '-'
		}, d.Name+"-"+d.Type)
		disks[id] = disk{path: d.Name, device: d.Type}
	}
	return disks, true
}

// collector owns the smartctl runs and what still has to reach the server.
type collector struct {
	run      runner
	log      *slog.Logger
	stateDir string // "" keeps nothing on disk; set by restore before loop starts

	// note: actions is buffered so the report loop never blocks on a running
	// smartctl; an action that does not fit stays queued on the server and is
	// offered again with the next response.
	actions chan action
	// note: refresh asks loop to read every disk now; sent by the report loop,
	// received by loop, never closed. Buffer 1 and a non-blocking send.
	// why: one pending request is as good as several.
	refresh chan struct{}

	logged logGate // failures already reported

	// note: saveMu serializes writes of the state file; taken before mu.
	saveMu sync.Mutex

	// note: mu protects everything below; held only for field access.
	mu        sync.Mutex
	device    string
	nocheck   string
	snapshots []snapshot
	results   []actionResult
	accepted  map[int64]bool // action IDs already queued or run
	running   *actionResult  // what to report if the agent dies during an action
	disks     map[string]disk
	tests     map[string]selfTest // by disk ID
	dirty     bool                // the queue changed since it was last saved
	onDisk    bool                // a state file exists
}

func newCollector(run runner, log *slog.Logger) *collector {
	return &collector{
		run: run, log: log, actions: make(chan action, 32), refresh: make(chan struct{}, 1),
		device: "auto", nocheck: "standby", accepted: map[int64]bool{}, tests: map[string]selfTest{},
	}
}

// accept takes over the server's settings and new actions.
func (c *collector) accept(r response) {
	c.checkSetting("smartctl_device", r.SmartctlDevice, validDevices)
	c.checkSetting("smartctl_nocheck", r.SmartctlNocheck, validNocheck)
	c.mu.Lock()
	defer c.mu.Unlock()
	if slices.Contains(validDevices, r.SmartctlDevice) {
		c.device = r.SmartctlDevice
	}
	if slices.Contains(validNocheck, r.SmartctlNocheck) {
		c.nocheck = r.SmartctlNocheck
	}
	if r.Refresh {
		select {
		case c.refresh <- struct{}{}:
		default:
		}
	}
	for _, a := range r.Actions {
		if c.accepted[a.ID] {
			continue
		}
		select {
		case c.actions <- a:
			c.accepted[a.ID] = true
		default:
		}
	}
}

// checkSetting reports a setting of the server this agent ignores, once until a
// usable one arrives. An empty value means none was sent.
func (c *collector) checkSetting(key, value string, valid []string) {
	if value == "" || slices.Contains(valid, value) {
		c.logged.clear(key)
	} else if c.logged.first(key) {
		c.log.Warn("server sent invalid setting", "key", key, "value", value[:min(len(value), 64)])
	}
}

// Keys of the queue-full warnings, cleared by the next delivery.
const (
	snapshotQueue = "snapshots"
	resultQueue   = "action results"
)

// queueFull reports that the oldest entry of a queue was dropped, once per outage.
func (c *collector) queueFull(kind string) {
	if c.logged.first(kind) {
		c.log.Warn("queue full, dropping oldest", "kind", kind, "limit", maxQueued)
	}
}

// pending returns what to send next, at most maxBytes of snapshots.
func (c *collector) pending(maxBytes int) ([]snapshot, []actionResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n, size := 0, 0
	for n < len(c.snapshots) && n < 64 && (n == 0 || size+len(c.snapshots[n].Smartctl) <= maxBytes) {
		size += len(c.snapshots[n].Smartctl)
		n++
	}
	return slices.Clone(c.snapshots[:n]), slices.Clone(c.results)
}

// delivered drops what the server has accepted.
//
// note: matched by value, not by position.
// why: the queue may have dropped old entries while the request was in flight.
func (c *collector) delivered(snapshots []snapshot, results []actionResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	before := len(c.snapshots) + len(c.results)
	c.snapshots = slices.DeleteFunc(c.snapshots, func(s snapshot) bool {
		return slices.ContainsFunc(snapshots, func(d snapshot) bool { return d.DiskID == s.DiskID && d.CollectedAt == s.CollectedAt })
	})
	c.results = slices.DeleteFunc(c.results, func(r actionResult) bool { return slices.Contains(results, r) })
	c.dirty = c.dirty || len(c.snapshots)+len(c.results) != before
	c.logged.clear(snapshotQueue)
	c.logged.clear(resultQueue)
}

func (c *collector) queue(s snapshot) {
	c.mu.Lock()
	c.snapshots = append(c.snapshots, s)
	over := len(c.snapshots) - maxQueued
	c.snapshots = c.snapshots[max(0, over):]
	c.dirty = true
	c.mu.Unlock()
	if over > 0 {
		c.queueFull(snapshotQueue)
	}
}

func (c *collector) settings() (device, nocheck string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.device, c.nocheck
}

// collect reads one disk and queues its snapshot.
func (c *collector) collect(ctx context.Context, id string, d disk) {
	device, nocheck := c.settings()
	if d.device != "" {
		device = d.device
	}
	out, err := c.run(ctx, "-x", "-j", "-l", "scterc", "-l", "scttemp", "-d", device, "-n", nocheck, d.path)
	if !json.Valid(out) {
		if ctx.Err() == nil {
			c.log.Warn("smartctl gave no result", "disk", id, "err", err)
		}
		return
	}
	if strings.HasPrefix(id, "nvme-") && device == "auto" {
		out = c.withSelfTestLog(ctx, id, d, out)
	}
	// note: compacted to keep reports small.
	var compact bytes.Buffer
	if err := json.Compact(&compact, out); err != nil {
		c.log.Warn("compact smartctl output", "disk", id, "err", err)
		return
	}
	c.queue(snapshot{DiskID: id, CollectedAt: time.Now().Unix(), Smartctl: compact.Bytes()})
}

// selfTestDevice is the -d value self-test commands and logs use on a disk.
//
// why: a by-id NVMe path names a namespace, and some controllers (KIOXIA
// Exceria) reject self-test commands and the self-test log for it with
// "Invalid Field in Command"; NSID 0xffffffff addresses the whole controller.
// A device type the user chose is left alone.
func selfTestDevice(diskID, device string) string {
	if device == "auto" && strings.HasPrefix(diskID, "nvme-") {
		return "nvme,0xffffffff"
	}
	return device
}

// actionDevice is the -d value an action uses on a disk: only self-test
// actions (test_abort included) differ from the configured one.
func actionDevice(action, diskID, device string) string {
	if strings.HasPrefix(action, "test_") {
		return selfTestDevice(diskID, device)
	}
	return device
}

const selfTestLogKey = "nvme_self_test_log"

// dropSelfTestLogError removes smartctl's "Self-test Log failed" message from a
// reading whose log was then read another way.
//
// why: the message would show the disk with a smartctl error although nothing is
// missing. Anything unexpected in the document leaves it as it is.
func dropSelfTestLogError(doc map[string]json.RawMessage) {
	var info map[string]json.RawMessage
	var messages []json.RawMessage
	if json.Unmarshal(doc["smartctl"], &info) != nil || json.Unmarshal(info["messages"], &messages) != nil {
		return
	}
	messages = slices.DeleteFunc(messages, func(raw json.RawMessage) bool {
		var m struct {
			String string `json:"string"`
		}
		return json.Unmarshal(raw, &m) == nil && strings.Contains(m.String, "Self-test Log failed")
	})
	// note: marshalling RawMessages that were just decoded cannot fail.
	info["messages"], _ = json.Marshal(messages)
	doc["smartctl"], _ = json.Marshal(info)
}

// withSelfTestLog adds the controller's self-test log to a full reading that
// lacks it, as raymontool's own collector does.
//
// note: the reading is returned unchanged if either document is not an object or
// the controller has no log either.
func (c *collector) withSelfTestLog(ctx context.Context, id string, d disk, out []byte) []byte {
	var full map[string]json.RawMessage
	if json.Unmarshal(out, &full) != nil || full == nil || full[selfTestLogKey] != nil {
		return out
	}
	// note: the exit status is a bit mask; only the log itself matters.
	raw, runErr := c.run(ctx, "-j", "-d", selfTestDevice(id, "auto"), "-l", "selftest", d.path)
	var extra map[string]json.RawMessage
	if err := json.Unmarshal(raw, &extra); err != nil {
		// note: errors.Join keeps the start or exit error next to the parse error.
		if ctx.Err() == nil && c.logged.first("nvme log "+id) {
			c.log.Warn("read NVMe self-test log", "disk", id, "err", errors.Join(runErr, err))
		}
		return out
	}
	c.logged.clear("nvme log " + id)
	if extra[selfTestLogKey] == nil {
		return out // note: the drive has no self-test log.
	}
	full[selfTestLogKey] = extra[selfTestLogKey]
	dropSelfTestLogError(full)
	merged, err := json.Marshal(full)
	if err != nil {
		c.log.Warn("merge self-test log", "disk", id, "err", err)
		return out
	}
	return merged
}

// setRunning records, on disk too, what to report should the agent die now.
func (c *collector) setRunning(r actionResult) {
	c.mu.Lock()
	c.running, c.dirty = &r, true
	c.mu.Unlock()
	c.save()
}

// finish queues an action's result and saves it.
//
// why: saved even though delivery has not failed yet; a lost result makes the
// server offer the action again.
func (c *collector) finish(r actionResult) {
	c.mu.Lock()
	c.results = append(c.results, r)
	over := len(c.results) - maxQueued
	c.results = c.results[max(0, over):]
	c.running, c.dirty = nil, true
	c.mu.Unlock()
	if over > 0 {
		c.queueFull(resultQueue)
	}
	c.save()
}

// forgetAction lets the server offer an action again.
func (c *collector) forgetAction(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.accepted, id)
}

// perform runs one queued action and records its output.
//
// note: an action that was not started produces no result.
// why: any result closes it on the server, so it would never run.
func (c *collector) perform(ctx context.Context, a action) {
	result := "unknown action or disk"
	disks, complete := c.enumerate(ctx)
	// note: checked after enumerate, the slow step before the action.
	// why: on shutdown the action stays queued on the server for the next start.
	if ctx.Err() != nil {
		return
	}
	c.setDisks(c.keepScanned(disks, complete))
	d, found := disks[a.DiskID]
	flags, known := actionFlags[a.Action]
	if !found && known && !complete && strings.HasPrefix(a.DiskID, "scan-") {
		c.log.Warn("disk scan failed, action will be retried", "action", a.Action, "disk", a.DiskID)
		c.forgetAction(a.ID)
		return
	}
	if found && known {
		device, _ := c.settings()
		if d.device != "" {
			device = d.device
		}
		device = actionDevice(a.Action, a.DiskID, device)
		c.setRunning(actionResult{ActionID: a.ID, Result: "the agent stopped while running this action; its outcome is unknown and it was not repeated"})
		out, err := c.run(ctx, append(slices.Clone(flags), "-d", device, d.path)...)
		result = strings.TrimSpace(string(out))
		if err != nil {
			result = fmt.Sprintf("exit status: %v\n\n%s", err, result)
		}
		result = result[:min(len(result), maxResult)]
		c.log.Info("action run", "action", a.Action, "disk", a.DiskID)
		c.setRunning(actionResult{ActionID: a.ID, Result: result})
		c.collect(ctx, a.DiskID, d)
		if strings.HasPrefix(a.Action, "test_") {
			c.forgetSelfTest(a.DiskID)
			c.pollDisk(ctx, a.DiskID, d)
		}
	} else {
		c.log.Warn("action refused, unknown action or disk", "action", a.Action, "disk", a.DiskID, "id", a.ID)
	}
	c.finish(actionResult{ActionID: a.ID, Result: result})
}

// loop collects every disk at start, then hourly and on request, follows
// running self-tests and runs actions, until ctx ends.
//
// note: one goroutine does all of it.
// why: smartctl commands must never overlap on a disk.
func (c *collector) loop(ctx context.Context) {
	ticker := time.NewTicker(smartInterval)
	tick := time.NewTicker(reportInterval)
	// note: both only release a ticker; their order (LIFO) is irrelevant.
	defer ticker.Stop()
	defer tick.Stop()
	var polled time.Time
	all := func() {
		disks, complete := c.enumerate(ctx)
		disks = c.keepScanned(disks, complete)
		c.setDisks(disks)
		for id, d := range disks {
			c.collect(ctx, id, d)
		}
		polled = time.Now()
		c.poll(ctx, false)
	}
	all()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			all()
		case <-c.refresh:
			all()
		case <-tick.C:
			// note: every report while a test runs, else every progressInterval.
			due := time.Since(polled) >= progressInterval
			if due {
				polled = time.Now()
			}
			c.poll(ctx, !due)
		case a := <-c.actions:
			// note: select picks at random between ready cases.
			// why: a stopping agent must not start an action it may not finish.
			if ctx.Err() != nil {
				return
			}
			c.perform(ctx, a)
		}
	}
}
