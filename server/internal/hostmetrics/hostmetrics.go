// Package hostmetrics reads the load of the machine the server itself runs on,
// for the "this server" row of the systems page.
//
// note: the parsing is a copy of agent/metrics.go, with "unknown" kept apart
// from zero.
// why: the agent is a standalone module the server cannot import.
//
// note: everything read here is world-readable /proc and /sys plus one statfs.
// why: the server container is non-root, read-only and built from scratch, and
// must not need an extra privilege or mount for this.
package hostmetrics

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"raymontool/internal/lib"
)

// minInterval is the shortest time a CPU or network rate is re-based over.
//
// note: one second.
// why: concurrent or quickly repeated page views would otherwise divide a
// handful of jiffies by each other and show noise.
const minInterval = time.Second

// Usage is how much of a memory or filesystem is taken, in bytes.
type Usage struct{ Used, Total uint64 }

// Reading is one look at the host.
//
// note: a nil pointer means the source could not be read or understood.
// why: the page must show a dash then, never a zero that looks like a fact.
type Reading struct {
	CPUPercent     *float64
	Memory         *Usage
	Disk           *Usage
	Load           *[3]float64
	NetBytesPerSec *uint64
	TempCelsius    *float64
	UptimeSeconds  *uint64
}

// counter is a running kernel counter at one instant; ok is false if unreadable.
type counter struct {
	value, total uint64
	at           time.Time
	ok           bool
}

// rate turns successive counter samples into a figure.
type rate struct {
	base counter
	last *float64
}

// next returns the figure for now, or nil if it cannot be known.
//
// note: below minInterval the previous figure is repeated and the baseline is
// kept; with no previous figure yet, the short interval is used.
// why: the first page view right after startup should already show a value.
//
// note: an unreadable sample forgets both baseline and figure.
// why: an old figure would pass for a current one.
func (r *rate) next(now counter, figure func(from, to counter) (float64, bool)) *float64 {
	if !now.ok {
		*r = rate{}
		return nil
	}
	if !r.base.ok {
		r.base = now
		return nil
	}
	due := now.at.Sub(r.base.at) >= minInterval
	if !due && r.last != nil {
		return r.last
	}
	var result *float64
	if v, ok := figure(r.base, now); ok {
		result = &v
	}
	if due {
		r.base, r.last = now, result
	}
	return result
}

// cpuPercent is the busy share of the jiffies between two samples.
func cpuPercent(from, to counter) (float64, bool) {
	if to.total <= from.total || to.value < from.value {
		return 0, false
	}
	return min(float64(to.value-from.value)/float64(to.total-from.total)*100, 100), true
}

// perSecond is the growth of a byte counter between two samples.
//
// note: a shrinking counter is unknown.
// why: an interface was removed or reset; the difference means nothing.
func perSecond(from, to counter) (float64, bool) {
	elapsed := to.at.Sub(from.at).Seconds()
	if elapsed <= 0 || to.value < from.value {
		return 0, false
	}
	return float64(to.value-from.value) / elapsed, true
}

// Sampler reads the host on demand. It is safe for concurrent use and starts no
// goroutine.
//
// note: rates cover the time since the last sample that re-based them, so the
// first view after a long idle shows an average over that time.
// why: keeping them current would take a goroutine polling for nobody.
type Sampler struct {
	fsys    fs.FS  // the host root; a fake tree in tests
	diskDir string // any directory on the filesystem whose usage is shown
	statfs  func(string, *syscall.Statfs_t) error
	now     func() time.Time
	log     *slog.Logger // set at construction, read-only afterwards
	logged  lib.LogGate  // sources already reported as unreadable

	// mu guards cpu and net.
	//
	// note: held across the counter reads and the rate update.
	// why: a sample read before, but applied after, another request's newer one
	// would look like a counter running backwards.
	mu       sync.Mutex
	cpu, net rate
}

// New returns a sampler of this machine whose disk figure is the filesystem
// holding diskDir. It takes the first sample, so the next one has rates. A
// source that cannot be read is logged to log once until it reads again.
func New(diskDir string, log *slog.Logger) *Sampler {
	return newSampler(os.DirFS("/"), diskDir, syscall.Statfs, time.Now, log)
}

// NewFrom is New with the host supplied by the caller and nothing logged: fsys
// is its root, statfs and now stand in for the system call and the clock.
func NewFrom(fsys fs.FS, diskDir string, statfs func(string, *syscall.Statfs_t) error, now func() time.Time) *Sampler {
	return newSampler(fsys, diskDir, statfs, now, slog.New(slog.DiscardHandler))
}

func newSampler(fsys fs.FS, diskDir string, statfs func(string, *syscall.Statfs_t) error, now func() time.Time, log *slog.Logger) *Sampler {
	s := &Sampler{fsys: fsys, diskDir: diskDir, statfs: statfs, now: now, log: log}
	s.rates()
	return s
}

// check logs the failure of a source once until it reads again.
//
// why: every page view reads every source.
func (s *Sampler) check(source string, err error) {
	if s.logged.Failed(source, err) {
		s.log.Warn("hostmetrics: read", "source", source, "err", err)
	}
}

// Read reports the host as it is now.
func (s *Sampler) Read() Reading {
	r := Reading{TempCelsius: s.temperature()}
	var err error
	r.Memory, err = s.memory()
	s.check("proc/meminfo", err)
	r.Disk, err = s.disk()
	s.check("statfs", err)
	r.Load, err = s.load()
	s.check("proc/loadavg", err)
	r.UptimeSeconds, err = s.uptime()
	s.check("proc/uptime", err)
	var net *float64
	r.CPUPercent, net = s.rates()
	if net != nil {
		v := uint64(*net)
		r.NetBytesPerSec = &v
	}
	return r
}

// rates samples the running counters and returns CPU percent and net bytes per second.
//
// note: the returned values are never written again.
// why: they are shared between callers once the mutex is released.
func (s *Sampler) rates() (cpu, net *float64) {
	s.mu.Lock()
	// note: the only defer; releases mu on return.
	// why: covers every statement below, including a panic in a file system.
	defer s.mu.Unlock()
	cpuNow, err := s.cpuTimes()
	s.check("proc/stat", err)
	netNow, err := s.netTotal()
	s.check("proc/net/dev", err)
	return s.cpu.next(cpuNow, cpuPercent), s.net.next(netNow, perSecond)
}

// fields returns the first n whitespace-separated fields of a file.
func (s *Sampler) fields(name string, n int) ([]string, error) {
	raw, err := fs.ReadFile(s.fsys, name)
	if err != nil {
		// note: %w keeps the file error inspectable.
		return nil, fmt.Errorf("read: %w", err)
	}
	f := strings.Fields(string(raw))
	if len(f) < n {
		return nil, fmt.Errorf("%s: %d fields, want %d", name, len(f), n)
	}
	return f[:n], nil
}

// cpuTimes reads the aggregate "cpu" line: idle and iowait are not busy, guest
// time is already contained in user time.
func (s *Sampler) cpuTimes() (counter, error) {
	f, err := s.fields("proc/stat", 9)
	if err != nil {
		return counter{}, err
	}
	if f[0] != "cpu" {
		return counter{}, errors.New("unexpected /proc/stat")
	}
	c := counter{at: s.now(), ok: true}
	for i, text := range f[1:] {
		v, err := strconv.ParseUint(text, 10, 64)
		if err != nil {
			return counter{}, fmt.Errorf("parse /proc/stat: %w", err)
		}
		c.total += v
		if i != 3 && i != 4 {
			c.value += v
		}
	}
	return c, nil
}

// netTotal sums received and sent bytes of physical interfaces.
//
// note: an interface counts only if it has a backing device in sysfs.
// why: bridges, veth pairs and VPN tunnels would count the same bytes twice.
//
// note: not ok, and no error, without at least one such interface.
// why: 0 B/s would claim an idle network nobody measured.
func (s *Sampler) netTotal() (counter, error) {
	raw, err := fs.ReadFile(s.fsys, "proc/net/dev")
	if err != nil {
		return counter{}, fmt.Errorf("read: %w", err)
	}
	c := counter{at: s.now()}
	for line := range strings.Lines(string(raw)) {
		name, rest, found := strings.Cut(line, ":")
		f := strings.Fields(rest)
		if !found || len(f) < 9 {
			continue
		}
		if _, err := fs.Stat(s.fsys, path.Join("sys/class/net", strings.TrimSpace(name), "device")); err != nil {
			continue
		}
		rx, rxErr := strconv.ParseUint(f[0], 10, 64)
		tx, txErr := strconv.ParseUint(f[8], 10, 64)
		if err := errors.Join(rxErr, txErr); err != nil {
			return counter{}, fmt.Errorf("interface %s: %w", strings.TrimSpace(name), err)
		}
		c.value += rx + tx
		c.ok = true
	}
	return c, nil
}

// memory needs both MemTotal and MemAvailable.
//
// why: without MemAvailable all memory would look used.
func (s *Sampler) memory() (*Usage, error) {
	raw, err := fs.ReadFile(s.fsys, "proc/meminfo")
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	var total, available uint64
	var haveAvailable bool
	for line := range strings.Lines(string(raw)) {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		kib, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			total = kib * 1024
		case "MemAvailable:":
			available, haveAvailable = kib*1024, true
		}
	}
	if total == 0 || !haveAvailable {
		return nil, errors.New("no usable MemTotal and MemAvailable")
	}
	return &Usage{Used: total - min(available, total), Total: total}, nil
}

// disk counts used space as the agent does (blocks minus free blocks), so the
// column means the same on every row.
func (s *Sampler) disk() (*Usage, error) {
	var st syscall.Statfs_t
	if err := s.statfs(s.diskDir, &st); err != nil {
		return nil, fmt.Errorf("statfs %s: %w", s.diskDir, err)
	}
	if st.Bsize <= 0 || st.Blocks == 0 {
		return nil, fmt.Errorf("statfs %s: no size", s.diskDir)
	}
	size := uint64(st.Bsize)
	return &Usage{Used: (st.Blocks - min(st.Bfree, st.Blocks)) * size, Total: st.Blocks * size}, nil
}

// load is the 1, 5 and 15 minute load average.
func (s *Sampler) load() (*[3]float64, error) {
	f, err := s.fields("proc/loadavg", 3)
	if err != nil {
		return nil, err
	}
	var load [3]float64
	for i, text := range f {
		v, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return nil, fmt.Errorf("parse load: %w", err)
		}
		load[i] = v
	}
	return &load, nil
}

// uptime is the whole seconds since boot.
func (s *Sampler) uptime() (*uint64, error) {
	f, err := s.fields("proc/uptime", 1)
	if err != nil {
		return nil, err
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return nil, fmt.Errorf("parse uptime: %w", err)
	}
	if v < 0 {
		return nil, errors.New("negative uptime")
	}
	seconds := uint64(v)
	return &seconds, nil
}

// temperature is the hottest hwmon or thermal-zone sensor, nil if there is none.
func (s *Sampler) temperature() *float64 {
	var hottest *float64
	for _, pattern := range []string{"sys/class/hwmon/hwmon*/temp*_input", "sys/class/thermal/thermal_zone*/temp"} {
		// note: the error is dropped.
		// why: Glob only fails on a malformed pattern, and both are constants.
		names, _ := fs.Glob(s.fsys, pattern)
		for _, name := range names {
			// note: a sensor that cannot be read is skipped without a log.
			// why: dead sensors are common and another one serves.
			f, err := s.fields(name, 1)
			if err != nil {
				continue
			}
			milli, err := strconv.ParseInt(f[0], 10, 64)
			c := float64(milli) / 1000
			// note: 0 and implausible values are unwired sensors.
			if err != nil || c <= 0 || c >= 150 {
				continue
			}
			if hottest == nil || c > *hottest {
				hottest = &c
			}
		}
	}
	return hottest
}
