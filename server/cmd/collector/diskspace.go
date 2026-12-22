package main

import (
	"bufio"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"raymontool/internal/sysinfo"
)

var (
	hostMountsFile = "/host/proc/mounts"
	hostRoot       = "/hostroot"
)

// nvmePrefix collapses ANY nvme-related device name down to just its
// controller number ("nvme0n1p2", "nvme0n1", and the controller node
// "nvme0" itself all become "nvme0") — coarser than a plain partition-strip
// because smartctl --scan reports the bare controller node ("/dev/nvme0"),
// never the namespace/block device ("/dev/nvme0n1") that by-id resolves
// to. Confirmed live: dedup keyed at the namespace/partition granularity
// (like sd*/mmcblk*) never matched the controller node smartctl reports,
// so the same physical NVMe disk got a second "scan-*" entry every time
// despite already being covered by its by-id name.
var nvmePrefix = regexp.MustCompile(`^nvme\d+`)

// wholeDiskSuffix matches a partition's trailing number(s) so "sda1" ->
// "sda", "mmcblk0p1" -> "mmcblk0" — the same physical disk our by-id/scan
// enumeration already resolved to a whole-disk target.
var wholeDiskSuffix = regexp.MustCompile(`^(mmcblk\d+)p\d+$|^([a-z]+?)\d+$`)

// wholeDiskName reduces a resolved /dev device path to whatever identifies
// its physical disk for dedup purposes — see nvmePrefix's doc comment for
// why NVMe needs coarser (controller-level) matching than everything else.
func wholeDiskName(devPath string) string {
	name := filepath.Base(devPath)
	if m := nvmePrefix.FindString(name); m != "" {
		return m
	}
	m := wholeDiskSuffix.FindStringSubmatch(name)
	if m == nil {
		return name
	}
	if m[1] != "" {
		return m[1]
	}
	return m[2]
}

// mountSpace is one filesystem's free/total space, keyed by the whole disk
// it's mounted from.
type mountSpace struct {
	FreeBytes  uint64 `json:"free_bytes"`
	TotalBytes uint64 `json:"total_bytes"`
}

// diskSpaceByWholeDisk reads the host's mount table and statfs'es every
// mounted filesystem backed by a real /dev block device, keeping only the
// largest (by total size) mount per whole disk — a disk can have several
// mounted partitions (e.g. an EFI/boot partition alongside root); the
// largest one is the best proxy for "this disk's usable space" a user
// actually cares about. Best-effort: a disk with no mounted filesystem at
// all (raw/unformatted, or purely SMART-monitored) is simply absent from
// the result, not an error.
func diskSpaceByWholeDisk() map[string]mountSpace {
	out := map[string]mountSpace{}

	f, err := os.Open(hostMountsFile)
	if err != nil {
		return out
	}
	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		device, mountpoint := fields[0], fields[1]
		if !strings.HasPrefix(device, "/dev/") {
			continue // e.g. tmpfs, overlay, proc — not a physical disk
		}
		target, err := filepath.EvalSymlinks(device)
		if err != nil {
			target = device
		}
		disk := wholeDiskName(target)

		total, free, err := sysinfo.DiskSpace(filepath.Join(hostRoot, mountpoint))
		if err != nil {
			continue
		}

		if existing, ok := out[disk]; !ok || total > existing.TotalBytes {
			out[disk] = mountSpace{FreeBytes: free, TotalBytes: total}
		}
	}
	return out
}
