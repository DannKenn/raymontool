package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"raymontool/internal/sharedauth"
)

var (
	collectorTriggerURL   = "http://127.0.0.1:2223/trigger"
	collectorStatsURL     = "http://127.0.0.1:2223/stats"
	collectorDiskSpaceURL = "http://127.0.0.1:2223/diskspace"
)

// DiskSpace is one disk's free/total space, from whatever host filesystem
// the collector found mounted on it (see cmd/collector/diskspace.go) — a
// disk with no mounted filesystem (raw/unformatted, or purely
// SMART-monitored) simply has no entry.
type DiskSpace struct {
	FreeBytes  uint64 `json:"free_bytes"`
	TotalBytes uint64 `json:"total_bytes"`
}

// triggerCollectorNow asks the collector to run an immediate pass instead
// of waiting for its hourly tick — the "refresh now" button for checking a
// disk mid-incident without an up-to-an-hour wait. Plain loopback HTTP: the
// collector may run as its own container with no systemd unit for this
// process to reach into, so this replaces the previous D-Bus call to host
// systemd. Blocks until the collector's pass finishes so the button's HTTP
// response reflects the real result.
func triggerCollectorNow(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, collectorTriggerURL, nil)
	if err != nil {
		return fmt.Errorf("build trigger request: %w", err)
	}
	sharedauth.Set(req)

	client := http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("reach collector at %s: %w", collectorTriggerURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("collector trigger returned status %d", resp.StatusCode)
	}
	return nil
}

// fetchCollectorRSS asks the collector for its own memory usage (see its
// GET /stats) — a short timeout, since this runs on every disk-list page
// load and a slow/unreachable collector must not make the whole page feel
// slow just to show a resource panel.
func fetchCollectorRSS(ctx context.Context) (uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, collectorStatsURL, nil)
	if err != nil {
		return 0, fmt.Errorf("build stats request: %w", err)
	}
	sharedauth.Set(req)

	client := http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("reach collector at %s: %w", collectorStatsURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("collector stats returned status %d", resp.StatusCode)
	}
	var out struct {
		RSSBytes uint64 `json:"rss_bytes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, fmt.Errorf("decode collector stats: %w", err)
	}
	return out.RSSBytes, nil
}

// fetchCollectorDiskSpace asks the collector for every monitored disk's
// free/total space (see its GET /diskspace) — same short-timeout,
// best-effort shape as fetchCollectorRSS: an unreachable collector just
// means no disk rows get space data, not a failed page.
func fetchCollectorDiskSpace(ctx context.Context) (map[string]DiskSpace, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, collectorDiskSpaceURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build diskspace request: %w", err)
	}
	sharedauth.Set(req)

	client := http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reach collector at %s: %w", collectorDiskSpaceURL, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("collector diskspace returned status %d", resp.StatusCode)
	}
	var out map[string]DiskSpace
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode collector diskspace: %w", err)
	}
	return out, nil
}
