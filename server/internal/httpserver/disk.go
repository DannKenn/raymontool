package httpserver

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"raymontool/internal/lib"
	"raymontool/internal/store"
)

func (s *Server) loadDiskViewData(disk *store.DiskSummary, r *http.Request) (*diskView, error) {
	readings, err := s.db.ListReadings(disk.ID, 100, 0)
	if err != nil {
		return nil, fmt.Errorf("list readings: %w", err)
	}
	chronological := make([]store.ReadingRow, len(readings))
	for i, rr := range readings {
		chronological[len(readings)-1-i] = rr
	}
	readings = chronological
	attrs, err := s.db.ListLatestAttributes(disk.ID)
	if err != nil {
		return nil, fmt.Errorf("list latest attributes: %w", err)
	}
	pendingActions, err := s.db.ListPendingActions(disk.DiskID)
	if err != nil {
		return nil, fmt.Errorf("list pending actions: %w", err)
	}
	sctTemp, err := s.db.GetLatestSCTTemp(disk.ID)
	if err != nil {
		return nil, fmt.Errorf("get latest sct temp: %w", err)
	}
	if space, err := fetchCollectorDiskSpace(r.Context()); err != nil {
		s.db.Logger().Warn("httpserver: fetch collector disk space", "err", err)
	} else if sp, ok := space[disk.DiskID]; ok {
		free, total := sp.FreeBytes, sp.TotalBytes
		disk.FreeBytes, disk.TotalBytes = &free, &total
	} else {
		disk.NoFilesystem = true
	}
	return &diskView{
		pageView: pageView{Title: disk.DiskID},
		Disk:     disk, Readings: readings, Attributes: attrs,
		PendingCount: len(pendingActions), KPIs: computeKPIs(disk, attrs), SCTTemp: sctTemp,
	}, nil
}

func (s *Server) handleDisk(w http.ResponseWriter, r *http.Request) {
	diskID := r.PathValue("id")
	disk, ok := s.lookupDisk(w, r, diskID)
	if !ok {
		return
	}
	data, err := s.loadDiskViewData(disk, r)
	if err != nil {
		s.db.Logger().Error("httpserver: load disk data", "disk", diskID, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return
	}
	s.render(w, r, "disk", data)
}

// diskKPIs is the four stat cards at the top of the disk page — computed
// once here from data already fetched for the attributes table, rather
// than duplicated attr-lookup logic scattered through the template.
type diskKPIs struct {
	HealthClass, HealthLabel, HealthSub string
	PowerOnHours                        int64
	PowerOnYears                        float64
	TempC                               *int64
	TempClass, TempLabel                string
	FourthLabel                         string
	FourthValue                         int64
	FourthClass                         string
	FourthSub                           string
}

func computeKPIs(disk *store.DiskSummary, attrs []store.LatestAttribute) diskKPIs {
	byID := map[int]store.LatestAttribute{}
	for _, a := range attrs {
		byID[a.AttrID] = a
	}

	k := diskKPIs{HealthClass: "ok", HealthLabel: "Good", HealthSub: "No critical failures"}
	switch {
	case !disk.HasReading:
		// note: no reading means no verdict, not a failed one.
		// why: LatestSmartPassed is false by zero value; reporting "Failed" raises a false alarm.
		k.HealthClass, k.HealthLabel, k.HealthSub = "na", "No data", "No readings yet"
	case disk.LatestSmartUnknown:
		k.HealthClass, k.HealthLabel, k.HealthSub = "na", "Unknown", "Drive reported no SMART verdict"
	case !disk.LatestSmartPassed:
		k.HealthClass, k.HealthLabel, k.HealthSub = "bad", "Failed", "SMART reports a critical failure"
	}

	if poh, ok := byID[store.AttrPowerOnHours]; ok {
		k.PowerOnHours = poh.Value
		k.PowerOnYears = float64(poh.Value) / (24 * 365)
	}

	k.TempC = disk.LatestTempCelsius
	if disk.LatestTempCelsius != nil {
		switch disk.TempClass() {
		case "temp-red":
			k.TempClass, k.TempLabel = "bad", "Critical — cooling recommended"
		case "temp-yellow":
			k.TempClass, k.TempLabel = "warn", "Elevated — monitor"
		default:
			k.TempClass, k.TempLabel = "ok", "Normal range"
		}
	}

	// Fourth card: percentage used (NVMe, already normalized) / SSD life
	// remaining (ATA/SATA SSD, via ssdLifeRemaining's vendor attribute
	// mapping — NVMe has always had this, ATA SSDs never did until now) /
	// reallocated sectors (HDD — SSD wear metrics don't apply).
	//
	// note: if-chain, not a switch with expression cases.
	// why: Go's coverage tool does not instrument case expressions, so their
	// mutants would be reported as not covered.
	if disk.Protocol == "NVMe" {
		if pu, ok := byID[store.AttrNvmePercentageUsed]; ok {
			k.FourthLabel, k.FourthValue, k.FourthSub = "Percentage Used", pu.Value, "SSD wear indicator"
			k.FourthClass = "ok"
			if pu.Value >= 90 {
				k.FourthClass = "bad"
			} else if pu.Value >= 70 {
				k.FourthClass = "warn"
			}
		}
		return k
	}
	if disk.IsSSD() {
		if remaining, ok := ssdLifeRemaining(byID); ok {
			k.FourthLabel, k.FourthValue, k.FourthSub = "SSD Life Remaining", remaining, "% of rated write endurance left"
			k.FourthClass = "ok"
			if remaining <= 10 {
				k.FourthClass = "bad"
			} else if remaining <= 30 {
				k.FourthClass = "warn"
			}
			return k
		}
	}
	// HDD, or an SSD without a life attribute.
	if realloc, ok := byID[store.AttrReallocatedSectors]; ok {
		setReallocatedCard(realloc, byID, &k)
	}

	return k
}

func setReallocatedCard(realloc store.LatestAttribute, byID map[int]store.LatestAttribute, k *diskKPIs) {
	k.FourthLabel, k.FourthValue = "Reallocated Sectors", realloc.Value
	k.FourthSub = "Reallocated sectors"
	if pending, ok := byID[store.AttrPendingSectors]; ok && pending.Value > 0 {
		k.FourthSub = fmt.Sprintf("%s reallocated · %s pending", formatCommaInt(realloc.Value), formatCommaInt(pending.Value))
		k.FourthClass = "warn"
	} else if realloc.Value > 0 {
		k.FourthClass = "warn"
	} else {
		k.FourthClass = "ok"
	}
}

// ssdLifeRemainingAttrs are the ATA SMART attribute IDs whose NORMALIZED
// value (not raw) already represents "% of rated write endurance left,"
// in the order preferred when more than one is present — no single ID is
// universal across SSD vendors, unlike NVMe's dedicated PercentageUsed
// field. 231 SSD_Life_Left (Samsung/Micron/Crucial and others), 233
// Media_Wearout_Indicator (Intel), 202 Percent_Lifetime_Remain (SanDisk/
// WD), 177 Wear_Leveling_Count (Samsung, on models that don't use 231).
var ssdLifeRemainingAttrs = []int{231, 233, 202, 177}

// ssdLifeRemaining finds the first present, semantically-known "remaining
// life" attribute for an ATA/SATA SSD and returns its normalized value —
// the previously-missing SATA counterpart to NVMe's PercentageUsed. false
// if none of the known IDs are present (an unrecognized/newer vendor
// scheme, or the drive simply doesn't report one).
func ssdLifeRemaining(byID map[int]store.LatestAttribute) (int64, bool) {
	for _, id := range ssdLifeRemainingAttrs {
		if a, ok := byID[id]; ok && a.Normalized.Valid {
			return a.Normalized.Int64, true
		}
	}
	return 0, false
}

// lookupDisk resolves a disk by its by-id name for handlers, writing a 404
// on sql.ErrNoRows and a 500 (logged) on any other DB error — a DB I/O
// error must never come back to the client looking like "disk not found".
func (s *Server) lookupDisk(w http.ResponseWriter, r *http.Request, diskID string) (*store.DiskSummary, bool) {
	disk, err := s.db.GetDisk(diskID)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return nil, false
	}
	if err != nil {
		s.db.Logger().Error("httpserver: get disk", "id", diskID, "err", err)
		lib.Fail(w, r, err, http.StatusInternalServerError)
		return nil, false
	}
	return disk, true
}
