// Package smart parses `smartctl -x -j` output into the shapes raymontool
// stores. Only the fields we actually persist are decoded — smartctl's JSON
// carries far more (self-test logs, NVMe fields, etc.) that we ignore.
package smart

import (
	"encoding/json"
	"fmt"
	"strings"
)

// note: limits on what is stored from one document.
// why: a remote agent's JSON is not trusted to be smartctl's; real tables have
// at most a few dozen rows and texts a few dozen bytes.
const (
	maxTableRows = 256
	maxMessages  = 32
	maxTextBytes = 256
)

// Status is smartctl's overall health verdict: passed, failed or unknown.
//
// note: Unknown wins over Passed; Passed is false whenever Unknown is true.
// why: smartctl omits smart_status for drives (or runs) that give no verdict,
// and reading that absence as "failed" sent false alerts.
type Status struct {
	Passed  bool
	Unknown bool
}

// UnmarshalJSON decodes smart_status; a missing or null "passed" is unknown.
//
// note: an absent smart_status key never reaches this method; Parse presets
// Unknown for that case.
func (s *Status) UnmarshalJSON(data []byte) error {
	var wire struct {
		Passed *bool `json:"passed"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		// note: %w keeps the decode error inspectable by Parse's caller.
		return fmt.Errorf("smart_status: %w", err)
	}
	s.Unknown = wire.Passed == nil
	s.Passed = wire.Passed != nil && *wire.Passed
	return nil
}

// Report is the subset of `smartctl -x -j` output raymontool cares about.
type Report struct {
	Device struct {
		Name     string `json:"name"`
		Protocol string `json:"protocol"` // "ATA", "SCSI", or "NVMe" — used to pick temperature thresholds
	} `json:"device"`
	// ModelName is filled by Parse from the SCSI fields below for a SCSI/SAS
	// disk, which has no model_name.
	ModelName       string `json:"model_name"`
	ScsiModelName   string `json:"scsi_model_name"`
	ScsiVendor      string `json:"scsi_vendor"`
	ScsiProduct     string `json:"scsi_product"`
	SerialNumber    string `json:"serial_number"`
	FirmwareVersion string `json:"firmware_version"`
	RotationRate    int    `json:"rotation_rate"` // 0 = SSD/non-rotational, >0 = RPM (HDD)
	FormFactor      struct {
		Name string `json:"name"`
	} `json:"form_factor"`
	// InterfaceSpeed (ATA/SATA only) — Current < Max means this disk is
	// linked slower than it's capable of, a real diagnostic signal (bad
	// cable/backplane/controller fallback) that's otherwise invisible.
	// nil for NVMe/SCSI, which have no equivalent concept.
	InterfaceSpeed *struct {
		Current struct {
			String string `json:"string"`
		} `json:"current"`
		Max struct {
			String string `json:"string"`
		} `json:"max"`
	} `json:"interface_speed"`
	UserCapacity struct {
		Bytes int64 `json:"bytes"`
	} `json:"user_capacity"`
	LocalTime struct {
		TimeT int64 `json:"time_t"`
	} `json:"local_time"`
	SmartStatus        Status `json:"smart_status"`
	AtaSmartAttributes struct {
		Table []Attribute `json:"table"`
	} `json:"ata_smart_attributes"`

	// NVMe drives report health via a flat log object instead of the ATA
	// attribute table — confirmed live against a Netac NVMe SSD, whose
	// ata_smart_attributes.table is simply absent from its JSON.
	NvmeSmartHealthInformationLog *NvmeSmartLog `json:"nvme_smart_health_information_log"`

	// Self-test history — confirmed live against the WD180EDGZ: smartctl
	// nests ATA self-tests under .extended (or .standard on older drives
	// without the extended log), each with a `type`/`status`/`lifetime_hours`.
	AtaSmartSelfTestLog *struct {
		Standard *SelfTestLog `json:"standard"`
		Extended *SelfTestLog `json:"extended"`
	} `json:"ata_smart_self_test_log"`
	NvmeSelfTestLog *NvmeSelfTestLog `json:"nvme_self_test_log"`

	// AtaSmartData.SelfTest.Status is the drive's LIVE self-test progress
	// ("in progress, 90% remaining") — a completely different field from
	// AtaSmartSelfTestLog above, which only ever gets a row once a test
	// finishes/aborts. Confirmed live: a genuinely running test showed
	// nothing at all in the self-test LOG table, only here. Present in
	// `smartctl -x -j` (full pass) AND the cheap `smartctl -c -j`
	// (capabilities-only) the collector's lightweight poll uses — NOT
	// present in `smartctl -l selftest -j`, which is what that poll used
	// before and is exactly why this was never visible.
	AtaSmartData *struct {
		SelfTest *struct {
			Status struct {
				String           string `json:"string"`
				RemainingPercent int    `json:"remaining_percent"`
			} `json:"status"`
		} `json:"self_test"`
	} `json:"ata_smart_data"`

	// Error history — confirmed live (WD180EDGZ currently reports 0 errors,
	// but the shape is standard smartctl output regardless of count).
	AtaSmartErrorLog *struct {
		Summary *struct {
			Count int             `json:"count"`
			Table []AtaErrorEntry `json:"table"`
		} `json:"summary"`
	} `json:"ata_smart_error_log"`
	NvmeErrorInformationLog *struct {
		Table []NvmeErrorEntry `json:"table"`
	} `json:"nvme_error_information_log"`

	// ATA Security feature set state — comes free with -x, no extra
	// smartctl invocation needed. nil when the drive doesn't support the
	// ATA Security feature at all (most NVMe/SCSI, and some older/USB-
	// bridged ATA drives that don't expose it through the bridge).
	AtaSecurity *struct {
		State   int    `json:"state"`
		String  string `json:"string"`
		Enabled bool   `json:"enabled"`
		Locked  bool   `json:"locked"`
		Frozen  bool   `json:"frozen"`
	} `json:"ata_security"`

	// SCT Error Recovery Control — only present when the collector adds
	// `-l scterc` to its smartctl invocation (see cmd/collector's
	// collectOne). Matters for RAID members: if a drive's own error
	// recovery timeout exceeds the RAID controller's command timeout, the
	// controller can kick the drive out of the array on an otherwise
	// recoverable read error. nil when unsupported (most consumer drives)
	// or when the collector didn't request this log.
	AtaSctErc *struct {
		Read *struct {
			Enabled     bool `json:"enabled"`
			Deciseconds int  `json:"deciseconds"`
		} `json:"read"`
		Write *struct {
			Enabled     bool `json:"enabled"`
			Deciseconds int  `json:"deciseconds"`
		} `json:"write"`
	} `json:"ata_sct_erc"`

	// SCT temperature history — only present when the collector adds
	// `-l scttemp`. A drive-internal log sampled more finely than this
	// app's own hourly poll, so a short thermal spike between two hourly
	// readings still shows up in min/max here even though the regular
	// attribute-194 sparkline missed it entirely.
	//
	// smartctl's real JSON has no min/max/average fields at all here (an
	// earlier version of this struct assumed there were, and silently got
	// zero values for all three every time — confirmed live, the UI showed
	// "0°C / 0°C / 0°C" instead of real numbers or "no data"). The actual
	// data is Table: one raw Celsius reading per sampling interval, oldest
	// to newest in a circular buffer; min/max/average get computed from it
	// in store.go's insertSCTTempReading instead.
	AtaSctTemperatureHistory *struct {
		Table []int `json:"table"`
	} `json:"ata_sct_temperature_history"`

	// Present when smartctl itself hit trouble (e.g. USB bridge blocked a
	// command). We keep it so the caller can log it even on a "successful"
	// parse — a report can have smartctl messages and still contain usable
	// attribute data.
	Smartctl struct {
		Messages []struct {
			String   string `json:"string"`
			Severity string `json:"severity"`
		} `json:"messages"`
		ExitStatus int `json:"exit_status"`
	} `json:"smartctl"`
}

// LiveSelfTest returns what the drive says about its self-test right now, from
// ata_smart_data (ATA) or the NVMe self-test log. ok is false when the report
// carries neither, so a stored status must be left as it is.
//
// note: ATA reports percent remaining, NVMe percent done; both come out as remaining.
// why: an idle drive still reports ok with 0 remaining, which is what clears a finished test.
func (r *Report) LiveSelfTest() (status string, remainingPercent int, ok bool) {
	if data := r.AtaSmartData; data != nil && data.SelfTest != nil {
		return data.SelfTest.Status.String, data.SelfTest.Status.RemainingPercent, true
	}
	if log := r.NvmeSelfTestLog; log != nil && log.CurrentSelfTestOperation != nil {
		op := log.CurrentSelfTestOperation
		if op.Value != 0 {
			// note: clamped; the drive's 7-bit percent field can exceed 100.
			remainingPercent = max(0, 100-log.CurrentSelfTestCompletionPercent)
		}
		return op.String, remainingPercent, true
	}
	return "", 0, false
}

// Attribute is one row of the ata_smart_attributes.table array.
type Attribute struct {
	ID     int    `json:"id"`
	Name   string `json:"name"` // "Unknown_Attribute" when smartctl has no DB entry for this ID/model
	Value  int    `json:"value"`
	Worst  int    `json:"worst"`
	Thresh int    `json:"thresh"`
	// WhenFailed is smartctl's direct failure signal: "" (never failed),
	// "now" (failing now), or "past" (failed at some point). This is a much
	// more direct "is this attribute bad" answer than comparing raw value
	// to threshold by hand.
	WhenFailed string `json:"when_failed"`
	Flags      struct {
		Prefailure bool `json:"prefailure"` // true = pre-failure attribute (SMART predicts failure), false = "old age"/informational
	} `json:"flags"`
	Raw RawVal `json:"raw"`
}

// SelfTestLog is one smartctl self-test log (standard or extended).
type SelfTestLog struct {
	Table []AtaSelfTestEntry `json:"table"`
	Count int                `json:"count"`
}

// AtaSelfTestEntry is one row of an ATA self-test log.
type AtaSelfTestEntry struct {
	Type struct {
		String string `json:"string"` // "Short offline", "Extended offline", "Conveyance offline", ...
	} `json:"type"`
	Status struct {
		String           string `json:"string"` // "Completed without error", "Aborted by host", "Failed ...", ...
		Passed           bool   `json:"passed"`
		RemainingPercent int    `json:"remaining_percent"`
	} `json:"status"`
	LifetimeHours int64 `json:"lifetime_hours"`
	// Pointer, not a plain int64: LBA 0 is a legitimate failing sector
	// address, indistinguishable from "absent" if this were a bare int64
	// defaulting to its zero value on decode. `omitempty` only affects our
	// own encoding of this struct (which nothing does) — json.Unmarshal
	// ignores it entirely, so it does nothing for decoding smartctl's JSON;
	// the pointer is what actually preserves "the key was absent".
	LBA *int64 `json:"lba"`
}

// NvmeSelfTestLog is smartctl's nvme_self_test_log object.
type NvmeSelfTestLog struct {
	// CurrentSelfTestOperation is the drive's LIVE self-test state; Value 0 means
	// nothing is running. nil when smartctl did not report it.
	CurrentSelfTestOperation *struct {
		Value  int    `json:"value"`
		String string `json:"string"`
	} `json:"current_self_test_operation"`
	// Percent DONE (not remaining), only present while a test runs.
	CurrentSelfTestCompletionPercent int                 `json:"current_self_test_completion_percent"`
	Table                            []NvmeSelfTestEntry `json:"table"`
}

// NvmeSelfTestEntry is one row of an NVMe self-test log.
type NvmeSelfTestEntry struct {
	SelfTestCode struct {
		String string `json:"string"`
	} `json:"self_test_code"`
	SelfTestResult struct {
		String string `json:"string"`
	} `json:"self_test_result"`
	PowerOnHours int64 `json:"power_on_hours"`
}

// AtaErrorEntry is one row of the ATA error log summary table.
type AtaErrorEntry struct {
	ErrorNumber          int   `json:"error_number"`
	LifetimeHours        int64 `json:"lifetime_hours"`
	CommandsPriorToError []struct {
		Command struct {
			Value  int    `json:"value"`
			String string `json:"string"`
		} `json:"command"`
	} `json:"commands_prior_to_error"`
	ErrorDescription struct {
		String string `json:"string"`
	} `json:"error_description"`
}

// NvmeErrorEntry is one row of the NVMe error information log.
type NvmeErrorEntry struct {
	ErrorCount  int64 `json:"error_count"`
	StatusField struct {
		String string `json:"string"`
	} `json:"status_field"`
}

// NvmeSmartLog is smartctl's nvme_smart_health_information_log object.
type NvmeSmartLog struct {
	CriticalWarning         int64 `json:"critical_warning"`
	Temperature             int64 `json:"temperature"`
	AvailableSpare          int64 `json:"available_spare"`
	AvailableSpareThreshold int64 `json:"available_spare_threshold"`
	PercentageUsed          int64 `json:"percentage_used"`
	DataUnitsRead           int64 `json:"data_units_read"`
	DataUnitsWritten        int64 `json:"data_units_written"`
	HostReads               int64 `json:"host_reads"`
	HostWrites              int64 `json:"host_writes"`
	ControllerBusyTime      int64 `json:"controller_busy_time"`
	PowerCycles             int64 `json:"power_cycles"`
	PowerOnHours            int64 `json:"power_on_hours"`
	UnsafeShutdowns         int64 `json:"unsafe_shutdowns"`
	MediaErrors             int64 `json:"media_errors"`
	NumErrLogEntries        int64 `json:"num_err_log_entries"`
	WarningTempTime         int64 `json:"warning_temp_time"`
	CriticalCompTime        int64 `json:"critical_comp_time"`
	// Extra per-sensor temperatures beyond the primary composite reading —
	// present on drives with multiple thermal sensors (e.g. some Kingston
	// NVMe SSDs report a "Temperature Sensor 2"). Absent entirely on drives
	// with only the one composite sensor, so this must stay optional.
	TemperatureSensors []int64 `json:"temperature_sensors"`
}

// RawVal handles smartctl's raw value object: {"value": N, "string": "..."}.
// The numeric "value" is what we store; "string" carries human formatting
// (e.g. temperature as "34 (Min/Max 19/48)") that we don't need for storage.
type RawVal struct {
	Value int64 `json:"value"`
}

// Parse decodes one smartctl -x -j snapshot.
func Parse(data []byte) (*Report, error) {
	// note: unknown until the document says otherwise.
	// why: decoding leaves an absent key untouched.
	r := Report{SmartStatus: Status{Unknown: true}}
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("smart: parse json: %w", err)
	}
	if r.ModelName == "" {
		r.ModelName = r.ScsiModelName
	}
	// note: a vendor alone names no model, so such a document stays unidentified.
	if r.ModelName == "" && r.ScsiProduct != "" {
		r.ModelName = strings.TrimSpace(r.ScsiVendor + " " + r.ScsiProduct)
	}
	r.limit()
	return &r, nil
}

// cut shortens texts to maxTextBytes, without leaving half a rune.
func cut(texts ...*string) {
	for _, s := range texts {
		// note: ToValidUTF8 returns an already valid string without copying.
		*s = strings.ToValidUTF8((*s)[:min(len(*s), maxTextBytes)], "")
	}
}

// limit caps the row counts and text lengths of everything that is stored.
func (r *Report) limit() {
	cut(&r.ModelName, &r.SerialNumber, &r.FirmwareVersion, &r.Device.Name, &r.Device.Protocol, &r.FormFactor.Name)
	if s := r.InterfaceSpeed; s != nil {
		cut(&s.Current.String, &s.Max.String)
	}
	if s := r.AtaSecurity; s != nil {
		cut(&s.String)
	}
	r.AtaSmartAttributes.Table = r.AtaSmartAttributes.Table[:min(len(r.AtaSmartAttributes.Table), maxTableRows)]
	for i := range r.AtaSmartAttributes.Table {
		a := &r.AtaSmartAttributes.Table[i]
		cut(&a.Name, &a.WhenFailed)
	}
	r.Smartctl.Messages = r.Smartctl.Messages[:min(len(r.Smartctl.Messages), maxMessages)]
	for i := range r.Smartctl.Messages {
		cut(&r.Smartctl.Messages[i].String, &r.Smartctl.Messages[i].Severity)
	}
	r.limitSelfTests()
	r.limitErrorLogs()
	if nv := r.NvmeSmartHealthInformationLog; nv != nil {
		nv.TemperatureSensors = nv.TemperatureSensors[:min(len(nv.TemperatureSensors), maxTableRows)]
	}
}

func (r *Report) limitSelfTests() {
	if log := r.AtaSmartSelfTestLog; log != nil {
		for _, table := range []*SelfTestLog{log.Standard, log.Extended} {
			if table == nil {
				continue
			}
			table.Table = table.Table[:min(len(table.Table), maxTableRows)]
			for i := range table.Table {
				cut(&table.Table[i].Type.String, &table.Table[i].Status.String)
			}
		}
	}
	if log := r.NvmeSelfTestLog; log != nil {
		log.Table = log.Table[:min(len(log.Table), maxTableRows)]
		for i := range log.Table {
			cut(&log.Table[i].SelfTestCode.String, &log.Table[i].SelfTestResult.String)
		}
		if op := log.CurrentSelfTestOperation; op != nil {
			cut(&op.String)
		}
	}
	if data := r.AtaSmartData; data != nil && data.SelfTest != nil {
		cut(&data.SelfTest.Status.String)
	}
}

func (r *Report) limitErrorLogs() {
	if log := r.AtaSmartErrorLog; log != nil && log.Summary != nil {
		log.Summary.Table = log.Summary.Table[:min(len(log.Summary.Table), maxTableRows)]
		for i := range log.Summary.Table {
			cut(&log.Summary.Table[i].ErrorDescription.String)
		}
	}
	if log := r.NvmeErrorInformationLog; log != nil {
		log.Table = log.Table[:min(len(log.Table), maxTableRows)]
		for i := range log.Table {
			cut(&log.Table[i].StatusField.String)
		}
	}
}
