package httpserver

import (
	"cmp"
	"slices"
	"strconv"
	"time"

	"raymontool/internal/store"
)

// maxSparkBars caps how many readings one chart (and its data table) shows.
//
// note: the latest maxSparkBars readings are kept; Sparkline.Total/Capped let
// the template say that older readings were left out.
// why: at the 280px chart width, more than ~90 bars would need sub-pixel
// widths (the 1px floor would overflow the viewBox and clip the newest bars),
// and the data table would become an unusably long list.
const maxSparkBars = 90

// noDataText is the table cell for a reading that did not report the metric.
// why: a gap must read as "no data", never as 0 (a fake drop to zero would
// look like a healthy counter reset).
const noDataText = "no data"

// point is one plotted reading: its raw attribute value plus when it was
// collected, so each bar can carry a hover tooltip and a data-table row with
// the actual date instead of just a bare number.
//
// note: Missing marks a reading that exists but did not report this metric;
// V is meaningless then.
type point struct {
	V       int64
	At      int64 // unix seconds
	Missing bool
}

// Sparkline represents pre-computed geometric data for rendering an inline
// trend chart natively in html/template without dynamic HTML type-casting.
//
// note: Last/Min/Max cover only readings that reported a value; Rows is the
// same data as Bars but newest first, as text, for the accessible data table.
type Sparkline struct {
	HasData bool
	Title   string
	Unit    string
	Trend   string // "rising", "falling" or "flat": the words behind the bar color
	Last    int64
	Min     int64
	Max     int64
	W       int
	H       int
	Total   int  // readings available before the cap
	Capped  bool // true when Total > len(Bars)
	Bars    []SparklineBar
	Rows    []SparklineRow
}

// SparklineBar is the geometric coordinates and metadata for a single bar.
// A Missing bar keeps its slot (so time spacing is honest) but draws nothing.
type SparklineBar struct {
	X       float64
	Y       float64
	W       float64
	H       float64
	SlotW   float64
	SlotH   int
	V       int64
	Missing bool
	When    string
	Color   string
}

// SparklineRow is one data-table row: when, and the value as text.
type SparklineRow struct {
	When    string
	Value   string
	Missing bool
}

// sparkline lays out points (oldest first) as bars and builds the matching
// text rows.
//
// note: returns HasData=false when there is no point that reported a value.
// why: an all-gap series has nothing to plot; the empty state is clearer
// than a chart of nothing.
func sparkline(points []point, title, unit string, w, h int) Sparkline {
	total := len(points)
	if total > maxSparkBars {
		points = points[total-maxSparkBars:]
	}

	first, last := -1, -1
	var min, max int64
	for i, p := range points {
		if p.Missing {
			continue
		}
		if first < 0 {
			first, min, max = i, p.V, p.V
		}
		last = i
		if p.V < min {
			min = p.V
		}
		if p.V > max {
			max = p.V
		}
	}
	if first < 0 {
		return Sparkline{HasData: false}
	}
	span := max - min

	// Rising trend on a wear/error counter is usually bad news; a flat or
	// falling trend (or a metric like temperature that naturally
	// fluctuates) stays the neutral accent color. The color is never the only
	// signal: Trend carries the same fact as words.
	color := "var(--accent-dim)"
	trend := "flat"
	// note: two plain ifs, not a switch with expression cases (exclusive by construction).
	// why: Go's coverage tool does not instrument case expressions.
	if points[last].V > points[first].V {
		trend = "rising"
		if span > 0 {
			color = "var(--led-amber)"
		}
	}
	if points[last].V < points[first].V {
		trend = "falling"
	}

	const barGap = 2
	n := len(points)
	barW := (float64(w) - float64(barGap*(n-1))) / float64(n)
	if barW < 1 {
		barW = 1
	}

	bars := make([]SparklineBar, 0, n)
	rows := make([]SparklineRow, 0, n)
	for i, p := range points {
		var barH float64
		if span == 0 {
			barH = float64(h) * 0.15 // flat series: show a consistent low baseline
		} else {
			barH = (float64(p.V-min) / float64(span)) * float64(h)
		}
		if barH < 2 {
			barH = 2
		}
		slotW := barW + barGap
		when := time.Unix(p.At, 0).UTC().Format("2006-01-02 15:04 UTC")

		bars = append(bars, SparklineBar{
			X:       float64(i) * slotW,
			Y:       float64(h) - barH,
			W:       barW,
			H:       barH,
			SlotW:   slotW,
			SlotH:   h,
			V:       p.V,
			Missing: p.Missing,
			When:    when,
			Color:   color,
		})
		// Rows run newest first (prepend order): the latest value is what a
		// reader wants first, and it matches every other log list in the UI.
		value := noDataText
		if !p.Missing {
			value = strconv.FormatInt(p.V, 10)
		}
		rows = append(rows, SparklineRow{When: when, Value: value, Missing: p.Missing})
	}
	slices.Reverse(rows)

	return Sparkline{
		HasData: true,
		Title:   title,
		Unit:    unit,
		Trend:   trend,
		Last:    points[last].V,
		Min:     min,
		Max:     max,
		W:       w,
		H:       h,
		Total:   total,
		Capped:  total > len(points),
		Bars:    bars,
		Rows:    rows,
	}
}

// markRed colors the bars of a temperature chart that reach the disk's
// configured red threshold.
func (s *Sparkline) markRed(d *store.DiskSummary) {
	for i, bar := range s.Bars {
		if !bar.Missing && store.TempLevel(d.Protocol, bar.V, d.Thresholds) == "red" {
			s.Bars[i].Color = "var(--led-red)"
		}
	}
}

// attrSeries extracts one attribute's raw values across a set of readings,
// oldest first — the input to sparkline(). Readings that lack the attribute
// stay in the series as Missing points rather than being zero-filled or
// dropped, so a gap in reporting shows as "no data" and keeps its time slot.
//
// note: readings arrive newest first from ListReadings; the result is sorted
// ascending by time (stable) so the chart's last bar really is the latest
// reading. Returns nil when no reading reported the attribute.
// why: the chart used to be fed newest-first, which put "latest" and the
// rising/falling color on the oldest reading.
func attrSeries(readings []store.ReadingRow, attrID int) []point {
	out := make([]point, 0, len(readings))
	seen := false
	for _, r := range readings {
		v, ok := r.Attrs[attrID]
		seen = seen || ok
		out = append(out, point{V: v, At: r.CollectedAt, Missing: !ok})
	}
	if !seen {
		return nil
	}
	slices.SortStableFunc(out, func(a, b point) int { return cmp.Compare(a.At, b.At) })
	return out
}
