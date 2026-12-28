package store

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/wanglongan587/cloud/v2-server/internal/desktoprelease"
)

// Desktop release errors. A release that has been active is refused changes with
// desktoprelease.ErrReleaseLocked.
var (
	ErrDesktopReleaseExists    = errors.New("desktop release exists")
	ErrDesktopActiveChanged    = errors.New("desktop active release changed")
	ErrDesktopVersionNotActive = errors.New("desktop version not active")
	// ErrDesktopTicketRequired reports a download by an install without a live ticket for it.
	ErrDesktopTicketRequired  = errors.New("desktop download ticket required")
	ErrDesktopSettingsChanged = errors.New("desktop settings changed")
)

const (
	desktopTicketRetention = 30 * 24 * time.Hour
	desktopClientRetention = 90 * 24 * time.Hour
)

// DesktopRelease is a registered release as the admin tool lists it.
type DesktopRelease struct {
	Version      string                            `json:"version"`
	Commit       string                            `json:"commit,omitempty"`
	Active       bool                              `json:"active"`
	EverActive   bool                              `json:"everActive"`
	ReleaseNotes json.RawMessage                   `json:"releaseNotes"`
	Packages     map[string]desktoprelease.Package `json:"packages"`
	CreatedBy    string                            `json:"createdBy"`
	CreatedAt    time.Time                         `json:"createdAt"`
}

// DesktopActivation is one switch of the active release; a null version paused updates.
type DesktopActivation struct {
	ID      int64     `json:"id"`
	Version *string   `json:"version"`
	Actor   string    `json:"actor"`
	At      time.Time `json:"at"`
}

const desktopReleaseColumns = `r.version, coalesce(r.source_commit, ''), r.release_notes, r.packages, r.created_by, r.created_at,
	EXISTS (SELECT 1 FROM v2_desktop_release_activations a WHERE a.version = r.version)`

func scanDesktopRelease(row pgx.Row) (DesktopRelease, error) {
	var r DesktopRelease
	var packages []byte
	if e := row.Scan(&r.Version, &r.Commit, &r.ReleaseNotes, &packages, &r.CreatedBy, &r.CreatedAt, &r.EverActive); e != nil {
		return DesktopRelease{}, e
	}
	if e := json.Unmarshal(packages, &r.Packages); e != nil {
		return DesktopRelease{}, fmt.Errorf("decode desktop packages: %w", e)
	}
	return r, nil
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func activeDesktopVersion(ctx context.Context, q querier) (*string, error) {
	var v *string
	e := q.QueryRow(ctx, `SELECT version FROM v2_desktop_release_activations ORDER BY id DESC LIMIT 1`).Scan(&v)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, nil
	}
	if e != nil {
		return nil, fmt.Errorf("read active desktop release: %w", e)
	}
	return v, nil
}

// DesktopReleases lists every release, newest version first, marking the active one.
func (s *Store) DesktopReleases(ctx context.Context) ([]DesktopRelease, error) {
	active, e := activeDesktopVersion(ctx, s.pool)
	if e != nil {
		return nil, e
	}
	rows, e := s.pool.Query(ctx, `SELECT `+desktopReleaseColumns+` FROM v2_desktop_releases r`)
	if e != nil {
		return nil, fmt.Errorf("list desktop releases: %w", e)
	}
	defer rows.Close()
	items := []DesktopRelease{}
	for rows.Next() {
		r, e := scanDesktopRelease(rows)
		if e != nil {
			return nil, e
		}
		r.Active = active != nil && *active == r.Version
		items = append(items, r)
	}
	if e := rows.Err(); e != nil {
		return nil, fmt.Errorf("list desktop releases: %w", e)
	}
	slices.SortFunc(items, func(a, b DesktopRelease) int { return desktoprelease.CompareVersions(b.Version, a.Version) })
	return items, nil
}

// DesktopRelease returns one release, or ErrNotFound.
func (s *Store) DesktopRelease(ctx context.Context, version string) (DesktopRelease, error) {
	return desktopRelease(ctx, s.pool, version, false)
}

func desktopRelease(ctx context.Context, q querier, version string, lock bool) (DesktopRelease, error) {
	sql := `SELECT ` + desktopReleaseColumns + ` FROM v2_desktop_releases r WHERE r.version = $1`
	if lock {
		sql += ` FOR UPDATE OF r`
	}
	r, e := scanDesktopRelease(q.QueryRow(ctx, sql, version))
	if errors.Is(e, pgx.ErrNoRows) {
		return DesktopRelease{}, ErrNotFound
	}
	if e != nil {
		return DesktopRelease{}, fmt.Errorf("read desktop release: %w", e)
	}
	active, e := activeDesktopVersion(ctx, q)
	if e != nil {
		return DesktopRelease{}, e
	}
	r.Active = active != nil && *active == r.Version
	return r, nil
}

// ActiveDesktopRelease returns the active release, or ErrNotFound while none is active.
func (s *Store) ActiveDesktopRelease(ctx context.Context) (DesktopRelease, error) {
	active, e := activeDesktopVersion(ctx, s.pool)
	if e != nil {
		return DesktopRelease{}, e
	}
	if active == nil {
		return DesktopRelease{}, ErrNotFound
	}
	return s.DesktopRelease(ctx, *active)
}

// CreateDesktopRelease registers a validated release; registering does not activate it. An
// existing version is ErrDesktopReleaseExists.
func (s *Store) CreateDesktopRelease(ctx context.Context, r desktoprelease.Release, actor User, now time.Time) (DesktopRelease, error) {
	packages, e := json.Marshal(r.Packages)
	if e != nil {
		return DesktopRelease{}, e
	}
	var commit, notes *string
	if r.Commit != "" {
		commit = &r.Commit
	}
	if r.ReleaseNotes != nil {
		v := string(r.ReleaseNotes)
		notes = &v
	}
	_, e = s.pool.Exec(ctx, `
		INSERT INTO v2_desktop_releases (version, source_commit, release_notes, packages, created_by_id, created_by, created_at, updated_at)
		VALUES ($1, $2, $3::jsonb, $4::jsonb, $5, $6, $7, $7)`,
		r.Version, commit, notes, string(packages), actor.ID, actor.DisplayName, now)
	var pe *pgconn.PgError
	if errors.As(e, &pe) && pe.Code == "23505" {
		return DesktopRelease{}, ErrDesktopReleaseExists
	}
	if e != nil {
		return DesktopRelease{}, fmt.Errorf("create desktop release: %w", e)
	}
	return s.DesktopRelease(ctx, r.Version)
}

// DeleteDesktopRelease removes a release that has never been active; one that has is
// desktoprelease.ErrReleaseLocked, a missing one ErrNotFound.
func (s *Store) DeleteDesktopRelease(ctx context.Context, version string) error {
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if _, e := lockDistribution(ctx, tx); e != nil {
		return e
	}
	r, e := desktopRelease(ctx, tx, version, true)
	if e != nil {
		return e
	}
	if r.EverActive {
		return desktoprelease.ErrReleaseLocked
	}
	if _, e := tx.Exec(ctx, `DELETE FROM v2_desktop_releases WHERE version = $1`, version); e != nil {
		return fmt.Errorf("delete desktop release: %w", e)
	}
	return tx.Commit(ctx)
}

// DesktopReleaseEverActive reports whether version has ever been the active release.
func (s *Store) DesktopReleaseEverActive(ctx context.Context, version string) (bool, error) {
	var ever bool
	if e := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM v2_desktop_release_activations WHERE version = $1)`, version).Scan(&ever); e != nil {
		return false, fmt.Errorf("read desktop activations: %w", e)
	}
	return ever, nil
}

// ActivateDesktopRelease makes version the active release, or pauses updates when it is nil.
// expected is the active release the caller saw; when another switch happened since, the call is
// ErrDesktopActiveChanged. A missing version is ErrNotFound. Activating a release resets the quota
// to its minimum and starts a new round: the knee found for an earlier release may be stale.
func (s *Store) ActivateDesktopRelease(ctx context.Context, version, expected *string, actor User, now time.Time) error {
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	d, e := lockDistribution(ctx, tx)
	if e != nil {
		return e
	}
	current, e := activeDesktopVersion(ctx, tx)
	if e != nil {
		return e
	}
	if !sameVersion(current, expected) {
		return ErrDesktopActiveChanged
	}
	if version != nil {
		var exists bool
		if e := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM v2_desktop_releases WHERE version = $1)`, *version).Scan(&exists); e != nil {
			return fmt.Errorf("read desktop release: %w", e)
		}
		if !exists {
			return ErrNotFound
		}
	}
	if sameVersion(current, version) {
		return tx.Commit(ctx)
	}
	if _, e := tx.Exec(ctx, `INSERT INTO v2_desktop_release_activations (version, actor_id, actor, at) VALUES ($1, $2, $3, $4)`,
		version, actor.ID, actor.DisplayName, now); e != nil {
		return fmt.Errorf("activate desktop release: %w", e)
	}
	if version != nil {
		if e := d.adjust(ctx, tx, float64(d.settings.MinConcurrent), desktoprelease.ReasonActivated, now); e != nil {
			return e
		}
		d.newRound()
		d.totalsSince = &now
		if e := d.save(ctx, tx); e != nil {
			return e
		}
	}
	return tx.Commit(ctx)
}

func sameVersion(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// DesktopActivations lists every switch, newest first.
func (s *Store) DesktopActivations(ctx context.Context) ([]DesktopActivation, error) {
	rows, e := s.pool.Query(ctx, `SELECT id, version, actor, at FROM v2_desktop_release_activations ORDER BY id DESC`)
	if e != nil {
		return nil, fmt.Errorf("list desktop activations: %w", e)
	}
	items, e := pgx.CollectRows(rows, func(row pgx.CollectableRow) (DesktopActivation, error) {
		var a DesktopActivation
		return a, row.Scan(&a.ID, &a.Version, &a.Actor, &a.At)
	})
	if e != nil {
		return nil, fmt.Errorf("list desktop activations: %w", e)
	}
	return items, nil
}

// RecordDesktopCheck notes that an install checked for updates reporting version: the clients
// table keeps its latest version, the hourly table one row per install per hour with the last
// version of that hour. The first check of an install in an hour also prunes rows past retention.
func (s *Store) RecordDesktopCheck(ctx context.Context, install, version string, now time.Time) error {
	if _, e := s.pool.Exec(ctx, `
		INSERT INTO v2_desktop_clients (install, version, first_seen, last_seen) VALUES ($1, $2, $3, $3)
		ON CONFLICT (install) DO UPDATE SET version = excluded.version, last_seen = excluded.last_seen`,
		install, version, now); e != nil {
		return fmt.Errorf("record desktop client: %w", e)
	}
	var inserted bool
	if e := s.pool.QueryRow(ctx, `
		INSERT INTO v2_desktop_client_hours (hour, install, version) VALUES ($1, $2, $3)
		ON CONFLICT (hour, install) DO UPDATE SET version = excluded.version
		RETURNING xmax = 0`, now.UTC().Truncate(time.Hour), install, version).Scan(&inserted); e != nil {
		return fmt.Errorf("record desktop check: %w", e)
	}
	if !inserted {
		return nil
	}
	cutoff := now.Add(-desktopClientRetention)
	if _, e := s.pool.Exec(ctx, `DELETE FROM v2_desktop_client_hours WHERE hour < $1`, cutoff); e != nil {
		return fmt.Errorf("prune desktop checks: %w", e)
	}
	if _, e := s.pool.Exec(ctx, `DELETE FROM v2_desktop_clients WHERE last_seen < $1`, cutoff); e != nil {
		return fmt.Errorf("prune desktop clients: %w", e)
	}
	return nil
}

// DesktopCheckins returns the hourly check-ins from since on, and the hour of the oldest one kept
// (zero when there are none).
func (s *Store) DesktopCheckins(ctx context.Context, since time.Time) ([]desktoprelease.Checkin, time.Time, error) {
	var earliest *time.Time
	if e := s.pool.QueryRow(ctx, `SELECT min(hour) FROM v2_desktop_client_hours`).Scan(&earliest); e != nil {
		return nil, time.Time{}, fmt.Errorf("read desktop checks: %w", e)
	}
	rows, e := s.pool.Query(ctx, `SELECT hour, install, version FROM v2_desktop_client_hours WHERE hour >= $1`, since)
	if e != nil {
		return nil, time.Time{}, fmt.Errorf("read desktop checks: %w", e)
	}
	items, e := pgx.CollectRows(rows, func(row pgx.CollectableRow) (desktoprelease.Checkin, error) {
		var c desktoprelease.Checkin
		return c, row.Scan(&c.Hour, &c.Install, &c.Version)
	})
	if e != nil {
		return nil, time.Time{}, fmt.Errorf("read desktop checks: %w", e)
	}
	if earliest == nil {
		return items, time.Time{}, nil
	}
	return items, *earliest, nil
}

// distribution is the locked quota row inside one transaction.
type distribution struct {
	settings    desktoprelease.Settings
	revision    int64
	updatedBy   *string
	updatedAt   *time.Time
	quota       float64
	round       int64
	pressured   bool
	totalsSince *time.Time
}

// lockDistribution reads the quota row FOR UPDATE: every change to tickets, the quota or the
// active release runs under this one lock.
func lockDistribution(ctx context.Context, tx pgx.Tx) (*distribution, error) {
	d := &distribution{settings: desktoprelease.DefaultSettings}
	var settings []byte
	var quota *float64
	if e := tx.QueryRow(ctx, `
		SELECT settings, revision, updated_by, updated_at, quota, round, round_pressured, totals_since
		FROM v2_desktop_distribution FOR UPDATE`).
		Scan(&settings, &d.revision, &d.updatedBy, &d.updatedAt, &quota, &d.round, &d.pressured, &d.totalsSince); e != nil {
		return nil, fmt.Errorf("lock desktop distribution: %w", e)
	}
	if settings != nil {
		if e := json.Unmarshal(settings, &d.settings); e != nil {
			return nil, fmt.Errorf("decode desktop distribution settings: %w", e)
		}
	}
	d.quota = float64(d.settings.MinConcurrent)
	if quota != nil {
		d.quota = *quota
	}
	return d, nil
}

func (d *distribution) save(ctx context.Context, tx pgx.Tx) error {
	if _, e := tx.Exec(ctx, `UPDATE v2_desktop_distribution SET quota = $1, round = $2, round_pressured = $3, totals_since = $4`,
		d.quota, d.round, d.pressured, d.totalsSince); e != nil {
		return fmt.Errorf("save desktop distribution: %w", e)
	}
	return nil
}

func (d *distribution) newRound() {
	d.round++
	d.pressured = false
}

// adjust moves the quota and records the change when the whole number changes.
func (d *distribution) adjust(ctx context.Context, tx pgx.Tx, to float64, reason string, now time.Time) error {
	from := int(d.quota)
	d.quota = to
	if int(to) == from {
		return nil
	}
	if _, e := tx.Exec(ctx, `INSERT INTO v2_desktop_quota_changes (at, from_quota, to_quota, reason) VALUES ($1, $2, $3, $4)`,
		now, from, int(to), reason); e != nil {
		return fmt.Errorf("record desktop quota change: %w", e)
	}
	return nil
}

// sample counts one finished ticket at most once. Only a ticket issued in the current round under
// automatic mode is a sample of it: tickets from before the quota last changed reflect the old
// quota. A full round is evaluated and starts the next.
func (d *distribution) sample(ctx context.Context, tx pgx.Tx, id string, round int64, ok bool, duration time.Duration, now time.Time) error {
	counts := round == d.round && d.settings.Mode == desktoprelease.ModeAuto
	var sampleOK *bool
	var sampleMS *int64
	if counts {
		ms := duration.Milliseconds()
		sampleOK, sampleMS = &ok, &ms
	}
	if _, e := tx.Exec(ctx, `UPDATE v2_desktop_tickets SET sampled = true, sample_ok = $2, sample_ms = $3 WHERE id = $1`, id, sampleOK, sampleMS); e != nil {
		return fmt.Errorf("sample desktop ticket: %w", e)
	}
	if !counts {
		return nil
	}
	rows, e := tx.Query(ctx, `SELECT sample_ok, sample_ms FROM v2_desktop_tickets WHERE round = $1 AND sample_ok IS NOT NULL`, d.round)
	if e != nil {
		return fmt.Errorf("read desktop samples: %w", e)
	}
	samples, e := pgx.CollectRows(rows, func(row pgx.CollectableRow) (desktoprelease.Sample, error) {
		var x desktoprelease.Sample
		var ms int64
		e := row.Scan(&x.OK, &ms)
		x.Duration = time.Duration(ms) * time.Millisecond
		return x, e
	})
	if e != nil {
		return fmt.Errorf("read desktop samples: %w", e)
	}
	if len(samples) < d.settings.SampleSize {
		return nil
	}
	next, reason := d.settings.Evaluate(d.quota, samples, d.pressured)
	if reason != "" {
		if e := d.adjust(ctx, tx, next, reason, now); e != nil {
			return e
		}
	}
	d.newRound()
	return nil
}

// expire turns unreported tickets past their expiry into failed samples and prunes tickets, quota
// changes and waits past retention. It runs wherever tickets are read or written, so nothing needs
// a background job.
func (d *distribution) expire(ctx context.Context, tx pgx.Tx, now time.Time) error {
	rows, e := tx.Query(ctx, `
		UPDATE v2_desktop_tickets SET result = 'expired', finished_at = expires_at
		WHERE result IS NULL AND expires_at <= $1
		RETURNING id, round, issued_at, expires_at`, now)
	if e != nil {
		return fmt.Errorf("expire desktop tickets: %w", e)
	}
	type expired struct {
		id              string
		round           int64
		issued, expires time.Time
	}
	items, e := pgx.CollectRows(rows, func(row pgx.CollectableRow) (expired, error) {
		var x expired
		return x, row.Scan(&x.id, &x.round, &x.issued, &x.expires)
	})
	if e != nil {
		return fmt.Errorf("expire desktop tickets: %w", e)
	}
	slices.SortFunc(items, func(a, b expired) int { return a.expires.Compare(b.expires) })
	for _, x := range items {
		if e := d.sample(ctx, tx, x.id, x.round, false, x.expires.Sub(x.issued), now); e != nil {
			return e
		}
	}
	for _, q := range []struct {
		sql string
		at  time.Time
	}{
		{`DELETE FROM v2_desktop_tickets WHERE issued_at < $1`, now.Add(-desktopTicketRetention)},
		{`DELETE FROM v2_desktop_quota_changes WHERE at < $1`, now.Add(-desktopTicketRetention)},
		{`DELETE FROM v2_desktop_download_waits WHERE at < $1`, now.Add(-time.Duration(d.settings.RetryMaxSeconds) * time.Second)},
	} {
		if _, e := tx.Exec(ctx, q.sql, q.at); e != nil {
			return fmt.Errorf("prune desktop distribution: %w", e)
		}
	}
	return nil
}

// typicalDownload is the median of the 20 most recent successful downloads.
func typicalDownload(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}) (*int64, error) {
	rows, e := q.Query(ctx, `SELECT duration_ms FROM v2_desktop_tickets WHERE result = 'succeeded' AND duration_ms IS NOT NULL ORDER BY issued_at DESC LIMIT 20`)
	if e != nil {
		return nil, fmt.Errorf("read desktop downloads: %w", e)
	}
	ms, e := pgx.CollectRows(rows, pgx.RowTo[int64])
	if e != nil {
		return nil, fmt.Errorf("read desktop downloads: %w", e)
	}
	durations := make([]time.Duration, len(ms))
	for i, m := range ms {
		durations[i] = time.Duration(m) * time.Millisecond
	}
	median, ok := desktoprelease.Median(durations)
	if !ok {
		return nil, nil
	}
	v := median.Milliseconds()
	return &v, nil
}

// DesktopTicketRequest asks to download version's package for target.
type DesktopTicketRequest struct {
	Install, Version, Target string
}

// DesktopTicketGrant answers a ticket request: granted with a ticket, or told to wait.
type DesktopTicketGrant struct {
	Status     string     `json:"status"`
	Ticket     string     `json:"ticket,omitempty"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
	RetryAfter int        `json:"retryAfter,omitempty"`
}

// DesktopDownloadPackage returns the package a download may fetch: the active release's package
// for target, when install holds a ticket for that version and target that is neither reported
// nor expired. A version other than the active release, or a target it has no package for, is
// ErrDesktopVersionNotActive; no such ticket is ErrDesktopTicketRequired.
func (s *Store) DesktopDownloadPackage(ctx context.Context, install, version, target string, now time.Time) (desktoprelease.Package, error) {
	active, e := s.ActiveDesktopRelease(ctx)
	if errors.Is(e, ErrNotFound) {
		return desktoprelease.Package{}, ErrDesktopVersionNotActive
	}
	if e != nil {
		return desktoprelease.Package{}, e
	}
	p, ok := active.Packages[target]
	if active.Version != version || !ok {
		return desktoprelease.Package{}, ErrDesktopVersionNotActive
	}
	var held bool
	if e := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM v2_desktop_tickets
			WHERE install = $1 AND version = $2 AND target = $3 AND result IS NULL AND expires_at > $4)`,
		install, version, target, now).Scan(&held); e != nil {
		return desktoprelease.Package{}, fmt.Errorf("read desktop ticket: %w", e)
	}
	if !held {
		return desktoprelease.Package{}, ErrDesktopTicketRequired
	}
	return p, nil
}

// GrantDesktopTicket issues a download ticket while fewer valid tickets (unexpired and unreported)
// than the quota are out, and otherwise tells the install to come back later. An install already
// holding a valid ticket for the same version and target gets that ticket again; a reported or
// expired ticket is never handed out again. Lowering the quota revokes no ticket already issued. A version other than the active release (or a target it has no package for) is
// ErrDesktopVersionNotActive. random, in [0, 1), spreads the retry times.
func (s *Store) GrantDesktopTicket(ctx context.Context, req DesktopTicketRequest, now time.Time, random float64) (DesktopTicketGrant, error) {
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return DesktopTicketGrant{}, e
	}
	defer tx.Rollback(ctx)
	d, e := lockDistribution(ctx, tx)
	if e != nil {
		return DesktopTicketGrant{}, e
	}
	active, e := activeDesktopVersion(ctx, tx)
	if e != nil {
		return DesktopTicketGrant{}, e
	}
	if active == nil || *active != req.Version {
		return DesktopTicketGrant{}, ErrDesktopVersionNotActive
	}
	var hasTarget bool
	if e := tx.QueryRow(ctx, `SELECT packages ? $2 FROM v2_desktop_releases WHERE version = $1`, req.Version, req.Target).Scan(&hasTarget); e != nil {
		return DesktopTicketGrant{}, fmt.Errorf("read desktop release: %w", e)
	}
	if !hasTarget {
		return DesktopTicketGrant{}, ErrDesktopVersionNotActive
	}
	if e := d.expire(ctx, tx, now); e != nil {
		return DesktopTicketGrant{}, e
	}
	var grant DesktopTicketGrant
	var expires time.Time
	e = tx.QueryRow(ctx, `
		SELECT id, expires_at FROM v2_desktop_tickets
		WHERE install = $1 AND version = $2 AND target = $3 AND result IS NULL AND expires_at > $4
		ORDER BY issued_at DESC LIMIT 1`, req.Install, req.Version, req.Target, now).
		Scan(&grant.Ticket, &expires)
	switch {
	case e == nil:
		grant.Status, grant.ExpiresAt = "granted", &expires
		if e := d.save(ctx, tx); e != nil {
			return DesktopTicketGrant{}, e
		}
		return grant, tx.Commit(ctx)
	case !errors.Is(e, pgx.ErrNoRows):
		return DesktopTicketGrant{}, fmt.Errorf("read desktop ticket: %w", e)
	}
	var downloading int
	if e := tx.QueryRow(ctx, `SELECT count(*) FROM v2_desktop_tickets WHERE result IS NULL AND expires_at > $1`, now).Scan(&downloading); e != nil {
		return DesktopTicketGrant{}, fmt.Errorf("count desktop downloads: %w", e)
	}
	limit, limited := d.settings.Limit(d.quota)
	if limited && downloading >= limit {
		d.pressured = true
		if _, e := tx.Exec(ctx, `INSERT INTO v2_desktop_download_waits (install, at) VALUES ($1, $2) ON CONFLICT (install) DO UPDATE SET at = excluded.at`, req.Install, now); e != nil {
			return DesktopTicketGrant{}, fmt.Errorf("record desktop wait: %w", e)
		}
		var waiting int
		if e := tx.QueryRow(ctx, `SELECT count(*) FROM v2_desktop_download_waits`).Scan(&waiting); e != nil {
			return DesktopTicketGrant{}, fmt.Errorf("count desktop waits: %w", e)
		}
		typical, e := typicalDownload(ctx, tx)
		if e != nil {
			return DesktopTicketGrant{}, e
		}
		var t time.Duration
		if typical != nil {
			t = time.Duration(*typical) * time.Millisecond
		}
		grant = DesktopTicketGrant{Status: "wait", RetryAfter: d.settings.RetryAfter(t, waiting, limit, random)}
		if e := d.save(ctx, tx); e != nil {
			return DesktopTicketGrant{}, e
		}
		return grant, tx.Commit(ctx)
	}
	id, e := ticketID()
	if e != nil {
		return DesktopTicketGrant{}, e
	}
	expires = now.Add(time.Duration(d.settings.TicketTTLSeconds) * time.Second)
	if _, e := tx.Exec(ctx, `
		INSERT INTO v2_desktop_tickets (id, install, version, target, round, issued_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, req.Install, req.Version, req.Target, d.round, now, expires); e != nil {
		return DesktopTicketGrant{}, fmt.Errorf("issue desktop ticket: %w", e)
	}
	if _, e := tx.Exec(ctx, `DELETE FROM v2_desktop_download_waits WHERE install = $1`, req.Install); e != nil {
		return DesktopTicketGrant{}, fmt.Errorf("clear desktop wait: %w", e)
	}
	if d.totalsSince == nil {
		d.totalsSince = &now
	}
	if e := d.save(ctx, tx); e != nil {
		return DesktopTicketGrant{}, e
	}
	return DesktopTicketGrant{Status: "granted", Ticket: id, ExpiresAt: &expires}, tx.Commit(ctx)
}

func ticketID() (string, error) {
	var b [12]byte
	if _, e := rand.Read(b[:]); e != nil {
		return "", fmt.Errorf("desktop ticket: %w", e)
	}
	return "t_" + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// DesktopTicketReport is what a desktop reports after downloading with a ticket.
type DesktopTicketReport struct {
	Succeeded bool
	Bytes     *int64
	Duration  *time.Duration
	Error     string
}

// ReportDesktopTicket records a ticket's outcome. Only the first report counts; repeats are
// accepted and ignored. A report after the ticket expired is kept for reference, but the ticket
// stays expired (a failure) and the expiry remains its only quota sample. An unknown ticket is ErrNotFound.
func (s *Store) ReportDesktopTicket(ctx context.Context, id string, r DesktopTicketReport, now time.Time) error {
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	d, e := lockDistribution(ctx, tx)
	if e != nil {
		return e
	}
	if e := d.expire(ctx, tx, now); e != nil {
		return e
	}
	var round int64
	var reported *time.Time
	var sampled bool
	e = tx.QueryRow(ctx, `SELECT round, reported_at, sampled FROM v2_desktop_tickets WHERE id = $1 FOR UPDATE`, id).Scan(&round, &reported, &sampled)
	if errors.Is(e, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if e != nil {
		return fmt.Errorf("read desktop ticket: %w", e)
	}
	if reported == nil {
		if e := d.record(ctx, tx, id, round, sampled, r, now); e != nil {
			return e
		}
	}
	// expire may have closed a round even when this report is a repeat, so the distribution is
	// saved on every path.
	if e := d.save(ctx, tx); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

// record stores a ticket's first report and samples it unless its expiry already did.
func (d *distribution) record(ctx context.Context, tx pgx.Tx, id string, round int64, sampled bool, r DesktopTicketReport, now time.Time) error {
	result := "failed"
	if r.Succeeded {
		result = "succeeded"
	}
	var ms *int64
	if r.Duration != nil {
		v := r.Duration.Milliseconds()
		ms = &v
	}
	var errorWord *string
	if r.Error != "" {
		errorWord = &r.Error
	}
	// A late report changes neither the recorded result nor the end of the download, which the
	// expiry already set.
	if _, e := tx.Exec(ctx, `
		UPDATE v2_desktop_tickets SET result = coalesce(result, $2), reported_result = $2, bytes = $3, duration_ms = $4,
			error = $5, finished_at = coalesce(finished_at, $6), reported_at = $6
		WHERE id = $1`, id, result, r.Bytes, ms, errorWord, now); e != nil {
		return fmt.Errorf("report desktop ticket: %w", e)
	}
	if !sampled {
		var d0 time.Duration
		if r.Duration != nil {
			d0 = *r.Duration
		}
		return d.sample(ctx, tx, id, round, r.Succeeded, d0, now)
	}
	return nil
}

// DesktopDownload is one ticket as the download page lists it, for maintainers only. It leaves
// out the ticket id: the id is what a desktop reports with, so whoever reads it could end that
// download. A late report's bytes, duration and error show here while Result stays expired.
type DesktopDownload struct {
	Install    string     `json:"install"`
	Version    string     `json:"version"`
	Result     *string    `json:"result,omitempty"`
	Bytes      *int64     `json:"bytes,omitempty"`
	DurationMs *int64     `json:"durationMs,omitempty"`
	Error      *string    `json:"error,omitempty"`
	IssuedAt   time.Time  `json:"issuedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

// DesktopDistribution is the state of downloads for the admin tool's download page.
type DesktopDistribution struct {
	Settings  desktoprelease.Settings `json:"settings"`
	Revision  int64                   `json:"revision"`
	UpdatedBy *string                 `json:"updatedBy,omitempty"`
	UpdatedAt *time.Time              `json:"updatedAt,omitempty"`
	Active    *string                 `json:"active"`
	// Window is the current quota; null when the mode sets no limit.
	Window      *int   `json:"window"`
	Downloading int    `json:"downloading"`
	Waiting     int    `json:"waiting"`
	MedianMs    *int64 `json:"medianMs"`
	// PackageSize is the active release's package size, to turn durations into speeds.
	PackageSize *int64 `json:"packageSize"`
	Totals      struct {
		Since     *time.Time `json:"since"`
		Granted   int        `json:"granted"`
		Succeeded int        `json:"succeeded"`
		Failed    int        `json:"failed"`
		Expired   int        `json:"expired"`
	} `json:"totals"`
	History []DesktopDistributionPoint `json:"history"`
	// Recent is the latest downloads one by one. The server leaves it out (nil) for anyone not a
	// maintainer, who sees only the totals above; a maintainer always gets an array, even empty.
	Recent      []DesktopDownload        `json:"recent,omitzero"`
	Adjustments []DesktopQuotaChange     `json:"adjustments"`
	Versions    []DesktopVersionInstalls `json:"versions"`
}

// DesktopDistributionPoint is one minute of the last hour.
type DesktopDistributionPoint struct {
	At          time.Time `json:"at"`
	Window      *int      `json:"window"`
	Downloading int       `json:"downloading"`
}

// DesktopQuotaChange is one quota change and why.
type DesktopQuotaChange struct {
	At     time.Time `json:"at"`
	From   int       `json:"from"`
	To     int       `json:"to"`
	Reason string    `json:"reason"`
}

// DesktopVersionInstalls counts installs seen in the last 7 days by the version they run.
type DesktopVersionInstalls struct {
	Version  string `json:"version"`
	Installs int    `json:"installs"`
}

// DesktopDistribution reads the download state, expiring tickets first.
func (s *Store) DesktopDistribution(ctx context.Context, now time.Time) (DesktopDistribution, error) {
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return DesktopDistribution{}, e
	}
	defer tx.Rollback(ctx)
	d, e := lockDistribution(ctx, tx)
	if e != nil {
		return DesktopDistribution{}, e
	}
	if e := d.expire(ctx, tx, now); e != nil {
		return DesktopDistribution{}, e
	}
	if e := d.save(ctx, tx); e != nil {
		return DesktopDistribution{}, e
	}
	view, e := d.view(ctx, tx, now)
	if e != nil {
		return DesktopDistribution{}, e
	}
	return view, tx.Commit(ctx)
}

func (d *distribution) view(ctx context.Context, tx pgx.Tx, now time.Time) (DesktopDistribution, error) {
	v := DesktopDistribution{Settings: d.settings, Revision: d.revision, UpdatedBy: d.updatedBy, UpdatedAt: d.updatedAt,
		History: []DesktopDistributionPoint{}, Recent: []DesktopDownload{}, Adjustments: []DesktopQuotaChange{}, Versions: []DesktopVersionInstalls{}}
	limit, limited := d.settings.Limit(d.quota)
	if limited {
		v.Window = &limit
	}
	active, e := activeDesktopVersion(ctx, tx)
	if e != nil {
		return v, e
	}
	v.Active = active
	if active != nil {
		var packages []byte
		if e := tx.QueryRow(ctx, `SELECT packages FROM v2_desktop_releases WHERE version = $1`, *active).Scan(&packages); e != nil {
			return v, fmt.Errorf("read desktop release: %w", e)
		}
		var items map[string]desktoprelease.Package
		if e := json.Unmarshal(packages, &items); e != nil {
			return v, fmt.Errorf("decode desktop packages: %w", e)
		}
		v.PackageSize = packageSize(items)
	}
	if e := tx.QueryRow(ctx, `SELECT count(*) FROM v2_desktop_tickets WHERE result IS NULL`).Scan(&v.Downloading); e != nil {
		return v, fmt.Errorf("count desktop downloads: %w", e)
	}
	if e := tx.QueryRow(ctx, `SELECT count(*) FROM v2_desktop_download_waits`).Scan(&v.Waiting); e != nil {
		return v, fmt.Errorf("count desktop waits: %w", e)
	}
	if v.MedianMs, e = typicalDownload(ctx, tx); e != nil {
		return v, e
	}
	v.Totals.Since = d.totalsSince
	if d.totalsSince != nil {
		if e := tx.QueryRow(ctx, `
			SELECT count(*), count(*) FILTER (WHERE result = 'succeeded'), count(*) FILTER (WHERE result = 'failed'), count(*) FILTER (WHERE result = 'expired')
			FROM v2_desktop_tickets WHERE issued_at >= $1`, *d.totalsSince).
			Scan(&v.Totals.Granted, &v.Totals.Succeeded, &v.Totals.Failed, &v.Totals.Expired); e != nil {
			return v, fmt.Errorf("count desktop tickets: %w", e)
		}
	}
	// One point per minute of the last hour, each the state at the end of its minute: the quota
	// from the change log, the downloads from ticket lifetimes. The quota follows the current mode.
	end := now.UTC().Truncate(time.Minute)
	rows, e := tx.Query(ctx, `
		SELECT m.at,
			coalesce(
				(SELECT to_quota FROM v2_desktop_quota_changes c WHERE c.at <= least(m.at + interval '1 minute', $2) ORDER BY c.at DESC, c.id DESC LIMIT 1),
				(SELECT from_quota FROM v2_desktop_quota_changes c WHERE c.at > least(m.at + interval '1 minute', $2) ORDER BY c.at, c.id LIMIT 1),
				$3),
			(SELECT count(*) FROM v2_desktop_tickets t
				WHERE t.issued_at <= least(m.at + interval '1 minute', $2) AND t.issued_at > $1 - interval '1 day'
					AND (t.finished_at IS NULL OR t.finished_at > least(m.at + interval '1 minute', $2)))
		FROM generate_series($1::timestamptz, $1::timestamptz + interval '59 minutes', interval '1 minute') AS m(at)
		ORDER BY m.at`, end.Add(-59*time.Minute), now, int(d.quota))
	if e != nil {
		return v, fmt.Errorf("read desktop history: %w", e)
	}
	v.History, e = pgx.CollectRows(rows, func(row pgx.CollectableRow) (DesktopDistributionPoint, error) {
		var p DesktopDistributionPoint
		var quota int
		e := row.Scan(&p.At, &quota, &p.Downloading)
		p.At = p.At.UTC()
		switch d.settings.Mode {
		case desktoprelease.ModeAuto:
			p.Window = &quota
		case desktoprelease.ModeFixed:
			fixed := d.settings.FixedConcurrent
			p.Window = &fixed
		}
		return p, e
	})
	if e != nil {
		return v, fmt.Errorf("read desktop history: %w", e)
	}
	rows, e = tx.Query(ctx, `
		SELECT install, version, result, bytes, duration_ms, error, issued_at, finished_at
		FROM v2_desktop_tickets ORDER BY issued_at DESC, id LIMIT 50`)
	if e != nil {
		return v, fmt.Errorf("read desktop downloads: %w", e)
	}
	v.Recent, e = pgx.CollectRows(rows, func(row pgx.CollectableRow) (DesktopDownload, error) {
		var x DesktopDownload
		return x, row.Scan(&x.Install, &x.Version, &x.Result, &x.Bytes, &x.DurationMs, &x.Error, &x.IssuedAt, &x.FinishedAt)
	})
	if e != nil {
		return v, fmt.Errorf("read desktop downloads: %w", e)
	}
	rows, e = tx.Query(ctx, `SELECT at, from_quota, to_quota, reason FROM v2_desktop_quota_changes ORDER BY at DESC, id DESC LIMIT 20`)
	if e != nil {
		return v, fmt.Errorf("read desktop quota changes: %w", e)
	}
	v.Adjustments, e = pgx.CollectRows(rows, func(row pgx.CollectableRow) (DesktopQuotaChange, error) {
		var x DesktopQuotaChange
		return x, row.Scan(&x.At, &x.From, &x.To, &x.Reason)
	})
	if e != nil {
		return v, fmt.Errorf("read desktop quota changes: %w", e)
	}
	rows, e = tx.Query(ctx, `SELECT version, count(*) FROM v2_desktop_clients WHERE last_seen >= $1 GROUP BY version`, now.Add(-7*24*time.Hour))
	if e != nil {
		return v, fmt.Errorf("read desktop clients: %w", e)
	}
	v.Versions, e = pgx.CollectRows(rows, func(row pgx.CollectableRow) (DesktopVersionInstalls, error) {
		var x DesktopVersionInstalls
		return x, row.Scan(&x.Version, &x.Installs)
	})
	if e != nil {
		return v, fmt.Errorf("read desktop clients: %w", e)
	}
	slices.SortFunc(v.Versions, func(a, b DesktopVersionInstalls) int {
		if desktoprelease.ValidVersion(a.Version) && desktoprelease.ValidVersion(b.Version) {
			return desktoprelease.CompareVersions(b.Version, a.Version)
		}
		return compareStrings(b.Version, a.Version)
	})
	return v, nil
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// packageSize is the size of the Windows package, the one most desktops download, or else of the
// first platform by name.
func packageSize(items map[string]desktoprelease.Package) *int64 {
	if p, ok := items["windows-x86_64"]; ok {
		return &p.Size
	}
	keys := make([]string, 0, len(items))
	for k := range items {
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil
	}
	slices.Sort(keys)
	size := items[keys[0]].Size
	return &size
}

// UpdateDesktopDistributionSettings replaces the quota parameters when revision is still the
// current one (else ErrDesktopSettingsChanged); fields the object omits keep their value. Invalid
// parameters are a *desktoprelease.SettingsError. The quota moves into new bounds, and a mode
// change starts a new round.
func (s *Store) UpdateDesktopDistributionSettings(ctx context.Context, raw json.RawMessage, revision int64, actor User, now time.Time) (DesktopDistribution, error) {
	tx, e := s.pool.Begin(ctx)
	if e != nil {
		return DesktopDistribution{}, e
	}
	defer tx.Rollback(ctx)
	d, e := lockDistribution(ctx, tx)
	if e != nil {
		return DesktopDistribution{}, e
	}
	if revision != d.revision {
		return DesktopDistribution{}, ErrDesktopSettingsChanged
	}
	next, e := desktoprelease.ParseSettings(raw, d.settings)
	if e != nil {
		return DesktopDistribution{}, e
	}
	before := d.settings
	d.settings = next
	if clamped := next.Clamp(d.quota); clamped != d.quota {
		if e := d.adjust(ctx, tx, clamped, desktoprelease.ReasonSettingsChanged, now); e != nil {
			return DesktopDistribution{}, e
		}
	}
	if before.Mode != next.Mode {
		d.newRound()
	}
	encoded, e := json.Marshal(next)
	if e != nil {
		return DesktopDistribution{}, e
	}
	d.revision++
	d.updatedBy, d.updatedAt = &actor.DisplayName, &now
	if _, e := tx.Exec(ctx, `UPDATE v2_desktop_distribution SET settings = $1::jsonb, revision = $2, updated_by_id = $3, updated_by = $4, updated_at = $5`,
		string(encoded), d.revision, actor.ID, actor.DisplayName, now); e != nil {
		return DesktopDistribution{}, fmt.Errorf("save desktop distribution settings: %w", e)
	}
	if e := d.expire(ctx, tx, now); e != nil {
		return DesktopDistribution{}, e
	}
	if e := d.save(ctx, tx); e != nil {
		return DesktopDistribution{}, e
	}
	view, e := d.view(ctx, tx, now)
	if e != nil {
		return DesktopDistribution{}, e
	}
	return view, tx.Commit(ctx)
}

// DesktopStorageRecord is storage registered through the API. Storage carries the access key but
// never the secret key, which only Sealed holds, encrypted.
type DesktopStorageRecord struct {
	Storage   desktoprelease.Storage
	Sealed    []byte
	Revision  int64
	UpdatedBy string
	UpdatedAt time.Time
}

// DesktopStorage returns the registered storage, or ErrNotFound when none is registered.
func (s *Store) DesktopStorage(ctx context.Context) (DesktopStorageRecord, error) {
	var r DesktopStorageRecord
	st := &r.Storage
	e := s.pool.QueryRow(ctx, `
		SELECT endpoint, bucket, prefix, access_key, sealed_keys, revision, updated_by, updated_at
		FROM v2_desktop_release_storage`).
		Scan(&st.Endpoint, &st.Bucket, &st.Prefix, &st.AccessKey, &r.Sealed, &r.Revision, &r.UpdatedBy, &r.UpdatedAt)
	if errors.Is(e, pgx.ErrNoRows) {
		return DesktopStorageRecord{}, ErrNotFound
	}
	if e != nil {
		return DesktopStorageRecord{}, fmt.Errorf("read desktop storage: %w", e)
	}
	return r, nil
}

// SaveDesktopStorage registers or replaces the storage when expected is still its revision (0 when
// none is registered), else ErrDesktopSettingsChanged. Only r.Storage's non-secret fields and
// r.Sealed are written.
func (s *Store) SaveDesktopStorage(ctx context.Context, r DesktopStorageRecord, expected int64, actor User, now time.Time) (DesktopStorageRecord, error) {
	st := r.Storage
	var tag pgconn.CommandTag
	var e error
	if expected == 0 {
		tag, e = s.pool.Exec(ctx, `
			INSERT INTO v2_desktop_release_storage (endpoint, bucket, prefix, access_key, sealed_keys, revision, updated_by_id, updated_by, updated_at)
			VALUES ($1, $2, $3, $4, $5, 1, $6, $7, $8) ON CONFLICT (singleton) DO NOTHING`,
			st.Endpoint, st.Bucket, st.Prefix, st.AccessKey, r.Sealed, actor.ID, actor.DisplayName, now)
	} else {
		tag, e = s.pool.Exec(ctx, `
			UPDATE v2_desktop_release_storage SET endpoint = $1, bucket = $2, prefix = $3,
				access_key = $4, sealed_keys = $5, revision = revision + 1, updated_by_id = $6, updated_by = $7, updated_at = $8
			WHERE revision = $9`,
			st.Endpoint, st.Bucket, st.Prefix, st.AccessKey, r.Sealed, actor.ID, actor.DisplayName, now, expected)
	}
	if e != nil {
		return DesktopStorageRecord{}, fmt.Errorf("save desktop storage: %w", e)
	}
	if tag.RowsAffected() == 0 {
		return DesktopStorageRecord{}, ErrDesktopSettingsChanged
	}
	return s.DesktopStorage(ctx)
}

// DesktopTeamSettings are the team's shared admin tool settings.
type DesktopTeamSettings struct {
	Intranet  desktoprelease.Sources `json:"intranet"`
	Revision  int64                  `json:"revision"`
	UpdatedBy *string                `json:"updatedBy,omitempty"`
	UpdatedAt *time.Time             `json:"updatedAt,omitempty"`
}

// DesktopTeamSettings returns the shared settings; never saved means empty at revision 0.
func (s *Store) DesktopTeamSettings(ctx context.Context) (DesktopTeamSettings, error) {
	var t DesktopTeamSettings
	var raw []byte
	e := s.pool.QueryRow(ctx, `SELECT intranet, revision, updated_by, updated_at FROM v2_desktop_team_settings`).Scan(&raw, &t.Revision, &t.UpdatedBy, &t.UpdatedAt)
	if errors.Is(e, pgx.ErrNoRows) {
		return DesktopTeamSettings{}, nil
	}
	if e != nil {
		return DesktopTeamSettings{}, fmt.Errorf("read desktop team settings: %w", e)
	}
	if e := json.Unmarshal(raw, &t.Intranet); e != nil {
		return DesktopTeamSettings{}, fmt.Errorf("decode desktop team settings: %w", e)
	}
	return t, nil
}

// SaveDesktopTeamSettings replaces the shared settings when revision is still the current one, else
// ErrDesktopSettingsChanged.
func (s *Store) SaveDesktopTeamSettings(ctx context.Context, intranet desktoprelease.Sources, revision int64, actor User, now time.Time) (DesktopTeamSettings, error) {
	raw, e := json.Marshal(intranet)
	if e != nil {
		return DesktopTeamSettings{}, e
	}
	var tag pgconn.CommandTag
	if revision == 0 {
		tag, e = s.pool.Exec(ctx, `
			INSERT INTO v2_desktop_team_settings (intranet, revision, updated_by_id, updated_by, updated_at)
			VALUES ($1::jsonb, 1, $2, $3, $4) ON CONFLICT (singleton) DO NOTHING`, string(raw), actor.ID, actor.DisplayName, now)
	} else {
		tag, e = s.pool.Exec(ctx, `
			UPDATE v2_desktop_team_settings SET intranet = $1::jsonb, revision = revision + 1, updated_by_id = $2, updated_by = $3, updated_at = $4
			WHERE revision = $5`, string(raw), actor.ID, actor.DisplayName, now, revision)
	}
	if e != nil {
		return DesktopTeamSettings{}, fmt.Errorf("save desktop team settings: %w", e)
	}
	if tag.RowsAffected() == 0 {
		return DesktopTeamSettings{}, ErrDesktopSettingsChanged
	}
	return s.DesktopTeamSettings(ctx)
}
