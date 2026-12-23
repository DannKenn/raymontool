// Free space of the filesystems on each disk, mapped like raymontool's own
// collector does it (server/cmd/collector/diskspace.go).
package main

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

// partition matches a partition name of the disk families that number them
// behind the disk name; NVMe names are collapsed by diskKey.
var partition = regexp.MustCompile(`^(mmcblk\d+)p\d+$|^((?:sd|hd|vd|xvd)[a-z]+)\d+$`)

// mountEscapes undoes the octal escapes of the kernel's mount table.
var mountEscapes = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

// wholeDiskKey names the physical disk behind a device path.
//
// note: the links under /dev are resolved first; a path that does not resolve is
// taken by its own name.
// why: mount tables name devices by UUID or label links, disks by by-id links.
func wholeDiskKey(device string) string {
	if target, err := filepath.EvalSymlinks(device); err == nil {
		device = target
	}
	name := diskKey(device)
	if m := partition.FindStringSubmatch(name); m != nil {
		return m[1] + m[2] // note: exactly one of the two groups matched.
	}
	return name
}

// diskSpace reports, per disk ID, the largest filesystem mounted from it. A
// disk with no mounted filesystem is absent. root is the host's root.
//
// note: the table is PID 1's, read through root, and every mount point is
// measured below root.
// why: inside a container that is the host's view, not the container's own.
func (s *sampler) diskSpace(root string, disks map[string]disk) map[string]space {
	if len(disks) == 0 {
		return nil
	}
	table := filepath.Join(filepath.Clean(root), "proc/1/mounts")
	raw, err := os.ReadFile(table)
	s.check("read mounts", table, err)
	if err != nil {
		return nil
	}
	ids := make(map[string]string, len(disks))
	// note: reverse order, so the first ID by name wins a shared disk.
	// why: the choice must not change from report to report.
	for _, id := range slices.Backward(slices.Sorted(maps.Keys(disks))) {
		ids[wholeDiskKey(disks[id].path)] = id
	}
	out := map[string]space{}
	for line := range strings.Lines(string(raw)) {
		f := strings.Fields(line)
		if len(f) < 2 || !strings.HasPrefix(f[0], "/dev/") {
			continue // e.g. tmpfs, overlay or a network share: no disk of ours.
		}
		id, ok := ids[wholeDiskKey(mountEscapes.Replace(f[0]))]
		if !ok {
			continue
		}
		var st syscall.Statfs_t
		mount := filepath.Join(root, mountEscapes.Replace(f[1]))
		err := syscall.Statfs(mount, &st)
		s.check("read mounts", mount, err)
		if err != nil || st.Bsize <= 0 {
			continue
		}
		size := uint64(st.Bsize)
		if total := st.Blocks * size; total > out[id].TotalBytes {
			out[id] = space{FreeBytes: st.Bavail * size, TotalBytes: total}
		}
	}
	return out
}
