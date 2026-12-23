package httpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"raymontool/internal/lib"
	"raymontool/internal/store"
)

// decodeStrict decodes exactly one JSON value from r into v and rejects
// any trailing data after it — plain (*json.Decoder).Decode silently
// accepts trailing garbage past the first JSON value, which a bare
// json.Unmarshal-style call site wouldn't. dec.Token() reading past the
// first value returns io.EOF only if the body truly ended there.
//
// note: generic over the destination type, v is a pointer to it.
// why: keeps the call sites typed (no `any`); json.Decoder.Decode itself
// takes any internally, which is unavoidable.
func decodeStrict[T any](r io.Reader, v *T) error {
	dec := json.NewDecoder(r)
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("unexpected trailing data after JSON body")
	}
	return nil
}

func (s *Server) handleAPIDisks(w http.ResponseWriter, r *http.Request) {
	disks, err := s.db.ListDisks()
	if err != nil {
		s.db.Logger().Error("httpserver: api list disks", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, disks)
}

func (s *Server) handleAPIHistory(w http.ResponseWriter, r *http.Request) {
	diskID := r.PathValue("id")
	disk, ok := s.lookupDisk(w, r, diskID)
	if !ok {
		return
	}
	readings, err := s.db.ListReadings(disk.ID, 500, 0)
	if err != nil {
		s.db.Logger().Error("httpserver: api list readings", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, readings)
}

// Allowed values for collector-controlled smartctl flags — store.ValidSmartctlDevices/Nocheck
// is the single shared source, also re-validated independently by
// cmd/collector before it ever runs smartctl.
var deviceOptions = store.ValidSmartctlDevices
var nocheckOptions = store.ValidSmartctlNocheck

// apiConfig is the /api/config JSON body.
//
// note: fields are ordered alphabetically by JSON key.
// why: encoding/json emits struct fields in declaration order while the
// former map[string]any emitted keys sorted, so this order keeps the response
// byte-identical for the collector.
type apiConfig struct {
	BackupRetentionDaily   int64  `json:"backup_retention_daily"`
	BackupRetentionMonthly int64  `json:"backup_retention_monthly"`
	BackupRetentionWeekly  int64  `json:"backup_retention_weekly"`
	RawJSONRetentionDays   int64  `json:"raw_json_retention_days"`
	SmartctlDevice         string `json:"smartctl_device"`
	SmartctlNocheck        string `json:"smartctl_nocheck"`
}

func (s *Server) loadAPIConfigData() (*apiConfig, error) {
	device, err := s.db.GetSetting(store.SettingSmartctlDevice, "auto")
	if err != nil {
		return nil, fmt.Errorf("api config get device: %w", err)
	}
	nocheck, err := s.db.GetSetting(store.SettingSmartctlNocheck, "never")
	if err != nil {
		return nil, fmt.Errorf("api config get nocheck: %w", err)
	}
	retention, err := s.getBackupRetention()
	if err != nil {
		return nil, fmt.Errorf("api config get backup retention: %w", err)
	}
	jsonRetentionDays, err := s.db.GetIntSetting(store.SettingRawJSONRetentionDays, store.DefaultRawJSONRetentionDays)
	if err != nil {
		return nil, fmt.Errorf("api config get json retention: %w", err)
	}
	return &apiConfig{
		BackupRetentionDaily:   retention.Daily,
		BackupRetentionMonthly: retention.Monthly,
		BackupRetentionWeekly:  retention.Weekly,
		RawJSONRetentionDays:   jsonRetentionDays,
		SmartctlDevice:         device,
		SmartctlNocheck:        nocheck,
	}, nil
}

func (s *Server) handleAPIConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.loadAPIConfigData()
	if err != nil {
		s.db.Logger().Error("httpserver: load api config", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, cfg)
}

// handleAPIListActions is polled by the collector once per disk per tick.
func (s *Server) handleAPIListActions(w http.ResponseWriter, r *http.Request) {
	diskID := r.PathValue("disk_id")
	actions, err := s.db.ListPendingActions(diskID)
	if err != nil {
		s.db.Logger().Error("httpserver: list pending actions", "disk", diskID, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, actions)
}

// actionDoneBody is the collector's smartctl output for the action it just
// ran (see cmd/collector's runPendingActions) — optional; an empty/missing
// body just means "ran, no output captured", not an error, so an older
// collector binary still talking to a newer server keeps working exactly
// as before (no result text, but still correctly marked executed).
type actionDoneBody struct {
	Result string `json:"result"`
}

// handleAPIActionDone is called by the collector after it runs an action,
// so the same action doesn't get re-run on the next poll — and records
// smartctl's own output for it, so a "pending" row that actually already
// ran (successfully or not) is distinguishable in the UI from one still
// genuinely waiting on the collector.
func (s *Server) handleAPIActionDone(w http.ResponseWriter, r *http.Request) {
	actionID, err := strconv.ParseInt(r.PathValue("action_id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid action id", http.StatusBadRequest)
		return
	}
	var body actionDoneBody
	// Body is best-effort/optional (see actionDoneBody's doc comment) — a
	// missing or malformed body isn't a request error, it just means no
	// result text gets recorded. A body that fails to decode (including one
	// with trailing junk after a valid object) is discarded whole, so a
	// partially decoded Result is never recorded.
	if err := decodeStrict(r.Body, &body); err != nil {
		// note: io.EOF is an empty body, which is normal. The body is not logged.
		// why: anything else (too large, not JSON) loses the output for good,
		// as the action is marked executed below.
		if !errors.Is(err, io.EOF) {
			s.db.Logger().Warn("httpserver: action result discarded", "id", actionID, "err", err)
		}
		body = actionDoneBody{}
	}
	if err := s.db.MarkActionExecuted(actionID, time.Now().Unix(), body.Result); err != nil {
		s.db.Logger().Error("httpserver: mark action executed", "id", actionID, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// selfTestProgressUpdate mirrors the collector's lightweight self-test
// progress poll (see cmd/collector's pollSelfTestProgress) — smartctl's
// own live status string + remaining percent, straight from
// ata_smart_data.self_test.status, not a full smartctl report.
type selfTestProgressUpdate struct {
	Status           string `json:"status"`
	RemainingPercent int    `json:"remaining_percent"`
}

// handleAPISelfTestProgress lets the collector push a self-test's live
// status between hourly full polls (see cmd/collector's
// pollSelfTestProgress) — a full -x -j reading only happens hourly, but a
// short/long self-test can start and finish well within that window with
// no visibility in the UI until it's already done, otherwise.
func (s *Server) handleAPISelfTestProgress(w http.ResponseWriter, r *http.Request) {
	diskID := r.PathValue("id")
	disk, ok := s.lookupDisk(w, r, diskID)
	if !ok {
		return
	}
	var upd selfTestProgressUpdate
	if err := decodeStrict(r.Body, &upd); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	if err := s.db.SetLiveSelfTestStatus(disk.ID, upd.Status, upd.RemainingPercent); err != nil {
		s.db.Logger().Error("httpserver: set live self-test status", "disk", diskID, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}
