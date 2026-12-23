package main

import "encoding/json"

// The wire types mirror server/internal/fleet/wire.go; both sides decode
// contracts/fleet_*.example.json strictly in their tests.

const reportPath = "/v1/report"

type metrics struct {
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
	// DiskSpace is the filesystem on each disk that has one mounted, by disk ID.
	DiskSpace map[string]space `json:"disk_space,omitempty"`
}

type space struct {
	FreeBytes  uint64 `json:"free_bytes"`
	TotalBytes uint64 `json:"total_bytes"`
}

// progress is the live state of one disk's self-test.
type progress struct {
	DiskID           string `json:"disk_id"`
	Status           string `json:"status"`
	RemainingPercent int    `json:"remaining_percent"`
}

type snapshot struct {
	DiskID      string          `json:"disk_id"`
	CollectedAt int64           `json:"collected_at"`
	Smartctl    json.RawMessage `json:"smartctl"`
}

type actionResult struct {
	ActionID int64  `json:"action_id"`
	Result   string `json:"result"`
}

type report struct {
	Metrics   metrics        `json:"metrics"`
	Snapshots []snapshot     `json:"snapshots,omitempty"`
	Results   []actionResult `json:"results,omitempty"`
	Progress  []progress     `json:"progress,omitempty"`
	SentAt    int64          `json:"sent_at"` // agent's unix time when sending
}

type action struct {
	ID     int64  `json:"id"`
	DiskID string `json:"disk_id"`
	Action string `json:"action"`
}

type response struct {
	Actions         []action `json:"actions"`
	SmartctlDevice  string   `json:"smartctl_device"`
	SmartctlNocheck string   `json:"smartctl_nocheck"`
	Refresh         bool     `json:"refresh,omitempty"` // read every disk now
}
