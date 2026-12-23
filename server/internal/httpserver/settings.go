package httpserver

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"raymontool/internal/lib"
	"raymontool/internal/smartalert"
	"raymontool/internal/store"
)

func (s *Server) loadSettingsViewData() (*settingsView, error) {
	device, err := s.db.GetSetting(store.SettingSmartctlDevice, "auto")
	if err != nil {
		return nil, fmt.Errorf("settings get device: %w", err)
	}
	nocheck, err := s.db.GetSetting(store.SettingSmartctlNocheck, "never")
	if err != nil {
		return nil, fmt.Errorf("settings get nocheck: %w", err)
	}
	thresholds, err := s.db.GetTempThresholds()
	if err != nil {
		return nil, fmt.Errorf("settings get temp thresholds: %w", err)
	}
	retention, err := s.getBackupRetention()
	if err != nil {
		return nil, fmt.Errorf("settings get backup retention: %w", err)
	}
	jsonRetentionDays, err := s.db.GetIntSetting(store.SettingRawJSONRetentionDays, store.DefaultRawJSONRetentionDays)
	if err != nil {
		return nil, fmt.Errorf("settings get json retention: %w", err)
	}
	logRetentionDays, err := s.db.GetIntSetting(store.SettingLogRetentionDays, store.DefaultLogRetentionDays)
	if err != nil {
		return nil, fmt.Errorf("settings get log retention: %w", err)
	}
	readingsRetentionDays, err := s.db.GetIntSetting(store.SettingReadingsRetentionDays, store.DefaultReadingsRetentionDays)
	if err != nil {
		return nil, fmt.Errorf("settings get readings retention: %w", err)
	}
	alertWebhookURL, err := s.db.GetSetting(store.SettingAlertWebhookURL, "")
	if err != nil {
		return nil, fmt.Errorf("settings get alert webhook: %w", err)
	}
	return &settingsView{
		Device:                device,
		Nocheck:               nocheck,
		DeviceOptions:         deviceOptions,
		NocheckOptions:        nocheckOptions,
		Thresholds:            thresholds,
		BackupRetention:       retention,
		JSONRetentionDays:     jsonRetentionDays,
		LogRetentionDays:      logRetentionDays,
		ReadingsRetentionDays: readingsRetentionDays,
		AlertWebhookURL:       alertWebhookURL,
	}, nil
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	data, err := s.loadSettingsViewData()
	if err != nil {
		s.db.Logger().Error("httpserver: load settings", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	data.Title = "settings"
	data.Saved = r.URL.Query().Get("saved") == "1"
	data.PwError = r.URL.Query().Get("pwerror")
	data.PwSaved = r.URL.Query().Get("pwsaved") == "1"
	s.render(w, r, "settings", data)
}

// Values offered by the two retention selects; 0 means unlimited.
var (
	logRetentionOptions      = []string{"0", "1", "7", "15", "30"}
	readingsRetentionOptions = []string{"0", "30", "90", "365"}
)

// overlayForm replaces the stored values in v with the ones the visitor submitted.
//
// note: only values that parse (and, for selects, are offered) are taken; anything else keeps the stored one.
// why: a rejected save or a webhook test re-renders the form and must not discard what was typed.
func overlayForm(v *settingsView, r *http.Request) {
	if s := r.FormValue("smartctl_device"); contains(deviceOptions, s) {
		v.Device = s
	}
	if s := r.FormValue("smartctl_nocheck"); contains(nocheckOptions, s) {
		v.Nocheck = s
	}
	for name, dst := range map[string]*int64{
		"temp_hdd_yellow":          &v.Thresholds.HDDYellow,
		"temp_hdd_red":             &v.Thresholds.HDDRed,
		"temp_nvme_yellow":         &v.Thresholds.NvmeYellow,
		"temp_nvme_red":            &v.Thresholds.NvmeRed,
		"backup_retention_daily":   &v.BackupRetention.Daily,
		"backup_retention_weekly":  &v.BackupRetention.Weekly,
		"backup_retention_monthly": &v.BackupRetention.Monthly,
		"json_retention_days":      &v.JSONRetentionDays,
	} {
		if n, err := strconv.ParseInt(r.FormValue(name), 10, 64); err == nil {
			*dst = n
		}
	}
	// note: retention selects share the save handler's option lists.
	// why: an unoffered value would leave no option selected and the browser would show the first one.
	for name, sel := range map[string]struct {
		options []string
		dst     *int64
	}{
		"log_retention_days":      {logRetentionOptions, &v.LogRetentionDays},
		"readings_retention_days": {readingsRetentionOptions, &v.ReadingsRetentionDays},
	} {
		if s := r.FormValue(name); contains(sel.options, s) {
			*sel.dst, _ = strconv.ParseInt(s, 10, 64)
		}
	}
	if r.PostForm.Has("alert_webhook_url") {
		v.AlertWebhookURL = strings.TrimSpace(r.FormValue("alert_webhook_url"))
	}
}

// renderSubmitted re-renders the settings form with the submitted values.
//
// note: the request is cloned as GET /settings for the page chrome.
// why: the theme and nav links must not point at the POST-only path.
func (s *Server) renderSubmitted(w http.ResponseWriter, r *http.Request, status int, saveError, webhookError string, tested bool) {
	data, err := s.loadSettingsViewData()
	if err != nil {
		s.db.Logger().Error("httpserver: load settings", "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	overlayForm(data, r)
	data.Title, data.SaveError, data.WebhookError, data.WebhookTested = "settings", saveError, webhookError, tested
	page := r.Clone(r.Context())
	page.URL.Path, page.URL.RawQuery = "/settings", ""
	s.renderStatus(w, page, "settings", status, data)
}

// backupRetention bundles the three backup.sh retention counts for the
// settings form/template.
type backupRetention struct {
	Daily, Weekly, Monthly int64
}

func (s *Server) getBackupRetention() (backupRetention, error) {
	var r backupRetention
	var err error
	if r.Daily, err = s.db.GetIntSetting(store.SettingBackupRetentionDaily, store.DefaultBackupRetentionDaily); err != nil {
		return r, err
	}
	if r.Weekly, err = s.db.GetIntSetting(store.SettingBackupRetentionWeekly, store.DefaultBackupRetentionWeekly); err != nil {
		return r, err
	}
	if r.Monthly, err = s.db.GetIntSetting(store.SettingBackupRetentionMonthly, store.DefaultBackupRetentionMonthly); err != nil {
		return r, err
	}
	return r, nil
}

func (s *Server) handleSettingsSave(w http.ResponseWriter, r *http.Request) {
	reject := func(msg string) { s.renderSubmitted(w, r, http.StatusBadRequest, msg, "", false) }
	device := r.FormValue("smartctl_device")
	nocheck := r.FormValue("smartctl_nocheck")

	if !contains(deviceOptions, device) {
		reject("invalid smartctl_device")
		return
	}
	if !contains(nocheckOptions, nocheck) {
		reject("invalid smartctl_nocheck")
		return
	}

	// Temperature thresholds and retention counts: parse as positive
	// integers, and additionally require yellow < red per protocol family
	// — a form typo that sets red below yellow would make the drive
	// permanently show "red" (or never show it), silently.
	hddYellow, err1 := parseBoundedInt(r.FormValue("temp_hdd_yellow"), maxTempC)
	hddRed, err2 := parseBoundedInt(r.FormValue("temp_hdd_red"), maxTempC)
	nvmeYellow, err3 := parseBoundedInt(r.FormValue("temp_nvme_yellow"), maxTempC)
	nvmeRed, err4 := parseBoundedInt(r.FormValue("temp_nvme_red"), maxTempC)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		reject(fmt.Sprintf("temperature thresholds must be whole numbers from 1 to %d", maxTempC))
		return
	}
	if hddYellow >= hddRed || nvmeYellow >= nvmeRed {
		reject("yellow threshold must be lower than red threshold")
		return
	}

	backupDaily, err5 := parseBoundedInt(r.FormValue("backup_retention_daily"), maxRetentionCount)
	backupWeekly, err6 := parseBoundedInt(r.FormValue("backup_retention_weekly"), maxRetentionCount)
	backupMonthly, err7 := parseBoundedInt(r.FormValue("backup_retention_monthly"), maxRetentionCount)
	jsonRetention, err8 := parseBoundedInt(r.FormValue("json_retention_days"), maxRawJSONRetentionDays)
	if err5 != nil || err6 != nil || err7 != nil || err8 != nil {
		reject(fmt.Sprintf("retention values must be whole numbers from 1 to %d", maxRetentionCount))
		return
	}

	// log_retention_days is a fixed select (1/7/15/30/unlimited=0), not a
	// free-form number — whitelist it rather than just requiring "positive
	// integer" like the other retention fields, since 0 has a special
	// meaning here (unlimited) instead of being invalid.
	logRetentionStr := r.FormValue("log_retention_days")
	if !contains(logRetentionOptions, logRetentionStr) {
		reject("invalid log_retention_days")
		return
	}
	logRetention, _ := strconv.ParseInt(logRetentionStr, 10, 64)

	// readings_retention_days: same fixed-select-not-free-form reasoning as
	// log_retention_days above, plus 90/365 since raw readings accumulate
	// far more (hourly, vs a handful of self-tests/errors) and someone
	// wanting "keep readings a year, prune logs after 30 days" is exactly
	// the two-different-windows case SettingReadingsRetentionDays exists for.
	readingsRetentionStr := r.FormValue("readings_retention_days")
	if !contains(readingsRetentionOptions, readingsRetentionStr) {
		reject("invalid readings_retention_days")
		return
	}
	readingsRetention, _ := strconv.ParseInt(readingsRetentionStr, 10, 64)

	// "" disables alerting entirely (see SettingAlertWebhookURL's doc
	// comment) — only validated as a URL when non-empty.
	alertWebhookURL := strings.TrimSpace(r.FormValue("alert_webhook_url"))
	if len(alertWebhookURL) > maxWebhookURLLen {
		reject(fmt.Sprintf("alert webhook URL must be at most %d characters", maxWebhookURLLen))
		return
	}
	if alertWebhookURL != "" {
		if err := smartalert.ValidateURL(alertWebhookURL); err != nil {
			reject("alert webhook URL must be a valid public-facing http(s) URL (loopback, link-local and metadata addresses are refused)")
			return
		}
	}

	allSettings := map[string]string{
		store.SettingSmartctlDevice:         device,
		store.SettingSmartctlNocheck:        nocheck,
		store.SettingAlertWebhookURL:        alertWebhookURL,
		store.SettingTempHDDYellow:          strconv.FormatInt(hddYellow, 10),
		store.SettingTempHDDRed:             strconv.FormatInt(hddRed, 10),
		store.SettingTempNvmeYellow:         strconv.FormatInt(nvmeYellow, 10),
		store.SettingTempNvmeRed:            strconv.FormatInt(nvmeRed, 10),
		store.SettingBackupRetentionDaily:   strconv.FormatInt(backupDaily, 10),
		store.SettingBackupRetentionWeekly:  strconv.FormatInt(backupWeekly, 10),
		store.SettingBackupRetentionMonthly: strconv.FormatInt(backupMonthly, 10),
		store.SettingRawJSONRetentionDays:   strconv.FormatInt(jsonRetention, 10),
		store.SettingLogRetentionDays:       strconv.FormatInt(logRetention, 10),
		store.SettingReadingsRetentionDays:  strconv.FormatInt(readingsRetention, 10),
	}

	for key, val := range allSettings {
		if err := s.db.SetSetting(key, val); err != nil {
			s.db.Logger().Error("httpserver: save setting", "key", key, "err", err)
			lib.Fail(w, r, err, http.StatusInternalServerError)
			return
		}
	}
	// Post/Redirect/Get: redirect after a successful save so a browser
	// refresh re-fetches the page instead of resubmitting the form.
	http.Redirect(w, r, "/settings?saved=1", http.StatusSeeOther)
}

func (s *Server) handleTestWebhook(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		lib.Fail(w, r, err, http.StatusBadRequest)
		return
	}
	rawURL := strings.TrimSpace(r.FormValue("alert_webhook_url"))
	var err error
	if rawURL == "" {
		err = errors.New("enter a webhook URL first")
	} else if err = smartalert.ValidateURL(rawURL); err == nil {
		err = smartalert.SendTest(r.Context(), rawURL)
	}
	if err != nil {
		// note: smartalert's errors never carry the URL, whose path is the token.
		s.db.Logger().Warn("httpserver: webhook test failed", "err", err)
		s.renderSubmitted(w, r, http.StatusOK, "", err.Error(), false)
		return
	}
	s.renderSubmitted(w, r, http.StatusOK, "", "", true)
}

// Upper bounds for the free-form numeric settings.
//
// note: maxRawJSONRetentionDays equals the collector's own clamp (1..3650).
// why: an unbounded value (1e15, MaxInt64) overflows the retention cutoff
// arithmetic or silently disables pruning; ten years is already far beyond
// any sensible SMART history, and temperatures above 150 C are not physical.
const (
	maxRawJSONRetentionDays = 3650
	maxRetentionCount       = 3650
	maxTempC                = 150
	// maxWebhookURLLen caps the stored webhook URL.
	// note: 2048 bytes, the de-facto URL length limit browsers/proxies accept.
	// why: the value is stored, re-rendered into every settings page and dialed; an unbounded
	// string (up to the 64KB body cap) is never a real webhook URL.
	maxWebhookURLLen = 2048
)

// parseBoundedInt parses s as a whole number in 1..max.
//
// note: whitelist, not sanitise: anything else (0, negative, non-numeric,
// out of range) is an error.
// why: replaces the unbounded parsePositiveInt.
func parseBoundedInt(s string, max int64) (int64, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || n > max {
		return 0, fmt.Errorf("invalid whole number in 1..%d: %q", max, s)
	}
	return n, nil
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
