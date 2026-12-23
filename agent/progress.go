// Live progress of self-tests, asked for between the hourly full readings.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
)

// progressInterval is how often every disk is asked whether a test runs.
const progressInterval = 5 * time.Minute

// selfTest is the last known self-test state of one disk.
type selfTest struct {
	progress progress
	running  bool // sent with every report
	unsent   bool // the server has not yet accepted this state
}

// selfTestReply is what is read from `-c -j` (ATA) and `-l selftest -j` (NVMe).
type selfTestReply struct {
	Device struct {
		Protocol string `json:"protocol"`
	} `json:"device"`
	ATA *struct {
		SelfTest *struct {
			Status struct {
				Value            int    `json:"value"`
				String           string `json:"string"`
				RemainingPercent int    `json:"remaining_percent"`
			} `json:"status"`
		} `json:"self_test"`
	} `json:"ata_smart_data"`
	NVMe *struct {
		Operation *struct {
			Value  int    `json:"value"`
			String string `json:"string"`
		} `json:"current_self_test_operation"`
		DonePercent int `json:"current_self_test_completion_percent"`
	} `json:"nvme_self_test_log"`
}

// readSelfTest asks one disk. ok is false when the drive did not say, for
// example because it is asleep or has no self-tests. Status and remaining
// percent mean what smart.Report.LiveSelfTest means on the server.
//
// note: a disk that `-c` shows to be NVMe (behind a USB bridge) is asked again
// the NVMe way.
// why: its by-id name does not start with "nvme-".
func (c *collector) readSelfTest(ctx context.Context, id string, d disk) (p progress, running, ok bool) {
	device, nocheck := c.settings()
	if d.device != "" {
		device = d.device
	}
	ask := func(args ...string) selfTestReply {
		var reply selfTestReply
		// note: the exit status is a bit mask; unusable output leaves reply empty.
		out, runErr := c.run(ctx, args...)
		if err := json.Unmarshal(out, &reply); err != nil {
			// note: errors.Join keeps the start or exit error next to the parse
			// error. A cancelled run is a shutdown, not a failure.
			if ctx.Err() == nil && c.logged.first("self-test "+id) {
				c.log.Warn("read self-test status", "disk", id, "err", errors.Join(runErr, err))
			}
			return selfTestReply{}
		}
		c.logged.clear("self-test " + id)
		return reply
	}
	var reply selfTestReply
	nvme := strings.HasPrefix(id, "nvme-") || strings.HasPrefix(device, "nvme")
	if !nvme {
		reply = ask("-c", "-j", "-d", device, "-n", nocheck, d.path)
		nvme = reply.Device.Protocol == "NVMe"
	}
	if nvme {
		reply = ask("-l", "selftest", "-j", "-d", selfTestDevice(id, device), d.path)
	}

	p = progress{DiskID: id}
	switch {
	case reply.ATA != nil && reply.ATA.SelfTest != nil:
		status := reply.ATA.SelfTest.Status
		running = status.Value>>4 == 0xf // note: ATA's "in progress" code.
		p.Status, p.RemainingPercent = status.String, status.RemainingPercent
	case reply.NVMe != nil && reply.NVMe.Operation != nil:
		running = reply.NVMe.Operation.Value != 0
		p.Status = reply.NVMe.Operation.String
		if running {
			// note: NVMe reports percent done.
			p.RemainingPercent = max(0, 100-reply.NVMe.DonePercent)
		}
	default:
		return progress{}, false, false
	}
	return p, running, true
}

// observe records what a disk said.
//
// note: an idle disk is reported once: when its test stops, or the first time it
// is seen.
// why: the server keeps "in progress" until told otherwise, also when the test
// ended while the agent was not running.
func (c *collector) observe(p progress, running bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if last, seen := c.tests[p.DiskID]; running || !seen || last.running {
		c.tests[p.DiskID] = selfTest{progress: p, running: running, unsent: true}
	}
}

// pollDisk records the self-test state of one disk, if it says.
func (c *collector) pollDisk(ctx context.Context, id string, d disk) {
	if p, running, ok := c.readSelfTest(ctx, id, d); ok {
		c.observe(p, running)
	}
}

// poll asks the known disks, or only those with a running test.
func (c *collector) poll(ctx context.Context, onlyRunning bool) {
	disks := c.diskList()
	for _, id := range slices.Sorted(maps.Keys(disks)) {
		c.mu.Lock()
		running := c.tests[id].running
		c.mu.Unlock()
		if running || !onlyRunning {
			c.pollDisk(ctx, id, disks[id])
		}
	}
}

// forgetSelfTest makes the next answer of a disk count as news.
//
// why: after a test action the full reading may have told the server "in
// progress" even though the test is over by the time it is polled.
func (c *collector) forgetSelfTest(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.tests, id)
}

// selfTests returns the states the next report carries.
func (c *collector) selfTests() []progress {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []progress
	for _, id := range slices.Sorted(maps.Keys(c.tests)) {
		if t := c.tests[id]; t.running || t.unsent {
			out = append(out, t.progress)
		}
	}
	return out
}

// selfTestsDelivered marks what the server accepted.
//
// note: matched by value.
// why: the state may have changed while the request was in flight.
func (c *collector) selfTestsDelivered(sent []progress) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range sent {
		if t, ok := c.tests[p.DiskID]; ok && t.progress == p {
			t.unsent = false
			c.tests[p.DiskID] = t
		}
	}
}

// keepScanned adds the previously known scan-only disks to an enumeration whose
// scan failed (complete false).
//
// why: a failed `smartctl --scan` says nothing about them; dropping them would
// stop their readings and report a running self-test as "disk removed".
func (c *collector) keepScanned(disks map[string]disk, complete bool) map[string]disk {
	if complete {
		return disks
	}
	merged := maps.Clone(disks)
	for id, d := range c.diskList() {
		if _, found := merged[id]; !found && strings.HasPrefix(id, "scan-") {
			merged[id] = d
		}
	}
	return merged
}

// setDisks remembers the result of an enumeration.
//
// note: the map is never changed afterwards, so diskList may hand it out.
// note: a running test of a disk that disappeared is reported as stopped.
func (c *collector) setDisks(disks map[string]disk) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.disks = disks
	for id, t := range c.tests {
		if _, ok := disks[id]; !ok && t.running {
			c.tests[id] = selfTest{progress: progress{DiskID: id, Status: "disk removed"}, unsent: true}
		}
	}
}

// diskList returns the disks of the last enumeration; read only.
func (c *collector) diskList() map[string]disk {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.disks
}
