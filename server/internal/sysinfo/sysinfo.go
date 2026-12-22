// Package sysinfo reads host resource usage: this process's own memory
// (cmd/raymontool and cmd/collector both use ProcessRSSBytes for their own
// "is this process itself healthy" panel data), and free/total space on an
// arbitrary mounted filesystem (DiskSpace, used by cmd/collector's
// diskspace.go against each monitored disk's mount point).
package sysinfo

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// statfs is the statfs(2) call DiskSpace uses.
//
// note: package-level var, assigned only by tests and restored via
// t.Cleanup; production never reassigns it, so no lock is needed.
// why: the kernel never returns a negative Bsize for a real filesystem, so the
// guard in DiskSpace can only be exercised by injecting a nonsensical result.
var statfs = syscall.Statfs

// DiskSpace reports total and free bytes on the filesystem containing
// path.
func DiskSpace(path string) (total, free uint64, err error) {
	var stat syscall.Statfs_t
	if err := statfs(path, &stat); err != nil {
		return 0, 0, fmt.Errorf("sysinfo: statfs %s: %w", path, err)
	}
	// Bsize is int64 on linux/amd64 and linux/arm64; a negative value would
	// mean the kernel returned a nonsensical Statfs_t, not something to
	// silently wrap around into a huge uint64 — treat it as a real error
	// instead of trusting the conversion blindly.
	if stat.Bsize < 0 {
		return 0, 0, fmt.Errorf("sysinfo: statfs %s: negative block size %d", path, stat.Bsize)
	}
	blockSize := uint64(stat.Bsize)
	total = stat.Blocks * blockSize
	free = stat.Bavail * blockSize
	return total, free, nil
}

// ProcessRSSBytes reads this process's own resident set size from
// /proc/self/status — Linux-only, matching this project's stated
// platforms (Raspberry Pi aarch64, x86_64 Linux; see README). No syscall
// for this exists in the standard library, and pulling in a
// cross-platform library for one number isn't worth it for a Linux-only
// deployment target.
func ProcessRSSBytes() (uint64, error) {
	return rssFromStatusFile("/proc/self/status")
}

// rssFromStatusFile reads VmRSS from a /proc/<pid>/status-format file.
//
// note: path is a parameter rather than inlined in ProcessRSSBytes.
// why: lets the open-failure and parse paths be exercised against a temp file
// without a second code path in production — ProcessRSSBytes is the only caller.
func rssFromStatusFile(path string) (uint64, error) {
	// note: opened through an os.Root on the file's directory (gosec G304 idiom used repo-wide).
	// why: confines the open to that directory; /proc/self resolves as a directory root.
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return 0, fmt.Errorf("sysinfo: open %s: %w", path, err)
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.Base(path))
	if err != nil {
		return 0, fmt.Errorf("sysinfo: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	return parseVmRSS(f)
}

func parseVmRSS(r io.Reader) (uint64, error) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0, fmt.Errorf("sysinfo: malformed VmRSS line %q", line)
		}
		kb, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("sysinfo: parse VmRSS %q: %w", fields[1], err)
		}
		return kb * 1024, nil
	}
	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("sysinfo: read /proc/self/status: %w", err)
	}
	return 0, fmt.Errorf("sysinfo: no VmRSS line in /proc/self/status")
}
