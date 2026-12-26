package store_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/wanglongan587/cloud/v2-server/internal/desktoprelease"
	"github.com/wanglongan587/cloud/v2-server/internal/store"
)

type desktopFixture struct {
	*squadFixture
	actor store.User
	now   time.Time
}

func newDesktopFixture(t *testing.T) *desktopFixture {
	f := newSquadFixture(t)
	id := f.outsider(t, "发布员")
	return &desktopFixture{squadFixture: f, actor: store.User{ID: id, DisplayName: "发布员"}, now: time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)}
}

func (f *desktopFixture) register(t *testing.T, version string, targets ...string) store.DesktopRelease {
	t.Helper()
	if len(targets) == 0 {
		targets = []string{"windows-x86_64"}
	}
	packages := map[string]desktoprelease.Package{}
	for _, target := range targets {
		packages[target] = desktoprelease.Package{Key: "desktop/" + version + "/" + target + "/Ora_" + version + "_setup.exe", Signature: "sig-" + version, SHA256: strings.Repeat("b", 64), Size: 46137344}
	}
	r := desktoprelease.Release{Version: version, Packages: packages}
	if e := r.Normalize("desktop"); e != nil {
		t.Fatal(e)
	}
	got, e := f.store.CreateDesktopRelease(f.ctx, r, f.actor, f.now)
	if e != nil {
		t.Fatal(e)
	}
	return got
}

func (f *desktopFixture) activate(t *testing.T, version string) {
	t.Helper()
	active, e := f.store.ActiveDesktopRelease(f.ctx)
	var expected *string
	if e == nil {
		expected = &active.Version
	} else if !errors.Is(e, store.ErrNotFound) {
		t.Fatal(e)
	}
	if e := f.store.ActivateDesktopRelease(f.ctx, &version, expected, f.actor, f.now); e != nil {
		t.Fatal(e)
	}
}

func (f *desktopFixture) settings(t *testing.T, body string) store.DesktopDistribution {
	t.Helper()
	d, e := f.store.DesktopDistribution(f.ctx, f.now)
	if e != nil {
		t.Fatal(e)
	}
	d, e = f.store.UpdateDesktopDistributionSettings(f.ctx, json.RawMessage(body), d.Revision, f.actor, f.now)
	if e != nil {
		t.Fatal(e)
	}
	return d
}

func (f *desktopFixture) grant(t *testing.T, install, version string) store.DesktopTicketGrant {
	t.Helper()
	g, e := f.store.GrantDesktopTicket(f.ctx, store.DesktopTicketRequest{Install: install, Version: version, Target: "windows-x86_64"}, f.now, 0.5)
	if e != nil {
		t.Fatal(e)
	}
	return g
}

func (f *desktopFixture) report(t *testing.T, ticket string, ok bool, seconds int) {
	t.Helper()
	d := time.Duration(seconds) * time.Second
	size := int64(46137344)
	if e := f.store.ReportDesktopTicket(f.ctx, ticket, store.DesktopTicketReport{Succeeded: ok, Bytes: &size, Duration: &d}, f.now); e != nil {
		t.Fatal(e)
	}
}

func (f *desktopFixture) distribution(t *testing.T) store.DesktopDistribution {
	t.Helper()
	d, e := f.store.DesktopDistribution(f.ctx, f.now)
	if e != nil {
		t.Fatal(e)
	}
	return d
}

func TestDesktopReleaseLifecycle(t *testing.T) {
	f := newDesktopFixture(t)
	f.register(t, "0.9.0")
	f.register(t, "0.10.0")
	if _, e := f.store.CreateDesktopRelease(f.ctx, desktoprelease.Release{Version: "0.9.0", ReleaseNotes: json.RawMessage(`{}`),
		Packages: map[string]desktoprelease.Package{"windows-x86_64": {Key: "desktop/0.9.0/Ora_0.9.0_setup.exe", Signature: "s", SHA256: strings.Repeat("c", 64), Size: 1}}}, f.actor, f.now); !errors.Is(e, store.ErrDesktopReleaseExists) {
		t.Fatalf("duplicate = %v", e)
	}
	list, e := f.store.DesktopReleases(f.ctx)
	if e != nil || len(list) != 2 || list[0].Version != "0.10.0" || list[0].Active || list[0].CreatedBy != "发布员" {
		t.Fatalf("list = %+v %v", list, e)
	}

	// The optimistic check: the caller says what it saw active.
	v := "0.9.0"
	if e := f.store.ActivateDesktopRelease(f.ctx, &v, &v, f.actor, f.now); !errors.Is(e, store.ErrDesktopActiveChanged) {
		t.Fatalf("stale expected = %v", e)
	}
	missing := "1.0.0"
	if e := f.store.ActivateDesktopRelease(f.ctx, &missing, nil, f.actor, f.now); !errors.Is(e, store.ErrNotFound) {
		t.Fatalf("missing = %v", e)
	}
	f.activate(t, "0.9.0")
	if e := f.store.ActivateDesktopRelease(f.ctx, nil, &v, f.actor, f.now); e != nil {
		t.Fatalf("pause = %v", e)
	}
	if _, e := f.store.ActiveDesktopRelease(f.ctx); !errors.Is(e, store.ErrNotFound) {
		t.Fatalf("active while paused = %v", e)
	}
	history, e := f.store.DesktopActivations(f.ctx)
	if e != nil || len(history) != 2 || history[0].Version != nil || *history[1].Version != "0.9.0" || history[1].Actor != "发布员" {
		t.Fatalf("activations = %+v %v", history, e)
	}

	// Once active, a release is locked: it cannot go.
	r, e := f.store.DesktopRelease(f.ctx, "0.9.0")
	if e != nil || !r.EverActive || r.Active || r.Packages["windows-x86_64"].Key != "desktop/0.9.0/windows-x86_64/Ora_0.9.0_setup.exe" {
		t.Fatalf("0.9.0 = %+v %v", r, e)
	}
	if e := f.store.DeleteDesktopRelease(f.ctx, "0.9.0"); !errors.Is(e, desktoprelease.ErrReleaseLocked) {
		t.Fatalf("delete locked = %v", e)
	}
	if e := f.store.DeleteDesktopRelease(f.ctx, "0.10.0"); e != nil {
		t.Fatalf("delete = %v", e)
	}
	if e := f.store.DeleteDesktopRelease(f.ctx, "0.10.0"); !errors.Is(e, store.ErrNotFound) {
		t.Fatalf("delete again = %v", e)
	}
}

func TestDesktopTicketsHonorTheQuota(t *testing.T) {
	f := newDesktopFixture(t)
	f.register(t, "0.9.1")
	if _, e := f.store.GrantDesktopTicket(f.ctx, store.DesktopTicketRequest{Install: "a", Version: "0.9.1", Target: "windows-x86_64"}, f.now, 0); !errors.Is(e, store.ErrDesktopVersionNotActive) {
		t.Fatalf("before activation = %v", e)
	}
	f.activate(t, "0.9.1")
	if _, e := f.store.GrantDesktopTicket(f.ctx, store.DesktopTicketRequest{Install: "a", Version: "0.9.1", Target: "linux-x86_64"}, f.now, 0); !errors.Is(e, store.ErrDesktopVersionNotActive) {
		t.Fatalf("platform without a package = %v", e)
	}
	f.settings(t, `{"mode":"fixed","fixedConcurrent":2}`)

	a := f.grant(t, "a", "0.9.1")
	if a.Status != "granted" || !strings.HasPrefix(a.Ticket, "t_") || !a.ExpiresAt.Equal(f.now.Add(10*time.Minute)) {
		t.Fatalf("first = %+v", a)
	}
	if again := f.grant(t, "a", "0.9.1"); again.Ticket != a.Ticket {
		t.Fatalf("same install got %s, want %s", again.Ticket, a.Ticket)
	}
	b := f.grant(t, "b", "0.9.1")
	c := f.grant(t, "c", "0.9.1")
	if b.Status != "granted" || c.Status != "wait" || c.RetryAfter < 60 || c.RetryAfter > 900 {
		t.Fatalf("b = %+v, c = %+v", b, c)
	}
	d := f.distribution(t)
	if d.Downloading != 2 || d.Waiting != 1 || *d.Window != 2 || d.Totals.Granted != 2 || len(d.History) != 60 {
		t.Fatalf("distribution = %+v", d)
	}

	// A report frees the slot; a repeated report is ignored.
	f.report(t, a.Ticket, true, 9)
	f.report(t, a.Ticket, false, 60)
	if e := f.store.ReportDesktopTicket(f.ctx, "t_unknown", store.DesktopTicketReport{}, f.now); !errors.Is(e, store.ErrNotFound) {
		t.Fatalf("unknown ticket = %v", e)
	}
	if c = f.grant(t, "c", "0.9.1"); c.Status != "granted" {
		t.Fatalf("c after a slot freed = %+v", c)
	}
	d = f.distribution(t)
	if d.Waiting != 0 || d.Totals.Succeeded != 1 || d.Totals.Failed != 0 || d.MedianMs == nil || *d.MedianMs != 9000 {
		t.Fatalf("after report = %+v", d)
	}
	for _, r := range d.Recent {
		if r.Ticket == a.Ticket && (*r.Result != "succeeded" || *r.DurationMs != 9000 || r.Install != "a") {
			t.Fatalf("recent = %+v", r)
		}
	}

	// An unreported ticket expires and frees its slot. A late report is kept for reference but the
	// ticket stays expired, and the expiry stays its only sample.
	f.now = f.now.Add(11 * time.Minute)
	d = f.distribution(t)
	if d.Downloading != 0 || d.Totals.Expired != 2 {
		t.Fatalf("after expiry = %+v", d.Totals)
	}
	var sampleMs *int64
	var sampled bool
	if e := f.db.QueryRow(f.ctx, `SELECT sample_ms, sampled FROM v2_desktop_tickets WHERE id = $1`, b.Ticket).Scan(&sampleMs, &sampled); e != nil || !sampled {
		t.Fatal(e)
	}
	f.report(t, b.Ticket, true, 700)
	d = f.distribution(t)
	if d.Totals.Expired != 2 || d.Totals.Succeeded != 1 {
		t.Fatalf("late report changed the result = %+v", d.Totals)
	}
	var result, reported string
	var afterMs *int64
	if e := f.db.QueryRow(f.ctx, `SELECT result, reported_result, sample_ms FROM v2_desktop_tickets WHERE id = $1`, b.Ticket).Scan(&result, &reported, &afterMs); e != nil {
		t.Fatal(e)
	}
	if result != "expired" || reported != "succeeded" || (afterMs == nil) != (sampleMs == nil) || (afterMs != nil && *afterMs != *sampleMs) {
		t.Fatalf("late report stored as %s/%s, sample %v → %v", result, reported, sampleMs, afterMs)
	}

	// Tickets older than 30 days are pruned as a side effect.
	f.now = f.now.Add(31 * 24 * time.Hour)
	if d = f.distribution(t); len(d.Recent) != 0 {
		t.Fatalf("retained %d old tickets", len(d.Recent))
	}
}

func TestDesktopTicketsAreReusedOnlyWhileValid(t *testing.T) {
	f := newDesktopFixture(t)
	f.register(t, "0.9.1")
	f.register(t, "0.9.2")
	f.activate(t, "0.9.1")
	f.settings(t, `{"mode":"fixed","fixedConcurrent":2}`)

	a := f.grant(t, "a", "0.9.1")
	// A version switch: the same install asking for the new version gets a new ticket, and the old
	// one keeps its slot until it is reported or expires.
	f.activate(t, "0.9.2")
	f.settings(t, `{"mode":"fixed","fixedConcurrent":2}`)
	next := f.grant(t, "a", "0.9.2")
	if next.Status != "granted" || next.Ticket == a.Ticket {
		t.Fatalf("after the switch = %+v, old %s", next, a.Ticket)
	}
	if again := f.grant(t, "a", "0.9.2"); again.Ticket != next.Ticket {
		t.Fatalf("same version again = %s, want %s", again.Ticket, next.Ticket)
	}
	if full := f.grant(t, "b", "0.9.2"); full.Status != "wait" {
		t.Fatalf("two valid tickets out of two = %+v", full)
	}

	// After a report the ticket is spent: asking again issues a new one, subject to the quota.
	f.report(t, next.Ticket, false, 30)
	retry := f.grant(t, "a", "0.9.2")
	if retry.Status != "granted" || retry.Ticket == next.Ticket {
		t.Fatalf("after a report = %+v", retry)
	}

	// Lowering the quota revokes nothing; it only stops new tickets.
	f.settings(t, `{"mode":"fixed","fixedConcurrent":1}`)
	if again := f.grant(t, "a", "0.9.2"); again.Ticket != retry.Ticket {
		t.Fatalf("held ticket after lowering the quota = %+v", again)
	}
	if b := f.grant(t, "b", "0.9.2"); b.Status != "wait" {
		t.Fatalf("new ticket over the lowered quota = %+v", b)
	}
	if _, e := f.store.DesktopDownloadPackage(f.ctx, "a", "0.9.2", "windows-x86_64", f.now); e != nil {
		t.Fatalf("download with the held ticket = %v", e)
	}
}

func TestDesktopDownloadNeedsALiveTicket(t *testing.T) {
	f := newDesktopFixture(t)
	f.register(t, "0.9.1", "windows-x86_64", "linux-x86_64")
	download := func(install, version, target string) error {
		_, e := f.store.DesktopDownloadPackage(f.ctx, install, version, target, f.now)
		return e
	}
	if e := download("a", "0.9.1", "windows-x86_64"); !errors.Is(e, store.ErrDesktopVersionNotActive) {
		t.Fatalf("nothing active = %v", e)
	}
	f.activate(t, "0.9.1")
	if e := download("a", "0.9.1", "windows-x86_64"); !errors.Is(e, store.ErrDesktopTicketRequired) {
		t.Fatalf("no ticket = %v", e)
	}
	g := f.grant(t, "a", "0.9.1")
	p, e := f.store.DesktopDownloadPackage(f.ctx, "a", "0.9.1", "windows-x86_64", f.now)
	if e != nil || p.Key != "desktop/0.9.1/windows-x86_64/Ora_0.9.1_setup.exe" {
		t.Fatalf("with ticket = %+v %v", p, e)
	}
	for name, err := range map[string]error{
		"another install":  download("b", "0.9.1", "windows-x86_64"),
		"another platform": download("a", "0.9.1", "linux-x86_64"),
	} {
		if !errors.Is(err, store.ErrDesktopTicketRequired) {
			t.Errorf("%s = %v", name, err)
		}
	}
	if e := download("a", "0.9.0", "windows-x86_64"); !errors.Is(e, store.ErrDesktopVersionNotActive) {
		t.Fatalf("other version = %v", e)
	}
	if e := download("a", "0.9.1", "macos-aarch64"); !errors.Is(e, store.ErrDesktopVersionNotActive) {
		t.Fatalf("no package = %v", e)
	}
	if _, e := f.store.DesktopDownloadPackage(f.ctx, "a", "0.9.1", "windows-x86_64", *g.ExpiresAt); !errors.Is(e, store.ErrDesktopTicketRequired) {
		t.Fatalf("expired ticket = %v", e)
	}
	f.report(t, g.Ticket, true, 10)
	if e := download("a", "0.9.1", "windows-x86_64"); !errors.Is(e, store.ErrDesktopTicketRequired) {
		t.Fatalf("reported ticket = %v", e)
	}
}

func TestDesktopQuotaAdjustsByRounds(t *testing.T) {
	f := newDesktopFixture(t)
	f.register(t, "0.9.1")
	f.register(t, "0.9.2")
	f.settings(t, `{"minConcurrent":2,"maxConcurrent":10,"sampleSize":2,"increaseStep":2,"targetSeconds":20,"decreaseFactor":0.5}`)
	f.activate(t, "0.9.1")
	if d := f.distribution(t); *d.Window != 2 {
		t.Fatalf("window after activation = %d", *d.Window)
	}

	// Two fast downloads that used up the quota, but nobody was told to wait: no growth.
	x, y := f.grant(t, "x", "0.9.1"), f.grant(t, "y", "0.9.1")
	f.report(t, x.Ticket, true, 5)
	f.report(t, y.Ticket, true, 6)
	if d := f.distribution(t); *d.Window != 2 || len(d.Adjustments) != 1 || d.Adjustments[0].Reason != desktoprelease.ReasonActivated {
		t.Fatalf("full quota without waiting = %d %+v", *d.Window, d.Adjustments)
	}

	// Fast downloads while someone waited: grow by the step.
	x, y = f.grant(t, "x2", "0.9.1"), f.grant(t, "y2", "0.9.1")
	if w := f.grant(t, "w", "0.9.1"); w.Status != "wait" {
		t.Fatalf("third install = %+v", w)
	}
	f.report(t, x.Ticket, true, 5)
	f.report(t, y.Ticket, true, 6)
	d := f.distribution(t)
	if *d.Window != 4 || len(d.Adjustments) == 0 || d.Adjustments[0].From != 2 || d.Adjustments[0].To != 4 || !strings.Contains(d.Adjustments[0].Reason, "达标") {
		t.Fatalf("after fast round = %d %+v", *d.Window, d.Adjustments)
	}

	// A ticket from the previous round does not count in this one.
	old := f.grant(t, "old", "0.9.1")
	slow := []store.DesktopTicketGrant{f.grant(t, "s1", "0.9.1"), f.grant(t, "s2", "0.9.1")}
	f.report(t, slow[0].Ticket, true, 50)
	f.report(t, slow[1].Ticket, true, 60)
	if d = f.distribution(t); *d.Window != 2 || !strings.Contains(d.Adjustments[0].Reason, "1.5 倍") {
		t.Fatalf("after slow round = %d %+v", *d.Window, d.Adjustments[0])
	}
	f.report(t, old.Ticket, true, 1)

	// Activating a release resets the quota to the minimum even if it grew.
	f.settings(t, `{"minConcurrent":3}`)
	if d = f.distribution(t); *d.Window != 3 || d.Adjustments[0].Reason != desktoprelease.ReasonSettingsChanged {
		t.Fatalf("clamped = %d %+v", *d.Window, d.Adjustments[0])
	}
	a, b, c := f.grant(t, "a", "0.9.1"), f.grant(t, "b", "0.9.1"), f.grant(t, "c", "0.9.1")
	if w := f.grant(t, "d", "0.9.1"); w.Status != "wait" {
		t.Fatalf("fourth install = %+v", w)
	}
	f.report(t, a.Ticket, true, 1)
	f.report(t, b.Ticket, true, 1)
	if d = f.distribution(t); *d.Window != 5 {
		t.Fatalf("grown = %d", *d.Window)
	}
	f.report(t, c.Ticket, true, 1)
	f.now = f.now.Add(time.Minute)
	f.activate(t, "0.9.2")
	if d = f.distribution(t); *d.Window != 3 || d.Adjustments[0].Reason != desktoprelease.ReasonActivated || d.Totals.Granted != 0 {
		t.Fatalf("after activation = %d %+v %+v", *d.Window, d.Adjustments[0], d.Totals)
	}
}

// A repeated report still runs the expiry; when that expiry completes a round, the new quota and
// round must be saved with the quota change it recorded.
func TestDesktopRepeatedReportSavesARoundItsExpiryCompleted(t *testing.T) {
	f := newDesktopFixture(t)
	f.register(t, "0.9.1")
	f.settings(t, `{"minConcurrent":2,"maxConcurrent":10,"sampleSize":5,"increaseStep":2,"targetSeconds":20}`)
	f.activate(t, "0.9.1")
	var before int64
	if e := f.db.QueryRow(f.ctx, `SELECT round FROM v2_desktop_distribution`).Scan(&before); e != nil {
		t.Fatal(e)
	}
	t1, t2 := f.grant(t, "a", "0.9.1"), f.grant(t, "b", "0.9.1")
	if w := f.grant(t, "w", "0.9.1"); w.Status != "wait" {
		t.Fatalf("third install = %+v", w)
	}
	f.report(t, t1.Ticket, true, 5)
	f.report(t, t2.Ticket, true, 5)
	t3, t4 := f.grant(t, "c", "0.9.1"), f.grant(t, "d", "0.9.1")
	f.report(t, t3.Ticket, true, 5)
	f.report(t, t4.Ticket, true, 5)
	f.grant(t, "e", "0.9.1")
	// The fifth ticket expires; the next call to settle it is a repeat of an earlier report.
	f.now = f.now.Add(time.Hour)
	f.report(t, t1.Ticket, true, 5)

	var quota float64
	var round int64
	if e := f.db.QueryRow(f.ctx, `SELECT quota, round FROM v2_desktop_distribution`).Scan(&quota, &round); e != nil {
		t.Fatal(e)
	}
	var to int
	if e := f.db.QueryRow(f.ctx, `SELECT to_quota FROM v2_desktop_quota_changes ORDER BY id DESC LIMIT 1`).Scan(&to); e != nil {
		t.Fatal(e)
	}
	if to != 4 || int(quota) != to || round != before+1 {
		t.Fatalf("distribution quota %v round %d (was %d), latest change to %d", quota, round, before, to)
	}
}

func TestDesktopDistributionSettingsRevision(t *testing.T) {
	f := newDesktopFixture(t)
	d := f.distribution(t)
	if d.Revision != 1 || d.Settings != desktoprelease.DefaultSettings || *d.Window != 10 || d.Active != nil {
		t.Fatalf("initial = %+v", d)
	}
	if _, e := f.store.UpdateDesktopDistributionSettings(f.ctx, json.RawMessage(`{"maxConcurrent":5000}`), 1, f.actor, f.now); !errors.As(e, new(*desktoprelease.SettingsError)) {
		t.Fatalf("invalid = %v", e)
	}
	d, e := f.store.UpdateDesktopDistributionSettings(f.ctx, json.RawMessage(`{"mode":"off"}`), 1, f.actor, f.now)
	if e != nil || d.Revision != 2 || d.Window != nil || *d.UpdatedBy != "发布员" {
		t.Fatalf("saved = %+v %v", d, e)
	}
	if _, e := f.store.UpdateDesktopDistributionSettings(f.ctx, json.RawMessage(`{"mode":"auto"}`), 1, f.actor, f.now); !errors.Is(e, store.ErrDesktopSettingsChanged) {
		t.Fatalf("stale revision = %v", e)
	}
}

func TestDesktopChecksKeepOneRowPerHour(t *testing.T) {
	f := newDesktopFixture(t)
	check := func(install, version string, at time.Time) {
		t.Helper()
		if e := f.store.RecordDesktopCheck(f.ctx, install, version, at); e != nil {
			t.Fatal(e)
		}
	}
	old := f.now.Add(-91 * 24 * time.Hour)
	check("gone", "0.8.0", old)
	check("a", "0.9.1", f.now.Add(5*time.Minute))
	check("a", "0.9.2", f.now.Add(50*time.Minute))
	rows, earliest, e := f.store.DesktopCheckins(f.ctx, f.now.Add(-time.Hour))
	if e != nil || len(rows) != 1 || rows[0].Version != "0.9.2" || !rows[0].Hour.Equal(f.now) || !earliest.Equal(f.now) {
		t.Fatalf("checkins = %+v earliest %v %v", rows, earliest, e)
	}
	var clients int
	if e := f.db.QueryRow(f.ctx, `SELECT count(*) FROM v2_desktop_clients`).Scan(&clients); e != nil || clients != 1 {
		t.Fatalf("clients = %d %v (the 91-day-old one should be pruned)", clients, e)
	}
	d := f.distribution(t)
	if len(d.Versions) != 1 || d.Versions[0] != (store.DesktopVersionInstalls{Version: "0.9.2", Installs: 1}) {
		t.Fatalf("versions = %+v", d.Versions)
	}
}

func TestDesktopStorageAndTeamSettingsRevisions(t *testing.T) {
	f := newDesktopFixture(t)
	if _, e := f.store.DesktopStorage(f.ctx); !errors.Is(e, store.ErrNotFound) {
		t.Fatalf("no storage = %v", e)
	}
	rec := store.DesktopStorageRecord{Storage: desktoprelease.Storage{Endpoint: "https://s3.example.com", Bucket: "ora", Prefix: "desktop", AccessKey: "AKID"}, Sealed: []byte("sealed")}
	saved, e := f.store.SaveDesktopStorage(f.ctx, rec, 0, f.actor, f.now)
	if e != nil || saved.Revision != 1 || saved.UpdatedBy != "发布员" || string(saved.Sealed) != "sealed" || saved.Storage.SecretKey != "" {
		t.Fatalf("saved = %+v %v", saved, e)
	}
	if _, e := f.store.SaveDesktopStorage(f.ctx, rec, 0, f.actor, f.now); !errors.Is(e, store.ErrDesktopSettingsChanged) {
		t.Fatalf("second first registration = %v", e)
	}
	if saved, e = f.store.SaveDesktopStorage(f.ctx, rec, 1, f.actor, f.now); e != nil || saved.Revision != 2 {
		t.Fatalf("update = %+v %v", saved, e)
	}

	team, e := f.store.DesktopTeamSettings(f.ctx)
	if e != nil || team.Revision != 0 || team.UpdatedBy != nil {
		t.Fatalf("initial team = %+v %v", team, e)
	}
	team, e = f.store.SaveDesktopTeamSettings(f.ctx, desktoprelease.Sources{NPM: "https://npm.example.com"}, 0, f.actor, f.now)
	if e != nil || team.Revision != 1 || team.Intranet.NPM != "https://npm.example.com" {
		t.Fatalf("team = %+v %v", team, e)
	}
	if _, e := f.store.SaveDesktopTeamSettings(f.ctx, desktoprelease.Sources{}, 0, f.actor, f.now); !errors.Is(e, store.ErrDesktopSettingsChanged) {
		t.Fatalf("stale team = %v", e)
	}
}

// Concurrent grants on one quota never issue more tickets than the quota: the quota row is locked.
func TestDesktopTicketsDoNotOverIssueConcurrently(t *testing.T) {
	f := newDesktopFixture(t)
	f.register(t, "0.9.1")
	f.activate(t, "0.9.1")
	f.settings(t, `{"mode":"fixed","fixedConcurrent":3}`)
	results := make(chan string, 20)
	for i := range 20 {
		go func() {
			g, e := f.store.GrantDesktopTicket(f.ctx, store.DesktopTicketRequest{Install: fmt.Sprint("i", i), Version: "0.9.1", Target: "windows-x86_64"}, f.now, 0.5)
			if e != nil {
				results <- e.Error()
				return
			}
			results <- g.Status
		}()
	}
	granted := 0
	for range 20 {
		switch s := <-results; s {
		case "granted":
			granted++
		case "wait":
		default:
			t.Fatal(s)
		}
	}
	if granted != 3 {
		t.Fatalf("granted %d tickets, want 3", granted)
	}
}
