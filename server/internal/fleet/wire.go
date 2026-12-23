// Package fleet is the server side of remote systems: what raymontool-agent
// (see agent/) sends, how it is stored and the TLS listener it sends to.
//
// note: the agent has its own copy of these types; contracts/fleet_*.example.json
// is decoded strictly by both sides.
// why: the server's Docker build context is server/ only, so the two cannot
// share a Go package.
package fleet

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// ReportPath is the only route agents use.
	ReportPath = "/v1/report"
	// AgentPort is where the server listens for agents; agents have it built in.
	AgentPort = "2224"
	// ServerName is the name in the agent listener's certificate.
	ServerName = "raymontool"
	// OnlineWindow is three of the agent's 30 s report intervals.
	OnlineWindow = 90 * time.Second

	maxReportBytes = 8 << 20
	maxSnapshots   = 64 // per report
	maxResultBytes = 64 << 10
	maxText        = 128

	// note: the limits of what one system can make the server store.
	// why: a token holder (or a broken agent) must not grow the database
	// without bound. Real -x output is 20-200 KiB, a machine has a handful of
	// disks and reads each hourly.
	maxDisks          = 64      // distinct disks of one system
	maxSnapshotBytes  = 1 << 20 // one smartctl document
	maxEntries        = 256     // action results, progress entries
	minReadingSpacing = 60      // seconds between stored readings of one disk

	// maxClockSkew is how far (seconds) an agent's clock may be off before its
	// times are shifted onto the server's.
	maxClockSkew = 120

	// expectWindow is how long (seconds) after asking for a reading the server
	// accepts it regardless of minReadingSpacing.
	expectWindow = 15 * 60
)

// Online reports whether a system that last reported at lastSeen (unix time, 0
// for never) still counts as connected at now.
func Online(lastSeen, now int64) bool {
	return now-lastSeen <= int64(OnlineWindow/time.Second)
}

// Metrics is a system's host state, shown on the systems page.
type Metrics struct {
	Hostname       string     `json:"hostname"`
	UptimeSeconds  uint64     `json:"uptime_seconds"`
	CPUPercent     float64    `json:"cpu_percent"`
	MemTotal       uint64     `json:"mem_total"`
	MemUsed        uint64     `json:"mem_used"`
	RootTotal      uint64     `json:"root_total"`
	RootUsed       uint64     `json:"root_used"`
	Load           [3]float64 `json:"load"`
	NetBytesPerSec uint64     `json:"net_bytes_per_sec"`
	TempCelsius    *float64   `json:"temp_celsius,omitempty"`
	// DiskSpace is the filesystem on each disk that has one mounted, by the disk's own ID.
	DiskSpace map[string]DiskSpace `json:"disk_space,omitempty"`
}

// DiskSpace is the size and free space of the largest filesystem on a disk.
type DiskSpace struct {
	FreeBytes  uint64 `json:"free_bytes"`
	TotalBytes uint64 `json:"total_bytes"`
}

// Progress is the live state of one disk's self-test. Status and
// RemainingPercent mean what smart.Report.LiveSelfTest returns.
type Progress struct {
	DiskID           string `json:"disk_id"`
	Status           string `json:"status"`
	RemainingPercent int    `json:"remaining_percent"`
}

// Snapshot is one `smartctl -x -j` output, the same document the local collector writes to disk.
type Snapshot struct {
	DiskID      string          `json:"disk_id"`
	CollectedAt int64           `json:"collected_at"`
	Smartctl    json.RawMessage `json:"smartctl"`
}

// ActionResult is the output of an action the agent ran.
type ActionResult struct {
	ActionID int64  `json:"action_id"`
	Result   string `json:"result"`
}

// Report is the body of one agent request. It carries no system identity: that
// comes from the bearer token.
type Report struct {
	Metrics   Metrics        `json:"metrics"`
	Snapshots []Snapshot     `json:"snapshots,omitempty"`
	Results   []ActionResult `json:"results,omitempty"`
	// Progress lists running tests, and once the disks whose test stopped.
	Progress []Progress `json:"progress,omitempty"`
	// SentAt is the agent's unix time when sending, 0 from an agent that does
	// not say. It tells how far off the agent's clock is.
	SentAt int64 `json:"sent_at"`
}

// Action is a queued smartctl action for one of the system's disks.
type Action struct {
	ID     int64  `json:"id"`
	DiskID string `json:"disk_id"`
	Action string `json:"action"`
}

// Response is the server's answer to a report.
type Response struct {
	Actions         []Action `json:"actions"`
	SmartctlDevice  string   `json:"smartctl_device"`
	SmartctlNocheck string   `json:"smartctl_nocheck"`
	// Refresh asks for an immediate reading of every disk.
	Refresh bool `json:"refresh,omitempty"`
}

// diskIDPattern is what a by-id or scan name may look like: udev keeps letters,
// digits, "#+-.:=@_", non-ASCII letters and "\x20"-style escapes.
//
// note: an ID ends up in URL paths (escaped there, see httpserver), HTML
// (auto-escaped), JSON alerts and as a bound SQL value; "%", "/", spaces and
// control characters stay out.
// why: the SQL LIKE patterns are built from Prefix only, never from an ID.
var diskIDPattern = regexp.MustCompile(`^[A-Za-z0-9][\p{L}\p{M}\p{N}._:+=@#\\-]{0,200}$`)

var remotePrefix = regexp.MustCompile(`^s[0-9]+-`)

// Prefix starts every stored disk ID of a system.
//
// note: by-id and scan- names never start with "s<digits>-".
// why: the prefix keeps one system from writing another's (or a local) disk, and
// tells local and remote disks apart without a schema change to disks.
func Prefix(systemID int64) string { return "s" + strconv.FormatInt(systemID, 10) + "-" }

// IsRemote reports whether a stored disk ID belongs to a remote system.
func IsRemote(diskID string) bool { return remotePrefix.MatchString(diskID) }

// BaseName is the disk's own name on its machine.
func BaseName(diskID string) string { return remotePrefix.ReplaceAllString(diskID, "") }

// SystemID returns the system a disk belongs to, 0 for a local disk.
func SystemID(diskID string) int64 {
	prefix := remotePrefix.FindString(diskID)
	if prefix == "" {
		return 0
	}
	id, err := strconv.ParseInt(strings.Trim(prefix, "s-"), 10, 64)
	if err != nil {
		return 0
	}
	return id
}
