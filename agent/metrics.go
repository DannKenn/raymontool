package main

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// sampler turns the kernel's running counters into rates. It is used by one goroutine only.
type sampler struct {
	fsys   fs.FS // the host root; a fake tree in tests
	log    *slog.Logger
	logged logGate // sources already reported as unreadable

	busy, total, netBytes uint64
	at                    time.Time
}

// check logs the failure of a source once until it works again.
//
// why: every report reads every source.
func (s *sampler) check(msg, source string, err error) {
	if s.logged.failed(source, err) {
		s.log.Warn(msg, "source", source, "err", err)
	}
}

// fill writes the current host metrics into r. CPU and network rates cover the
// time since the previous call and stay zero on the first one.
func (s *sampler) fill(r *metrics, now time.Time) error {
	busy, total, err := s.cpuTimes()
	if err != nil {
		return err
	}
	if s.total != 0 && total > s.total && busy >= s.busy {
		r.CPUPercent = float64(busy-s.busy) / float64(total-s.total) * 100
	}
	s.busy, s.total = busy, total

	mem, err := s.meminfo()
	if err != nil {
		return err
	}
	r.MemTotal = mem.total
	r.MemUsed = mem.total - min(mem.available, mem.total)

	net, err := s.netTotal()
	s.check("sample net", "proc/net/dev", err)
	if elapsed := now.Sub(s.at).Seconds(); !s.at.IsZero() && elapsed > 0 && net >= s.netBytes {
		r.NetBytesPerSec = uint64(float64(net-s.netBytes) / elapsed)
	}
	s.netBytes, s.at = net, now

	s.check("sample", "proc/loadavg", s.loadAverage(r))
	s.check("sample", "proc/uptime", s.uptime(r))
	r.TempCelsius = s.temperature()
	return nil
}

// loadAverage fills r.Load; what cannot be parsed stays zero.
func (s *sampler) loadAverage(r *metrics) error {
	f, err := s.fields("proc/loadavg", 3)
	if err != nil {
		return err
	}
	for i, field := range f {
		value, parseErr := strconv.ParseFloat(field, 64)
		r.Load[i] = value
		err = errors.Join(err, parseErr)
	}
	return err
}

// uptime fills r.UptimeSeconds; what cannot be parsed stays zero.
func (s *sampler) uptime(r *metrics) error {
	f, err := s.fields("proc/uptime", 1)
	if err != nil {
		return err
	}
	seconds, err := strconv.ParseFloat(f[0], 64)
	r.UptimeSeconds = uint64(max(seconds, 0))
	if err != nil {
		// note: %w keeps the strconv error inspectable.
		return fmt.Errorf("parse: %w", err)
	}
	return nil
}

// fields returns the first n whitespace-separated fields of a file.
func (s *sampler) fields(name string, n int) ([]string, error) {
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
func (s *sampler) cpuTimes() (busy, total uint64, err error) {
	f, err := s.fields("proc/stat", 9)
	if err != nil || f[0] != "cpu" {
		// note: errors.Join drops a nil err (a readable file of another shape).
		return 0, 0, errors.Join(errors.New("unexpected /proc/stat"), err)
	}
	for i, text := range f[1:] {
		v, err := strconv.ParseUint(text, 10, 64)
		if err != nil {
			// note: %w keeps the strconv error inspectable.
			return 0, 0, fmt.Errorf("parse /proc/stat: %w", err)
		}
		total += v
		if i != 3 && i != 4 {
			busy += v
		}
	}
	return busy, total, nil
}

type memory struct{ total, available uint64 }

func (s *sampler) meminfo() (memory, error) {
	raw, err := fs.ReadFile(s.fsys, "proc/meminfo")
	if err != nil {
		return memory{}, fmt.Errorf("read meminfo: %w", err)
	}
	var m memory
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
			m.total = kib * 1024
		case "MemAvailable:":
			m.available = kib * 1024
		}
	}
	return m, nil
}

// netTotal sums received and sent bytes of physical interfaces.
//
// note: an interface counts only if it has a backing device in sysfs.
// why: bridges, veth pairs and VPN tunnels would count the same bytes twice.
//
// note: the sum is usable next to an error: an unreadable counter counts as 0.
func (s *sampler) netTotal() (sum uint64, err error) {
	raw, err := fs.ReadFile(s.fsys, "proc/net/dev")
	if err != nil {
		return 0, fmt.Errorf("read: %w", err)
	}
	for line := range strings.Lines(string(raw)) {
		name, rest, ok := strings.Cut(line, ":")
		f := strings.Fields(rest)
		if !ok || len(f) < 9 {
			continue
		}
		if _, err := fs.Stat(s.fsys, path.Join("sys/class/net", strings.TrimSpace(name), "device")); err != nil {
			continue
		}
		rx, rxErr := strconv.ParseUint(f[0], 10, 64)
		tx, txErr := strconv.ParseUint(f[8], 10, 64)
		if parseErr := errors.Join(rxErr, txErr); parseErr != nil {
			err = errors.Join(err, fmt.Errorf("interface %s: %w", strings.TrimSpace(name), parseErr))
		}
		sum += rx + tx
	}
	return sum, err
}

// temperature is the hottest hwmon or thermal-zone sensor, nil if there is none.
func (s *sampler) temperature() *float64 {
	var hottest *float64
	for _, pattern := range []string{"sys/class/hwmon/hwmon*/temp*_input", "sys/class/thermal/thermal_zone*/temp"} {
		names, err := fs.Glob(s.fsys, pattern)
		if err != nil {
			continue
		}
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

// rootUsage reports size and used bytes of the filesystem mounted at root, both
// zero if that cannot be asked.
func (s *sampler) rootUsage(root string) (total, used uint64) {
	var st syscall.Statfs_t
	err := syscall.Statfs(root, &st)
	if err != nil || st.Bsize <= 0 {
		// note: cmp.Or keeps the statfs error and names the block size one
		// only when the call itself succeeded.
		// why: the Bsize guard must dominate the conversion below (gosec G115).
		s.check("root usage", root, cmp.Or(err, errors.New("statfs: no block size")))
		return 0, 0
	}
	s.check("root usage", root, nil)
	size := uint64(st.Bsize)
	return st.Blocks * size, (st.Blocks - st.Bfree) * size
}
