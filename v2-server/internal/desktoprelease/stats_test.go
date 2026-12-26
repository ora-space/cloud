package desktoprelease

import (
	"testing"
	"time"
)

func TestComputeStatsDefinitions(t *testing.T) {
	current := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	// Rows read from the database carry the session's location, not UTC.
	ago := func(h int) time.Time {
		return current.Add(-time.Duration(h) * time.Hour).In(time.FixedZone("CST", 8*3600))
	}
	rows := []Checkin{
		{ago(0), "a", "0.9.2"}, // upgraded this hour: counts as 0.9.2 only
		{ago(1), "a", "0.9.1"},
		{ago(5), "b", "0.9.1"},
		{ago(30), "b", "0.9.1"},
		{ago(100), "c", "0.9.0"}, // seen this week, not in the last 24 hours
	}
	all := ComputeStats(rows, ago(100), current, "24h", 24, "")
	if all.Now.Active != 2 || all.Now.Week != 3 || all.Now.ThisHour != 1 || all.Now.ActiveYesterday == nil || *all.Now.ActiveYesterday != 1 {
		t.Fatalf("now = %+v yesterday %v", all.Now, all.Now.ActiveYesterday)
	}
	if len(all.Hours) != 24 || !all.Hours[23].At.Equal(current) || all.Hours[23].Active != 2 || all.Hours[22].Checked != 1 {
		t.Fatalf("hours = %+v", all.Hours)
	}
	if len(all.Versions) != 2 || all.Versions[0] != (VersionCount{"0.9.2", 1}) || all.Versions[1] != (VersionCount{"0.9.1", 1}) {
		t.Fatalf("versions = %+v", all.Versions)
	}
	if all.Version != nil {
		t.Fatalf("version = %v", *all.Version)
	}

	only := ComputeStats(rows, ago(100), current, "24h", 24, "0.9.1")
	if only.Now.Active != 1 || only.Now.ThisHour != 0 || only.Now.Week != 1 || only.Hours[22].Active != 2 {
		t.Fatalf("filtered now = %+v hours[22] = %+v", only.Now, only.Hours[22])
	}
	if len(only.Versions) != 2 || only.Version == nil || *only.Version != "0.9.1" {
		t.Fatalf("filtered versions = %+v", only.Versions)
	}

	// Yesterday needs its whole 24-hour window: data from 47 hours back, not 46.
	if full := ComputeStats(rows, ago(47), current, "24h", 24, ""); full.Now.ActiveYesterday == nil {
		t.Fatal("47 hours of data has no yesterday")
	}
	if partial := ComputeStats(rows[:4], ago(46), current, "24h", 24, ""); partial.Now.ActiveYesterday != nil {
		t.Fatalf("46 hours of data has yesterday %d", *partial.Now.ActiveYesterday)
	}

	// Less than a day of data has no yesterday to compare with.
	young := ComputeStats(rows[:2], ago(1), current, "7d", 24*7, "")
	if young.Now.ActiveYesterday != nil || len(young.Hours) != 168 {
		t.Fatalf("young = %+v, %d hours", young.Now, len(young.Hours))
	}
}
