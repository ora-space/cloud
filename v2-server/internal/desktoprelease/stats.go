package desktoprelease

import (
	"slices"
	"time"
)

// StatsRanges are the periods active-user statistics are drawn over, in hours.
var StatsRanges = map[string]int{"24h": 24, "7d": 24 * 7, "30d": 24 * 30}

// Checkin is one install's check for updates in one hour, with the last version it reported then.
type Checkin struct {
	Hour    time.Time
	Install string
	Version string
}

// StatsHour is one point of the hourly series.
type StatsHour struct {
	At time.Time `json:"at"`
	// Active counts installs that checked in the 24 hours up to and including this hour.
	Active int `json:"active"`
	// Checked counts installs that checked during this hour.
	Checked int `json:"checked"`
}

// StatsNow is the headline numbers at the current hour.
type StatsNow struct {
	Active int `json:"active"`
	// ActiveYesterday is Active 24 hours earlier, null until the check-ins kept cover that whole
	// 24-hour window (the oldest is at most 47 hours before the current hour).
	ActiveYesterday *int `json:"activeYesterday"`
	Week            int  `json:"week"`
	ThisHour        int  `json:"thisHour"`
}

// VersionCount is how many installs reported a version.
type VersionCount struct {
	Version string `json:"version"`
	Active  int    `json:"active"`
}

// Stats are the active-user statistics.
type Stats struct {
	Range   string      `json:"range"`
	Version *string     `json:"version"`
	Now     StatsNow    `json:"now"`
	Hours   []StatsHour `json:"hours"`
	// Versions is the version distribution of the last 24 hours, whatever Version filters.
	Versions []VersionCount `json:"versions"`
}

// StatsWindow is the first hour ComputeStats needs check-ins from for a range ending at current.
func StatsWindow(current time.Time, span int) time.Time {
	back := max(span-1+23, 24*7-1)
	return current.Add(-time.Duration(back) * time.Hour)
}

// ComputeStats draws the statistics for the span hours ending at current (the start of the current
// hour) from check-ins since StatsWindow, in any order. An install counts under the version it
// reported last within the window being counted; with version set, only installs whose last
// version in that window is version count. earliest is the hour of the oldest check-in kept.
func ComputeStats(rows []Checkin, earliest time.Time, current time.Time, rangeName string, span int, version string) Stats {
	rows = slices.Clone(rows)
	slices.SortStableFunc(rows, func(a, b Checkin) int { return a.Hour.Compare(b.Hour) })
	ids := map[string]int{}
	var lastHour []time.Time
	var lastVersion []string
	apply := func(c Checkin) {
		id, ok := ids[c.Install]
		if !ok {
			id = len(lastHour)
			ids[c.Install] = id
			lastHour = append(lastHour, time.Time{})
			lastVersion = append(lastVersion, "")
		}
		if !c.Hour.Before(lastHour[id]) {
			lastHour[id], lastVersion[id] = c.Hour, c.Version
		}
	}
	matches := func(v string) bool { return version == "" || v == version }
	// within counts installs whose last check-in is in the hours (h-hours, h].
	within := func(h time.Time, hours int) int {
		from := h.Add(-time.Duration(hours) * time.Hour)
		n := 0
		for i, at := range lastHour {
			if at.After(from) && matches(lastVersion[i]) {
				n++
			}
		}
		return n
	}
	// Keyed by Unix seconds: the same instant read from the database may carry another location.
	checked := map[int64]int{}
	for _, c := range rows {
		if matches(c.Version) {
			checked[c.Hour.Unix()]++
		}
	}

	out := Stats{Range: rangeName, Hours: make([]StatsHour, 0, span), Versions: []VersionCount{}}
	if version != "" {
		out.Version = &version
	}
	next := 0
	advance := func(h time.Time) {
		for next < len(rows) && !rows[next].Hour.After(h) {
			apply(rows[next])
			next++
		}
	}
	yesterday := current.Add(-24 * time.Hour)
	// Yesterday's figure counts the hours yesterday-23h … yesterday; with less data it would read
	// low and suggest a growth that is only missing history.
	if !earliest.IsZero() && !earliest.After(yesterday.Add(-23*time.Hour)) {
		advance(yesterday)
		n := within(yesterday, 24)
		out.Now.ActiveYesterday = &n
		// Rewind: the series below replays from its own start.
		ids, lastHour, lastVersion, next = map[string]int{}, nil, nil, 0
	}
	for i := span - 1; i >= 0; i-- {
		h := current.Add(-time.Duration(i) * time.Hour)
		advance(h)
		out.Hours = append(out.Hours, StatsHour{At: h.UTC(), Active: within(h, 24), Checked: checked[h.Unix()]})
	}
	out.Now.Active = within(current, 24)
	out.Now.Week = within(current, 24*7)
	out.Now.ThisHour = checked[current.Unix()]
	counts := map[string]int{}
	from := current.Add(-24 * time.Hour)
	for i, at := range lastHour {
		if at.After(from) {
			counts[lastVersion[i]]++
		}
	}
	for v, n := range counts {
		out.Versions = append(out.Versions, VersionCount{Version: v, Active: n})
	}
	slices.SortFunc(out.Versions, func(a, b VersionCount) int {
		if a.Active != b.Active {
			return b.Active - a.Active
		}
		return compareLoose(b.Version, a.Version)
	})
	return out
}

// compareLoose orders reported versions, which desktops send and may be malformed.
func compareLoose(a, b string) int {
	if ValidVersion(a) && ValidVersion(b) {
		return CompareVersions(a, b)
	}
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
