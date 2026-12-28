package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/wanglongan587/cloud/v2-server/internal/desktoprelease"
	"github.com/wanglongan587/cloud/v2-server/internal/store"
)

// The desktop release routes are outside api/openapi.json; desktop-releases.openapi.json describes
// them. /api/v2/desktop-updates is what desktops call to update, so it needs no login;
// /api/v2/desktop-releases is what an external admin tool calls to publish releases. Neither names
// a tenant: there is one desktop for the whole deployment.

// desktopReleaseStore is the part of the database desktop updates need.
type desktopReleaseStore interface {
	DesktopReleases(ctx context.Context) ([]store.DesktopRelease, error)
	ActiveDesktopRelease(ctx context.Context) (store.DesktopRelease, error)
	CreateDesktopRelease(ctx context.Context, r desktoprelease.Release, actor store.User, now time.Time) (store.DesktopRelease, error)
	DeleteDesktopRelease(ctx context.Context, version string) error
	DesktopReleaseEverActive(ctx context.Context, version string) (bool, error)
	ActivateDesktopRelease(ctx context.Context, version, expected *string, actor store.User, now time.Time) error
	DesktopActivations(ctx context.Context) ([]store.DesktopActivation, error)
	RecordDesktopCheck(ctx context.Context, install, version string, now time.Time) error
	DesktopCheckins(ctx context.Context, since time.Time) ([]desktoprelease.Checkin, time.Time, error)
	GrantDesktopTicket(ctx context.Context, req store.DesktopTicketRequest, now time.Time, random float64) (store.DesktopTicketGrant, error)
	ReportDesktopTicket(ctx context.Context, id string, r store.DesktopTicketReport, now time.Time) error
	DesktopDownloadPackage(ctx context.Context, install, version, target string, now time.Time) (desktoprelease.Package, error)
	DesktopDistribution(ctx context.Context, now time.Time) (store.DesktopDistribution, error)
	UpdateDesktopDistributionSettings(ctx context.Context, raw json.RawMessage, revision int64, actor store.User, now time.Time) (store.DesktopDistribution, error)
	DesktopStorage(ctx context.Context) (store.DesktopStorageRecord, error)
	SaveDesktopStorage(ctx context.Context, r store.DesktopStorageRecord, expected int64, actor store.User, now time.Time) (store.DesktopStorageRecord, error)
	DesktopTeamSettings(ctx context.Context) (store.DesktopTeamSettings, error)
	SaveDesktopTeamSettings(ctx context.Context, intranet desktoprelease.Sources, revision int64, actor store.User, now time.Time) (store.DesktopTeamSettings, error)
}

func (h *handler) desktopReleaseRoutes(rt *router) {
	rt.public("GET /api/v2/desktop-updates/latest", h.desktopLatest)
	rt.public("POST /api/v2/desktop-updates/tickets", h.desktopTicket)
	rt.public("POST /api/v2/desktop-updates/tickets/{ticket}/report", h.desktopTicketReport)
	rt.public("GET /api/v2/desktop-updates/download", h.desktopDownload)
	const base = "/api/v2/desktop-releases"
	rt.session("GET "+base, h.listDesktopReleases)
	rt.session("POST "+base, h.createDesktopRelease)
	rt.session("DELETE "+base+"/{version}", h.deleteDesktopRelease)
	rt.session("PUT "+base+"/active", h.activateDesktopRelease)
	rt.session("GET "+base+"/activations", h.desktopActivations)
	rt.session("GET "+base+"/distribution", h.desktopDistribution)
	rt.session("PUT "+base+"/distribution/settings", h.desktopDistributionSettings)
	rt.session("GET "+base+"/storage", h.desktopStorage)
	rt.session("PUT "+base+"/storage", h.saveDesktopStorage)
	rt.session("POST "+base+"/uploads", h.desktopUpload)
	rt.session("POST "+base+"/uploads/probe", h.desktopUploadProbe)
	rt.session("DELETE "+base+"/uploads/probe", h.deleteDesktopProbe)
	rt.session("POST "+base+"/downloads/sign", h.signDesktopDownload)
	rt.session("GET "+base+"/team-settings", h.desktopTeamSettings)
	rt.session("PUT "+base+"/team-settings", h.saveDesktopTeamSettings)
	rt.session("GET "+base+"/stats", h.desktopStats)
}

func (h *handler) desktopReleases(w http.ResponseWriter) (desktopReleaseStore, bool) {
	w.Header().Set("Cache-Control", "no-store")
	s, ok := h.store.(desktopReleaseStore)
	if !ok {
		fault(w, http.StatusServiceUnavailable, "desktop_releases_unavailable")
	}
	return s, ok
}

// maintainer refuses a change from an account outside V2_DESKTOP_RELEASE_MAINTAINERS; an empty
// list refuses every change.
func (h *handler) maintainer(w http.ResponseWriter, u store.User) bool {
	if h.opts.DesktopReleases.IsMaintainer(u.ID) {
		return true
	}
	fault(w, http.StatusForbidden, "not_maintainer")
	return false
}

// decodeLenient decodes one small JSON object, ignoring unknown fields: desktops already
// installed must keep working when a later desktop sends more.
func decodeLenient(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	if d.Decode(v) != nil || d.Decode(&struct{}{}) != io.EOF {
		return false
	}
	return true
}

// desktopLatest answers a desktop's update check in the format of the latest.json the GitHub
// release carries, plus "download": {"ticket": true} telling the desktop to ask for a ticket
// before downloading. The package url points back at this server's download route, which checks
// the ticket and redirects to a short-lived link into the private bucket. No active release, or none for this platform, is 204: nothing to update,
// not a failed check. A check carrying install is recorded for the statistics whatever the answer.
func (h *handler) desktopLatest(w http.ResponseWriter, r *http.Request) {
	s, ok := h.desktopReleases(w)
	if !ok {
		return
	}
	q := r.URL.Query()
	install := q.Get("install")
	if desktoprelease.ValidInstall(install) {
		current := q.Get("current")
		if !desktoprelease.ValidVersion(current) {
			current = ""
		}
		if e := s.RecordDesktopCheck(r.Context(), install, current, h.now()); e != nil {
			// Statistics must never fail an update check.
			slog.Warn("record desktop update check", "error", e)
		}
	}
	target, e := desktoprelease.TargetName(q.Get("target"), q.Get("arch"))
	if e != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	release, e := s.ActiveDesktopRelease(r.Context())
	if errors.Is(e, store.ErrNotFound) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if e != nil {
		internal(w, "active desktop release", e)
		return
	}
	p, ok := release.Packages[target]
	if !desktoprelease.ValidInstall(install) {
		install = ""
	}
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	manifest := map[string]any{
		"version": release.Version,
		// The updater parses notes as a string and rejects the whole manifest otherwise; the
		// bilingual notes travel in ora_release_notes, as in the manifests desktop builds publish.
		"notes":     "Ora v" + release.Version,
		"pub_date":  release.CreatedAt.UTC().Format(time.RFC3339),
		"platforms": map[string]any{target: map[string]string{"url": h.downloadURL(r, release.Version, q.Get("target"), q.Get("arch"), install), "signature": p.Signature}},
		"download":  map[string]bool{"ticket": true},
	}
	if len(release.ReleaseNotes) > 0 && string(release.ReleaseNotes) != "null" {
		manifest["ora_release_notes"] = release.ReleaseNotes
	}
	writeJSON(w, http.StatusOK, manifest)
}

func (h *handler) desktopTicket(w http.ResponseWriter, r *http.Request) {
	s, ok := h.desktopReleases(w)
	if !ok {
		return
	}
	var in struct {
		Install string `json:"install"`
		Version string `json:"version"`
		Target  string `json:"target"`
	}
	if !decodeLenient(w, r, &in) || !desktoprelease.ValidInstall(in.Install) || !desktoprelease.ValidVersion(in.Version) || !desktoprelease.ValidTarget(in.Target) {
		fault(w, http.StatusBadRequest, "invalid_ticket_request")
		return
	}
	grant, e := s.GrantDesktopTicket(r.Context(), store.DesktopTicketRequest{Install: in.Install, Version: in.Version, Target: in.Target}, h.now(), rand.Float64())
	if errors.Is(e, store.ErrDesktopVersionNotActive) {
		fault(w, http.StatusConflict, "version_not_active")
		return
	}
	if e != nil {
		internal(w, "grant desktop ticket", e)
		return
	}
	writeJSON(w, http.StatusOK, grant)
}

var (
	ticketPattern    = regexp.MustCompile(`^t_[A-Za-z0-9_-]{1,64}$`)
	errorWordPattern = regexp.MustCompile(`^[a-z0-9_]{1,40}$`)
)

func (h *handler) desktopTicketReport(w http.ResponseWriter, r *http.Request) {
	s, ok := h.desktopReleases(w)
	if !ok {
		return
	}
	id := r.PathValue("ticket")
	if !ticketPattern.MatchString(id) {
		fault(w, http.StatusNotFound, "ticket_not_found")
		return
	}
	var in struct {
		Result     string `json:"result"`
		Bytes      *int64 `json:"bytes"`
		DurationMs *int64 `json:"durationMs"`
		Error      string `json:"error"`
	}
	if !decodeLenient(w, r, &in) || (in.Result != "succeeded" && in.Result != "failed") ||
		(in.Bytes != nil && *in.Bytes < 0) || (in.DurationMs != nil && *in.DurationMs < 0) ||
		(in.Error != "" && !errorWordPattern.MatchString(in.Error)) {
		fault(w, http.StatusBadRequest, "invalid_ticket_report")
		return
	}
	report := store.DesktopTicketReport{Succeeded: in.Result == "succeeded", Bytes: in.Bytes, Error: in.Error}
	if in.DurationMs != nil {
		d := time.Duration(*in.DurationMs) * time.Millisecond
		report.Duration = &d
	}
	e := s.ReportDesktopTicket(r.Context(), id, report, h.now())
	if errors.Is(e, store.ErrNotFound) {
		fault(w, http.StatusNotFound, "ticket_not_found")
		return
	}
	if e != nil {
		internal(w, "report desktop ticket", e)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// publicOrigin is the scheme and host desktops reach this server at: V2_PUBLIC_URL when set (as
// every deployment behind its HTTPS ingress sets it), else the request's own Host. The server has
// no notion of trusted proxies, so X-Forwarded-* headers are never consulted.
func (h *handler) publicOrigin(r *http.Request) string {
	if u := h.opts.PublicURL; u != nil {
		return u.Scheme + "://" + u.Host
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (h *handler) downloadURL(r *http.Request, version, target, arch, install string) string {
	q := url.Values{"version": {version}, "target": {target}, "arch": {arch}}
	if install != "" {
		q.Set("install", install)
	}
	return h.publicOrigin(r) + "/api/v2/desktop-updates/download?" + q.Encode()
}

// desktopDownload lets an install holding a live ticket fetch its package: it redirects to a
// 15-minute presigned GET of the package in the private bucket. The updater follows the redirect.
func (h *handler) desktopDownload(w http.ResponseWriter, r *http.Request) {
	s, ok := h.desktopReleases(w)
	if !ok {
		return
	}
	q := r.URL.Query()
	install, version := q.Get("install"), q.Get("version")
	target, e := desktoprelease.TargetName(q.Get("target"), q.Get("arch"))
	if e != nil || !desktoprelease.ValidVersion(version) {
		fault(w, http.StatusConflict, "version_not_active")
		return
	}
	if !desktoprelease.ValidInstall(install) {
		fault(w, http.StatusForbidden, "ticket_required")
		return
	}
	p, e := s.DesktopDownloadPackage(r.Context(), install, version, target, h.now())
	switch {
	case errors.Is(e, store.ErrDesktopVersionNotActive):
		fault(w, http.StatusConflict, "version_not_active")
		return
	case errors.Is(e, store.ErrDesktopTicketRequired):
		fault(w, http.StatusForbidden, "ticket_required")
		return
	case e != nil:
		internal(w, "desktop download", e)
		return
	}
	storage, ok := h.usableStorage(w, r, s)
	if !ok {
		return
	}
	http.Redirect(w, r, storage.Presign(http.MethodGet, p.Key, desktoprelease.LinkExpiry, h.now()).URL, http.StatusFound)
}

func (h *handler) listDesktopReleases(w http.ResponseWriter, r *http.Request, _ store.User) {
	s, ok := h.desktopReleases(w)
	if !ok {
		return
	}
	items, e := s.DesktopReleases(r.Context())
	if e != nil {
		internal(w, "list desktop releases", e)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "nextCursor": ""})
}

func (h *handler) createDesktopRelease(w http.ResponseWriter, r *http.Request, u store.User) {
	s, ok := h.desktopReleases(w)
	if !ok || !h.maintainer(w, u) {
		return
	}
	// Release notes may reach a few megabytes at their limits (10 versions of 50 entries of 500
	// code points in two languages), more than other bodies are allowed.
	var in desktoprelease.Release
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	d.DisallowUnknownFields()
	if d.Decode(&in) != nil || d.Decode(&struct{}{}) != io.EOF {
		fault(w, http.StatusBadRequest, "invalid_json")
		return
	}
	// Package keys are checked against the storage prefix, so a release can only be registered
	// once there is storage to download it from.
	storage, ok := h.usableStorage(w, r, s)
	if !ok {
		return
	}
	if e := in.Normalize(storage.Prefix); e != nil {
		var re *desktoprelease.ReleaseError
		errors.As(e, &re)
		faultWithParams(w, http.StatusBadRequest, "invalid_release", map[string]string{"field": re.Field})
		return
	}
	release, e := s.CreateDesktopRelease(r.Context(), in, u, h.now())
	if errors.Is(e, store.ErrDesktopReleaseExists) {
		fault(w, http.StatusConflict, "release_exists")
		return
	}
	if e != nil {
		internal(w, "create desktop release", e)
		return
	}
	writeJSON(w, http.StatusCreated, release)
}

// releaseFault answers the errors every write to one release shares.
func releaseFault(w http.ResponseWriter, op string, e error) {
	switch {
	case errors.Is(e, store.ErrNotFound):
		fault(w, http.StatusNotFound, "release_not_found")
	case errors.Is(e, desktoprelease.ErrReleaseLocked):
		fault(w, http.StatusConflict, "release_locked")
	default:
		internal(w, op, e)
	}
}

func (h *handler) deleteDesktopRelease(w http.ResponseWriter, r *http.Request, u store.User) {
	s, ok := h.desktopReleases(w)
	if !ok || !h.maintainer(w, u) {
		return
	}
	version := r.PathValue("version")
	if !desktoprelease.ValidVersion(version) {
		fault(w, http.StatusNotFound, "release_not_found")
		return
	}
	if e := s.DeleteDesktopRelease(r.Context(), version); e != nil {
		releaseFault(w, "delete desktop release", e)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// activateDesktopRelease switches the active release, or pauses updates with a null version. The
// caller sends the active release it saw as expected, so two maintainers cannot switch past each
// other unknowingly.
func (h *handler) activateDesktopRelease(w http.ResponseWriter, r *http.Request, u store.User) {
	s, ok := h.desktopReleases(w)
	if !ok || !h.maintainer(w, u) {
		return
	}
	var in struct {
		Version  *string `json:"version"`
		Expected *string `json:"expected"`
	}
	if !decodeStrict(w, r, &in) {
		return
	}
	if in.Version != nil && !desktoprelease.ValidVersion(*in.Version) {
		faultWithParams(w, http.StatusBadRequest, "invalid_release", map[string]string{"field": "version"})
		return
	}
	e := s.ActivateDesktopRelease(r.Context(), in.Version, in.Expected, u, h.now())
	switch {
	case errors.Is(e, store.ErrDesktopActiveChanged):
		fault(w, http.StatusConflict, "active_changed")
	case errors.Is(e, store.ErrNotFound):
		fault(w, http.StatusNotFound, "release_not_found")
	case e != nil:
		internal(w, "activate desktop release", e)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (h *handler) desktopActivations(w http.ResponseWriter, r *http.Request, _ store.User) {
	s, ok := h.desktopReleases(w)
	if !ok {
		return
	}
	items, e := s.DesktopActivations(r.Context())
	if e != nil {
		internal(w, "list desktop activations", e)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "nextCursor": ""})
}

// desktopDistribution shows the download state. Everyone signed in sees the totals; only
// maintainers also get the downloads one by one, which carry install ids.
func (h *handler) desktopDistribution(w http.ResponseWriter, r *http.Request, u store.User) {
	s, ok := h.desktopReleases(w)
	if !ok {
		return
	}
	view, e := s.DesktopDistribution(r.Context(), h.now())
	if e != nil {
		internal(w, "desktop distribution", e)
		return
	}
	if !h.opts.DesktopReleases.IsMaintainer(u.ID) {
		view.Recent = nil
	}
	writeJSON(w, http.StatusOK, view)
}

func (h *handler) desktopDistributionSettings(w http.ResponseWriter, r *http.Request, u store.User) {
	s, ok := h.desktopReleases(w)
	if !ok || !h.maintainer(w, u) {
		return
	}
	var in struct {
		Settings json.RawMessage `json:"settings"`
		Revision int64           `json:"revision"`
	}
	if !decodeStrict(w, r, &in) {
		return
	}
	view, e := s.UpdateDesktopDistributionSettings(r.Context(), in.Settings, in.Revision, u, h.now())
	var se *desktoprelease.SettingsError
	switch {
	case errors.As(e, &se):
		faultWithParams(w, http.StatusBadRequest, "invalid_distribution_settings", map[string]string{"field": se.Field, "reason": se.Reason})
	case errors.Is(e, store.ErrDesktopSettingsChanged):
		fault(w, http.StatusConflict, "settings_changed")
	case e != nil:
		internal(w, "update desktop distribution settings", e)
	default:
		writeJSON(w, http.StatusOK, view)
	}
}

// desktopStorageView is the storage configuration without the secret key; the access key shows
// only its last four characters.
type desktopStorageView struct {
	Configured bool `json:"configured"`
	// Source is "file" (deployment configuration, read only here), "registered" (registered
	// through this API) or null.
	Source        *string    `json:"source"`
	Endpoint      string     `json:"endpoint"`
	Bucket        string     `json:"bucket"`
	Prefix        string     `json:"prefix"`
	AccessKeyHint *string    `json:"accessKeyHint,omitempty"`
	Revision      int64      `json:"revision"`
	UpdatedBy     *string    `json:"updatedBy,omitempty"`
	UpdatedAt     *time.Time `json:"updatedAt,omitempty"`
	Registrable   bool       `json:"registrable"`
	// CredentialsUnreadable says the registered keys no longer decrypt (V2_MARKET_CREDENTIAL_KEY
	// lost or replaced): the storage must be registered again.
	CredentialsUnreadable bool `json:"credentialsUnreadable"`
}

// resolvedStorage is the storage in effect: the deployment's, or the registered one with its keys
// decrypted. usable is nil when nothing is configured or the registered keys cannot be opened
// (V2_MARKET_CREDENTIAL_KEY removed or replaced).
type resolvedStorage struct {
	usable *desktoprelease.Storage
	record *store.DesktopStorageRecord
}

func (h *handler) resolveDesktopStorage(ctx context.Context, s desktopReleaseStore) (resolvedStorage, error) {
	if file := h.opts.DesktopReleases.Storage; file != nil {
		return resolvedStorage{usable: file}, nil
	}
	rec, e := s.DesktopStorage(ctx)
	if errors.Is(e, store.ErrNotFound) {
		return resolvedStorage{}, nil
	}
	if e != nil {
		return resolvedStorage{}, e
	}
	out := resolvedStorage{record: &rec}
	opened := rec.Storage
	if desktoprelease.OpenKeys(&opened, rec.Sealed) == nil {
		out.usable = &opened
	}
	return out, nil
}

func (h *handler) storageView(rs resolvedStorage) desktopStorageView {
	// Prefix shows the default until storage is configured; it is never empty.
	v := desktopStorageView{Configured: rs.usable != nil, Prefix: desktoprelease.DefaultPrefix,
		Registrable: h.opts.DesktopReleases.Storage == nil && desktoprelease.RegistrationAvailable()}
	shown := rs.usable
	switch {
	case h.opts.DesktopReleases.Storage != nil:
		v.Source = ptr("file")
	case rs.record != nil:
		v.Source = ptr("registered")
		shown = &rs.record.Storage
		v.Revision, v.UpdatedBy, v.UpdatedAt = rs.record.Revision, &rs.record.UpdatedBy, &rs.record.UpdatedAt
		v.CredentialsUnreadable = rs.usable == nil
	}
	if shown != nil {
		v.Endpoint, v.Bucket, v.Prefix = shown.Endpoint, shown.Bucket, shown.Prefix
		v.AccessKeyHint = ptr(shown.AccessKeyHint())
	}
	return v
}

func ptr[T any](v T) *T { return &v }

func (h *handler) desktopStorage(w http.ResponseWriter, r *http.Request, _ store.User) {
	s, ok := h.desktopReleases(w)
	if !ok {
		return
	}
	rs, e := h.resolveDesktopStorage(r.Context(), s)
	if e != nil {
		internal(w, "desktop storage", e)
		return
	}
	writeJSON(w, http.StatusOK, h.storageView(rs))
}

// storageProbeTimeout bounds the server's own upload, read-back and delete before saving storage.
const storageProbeTimeout = 30 * time.Second

// saveDesktopStorage registers or replaces the storage. The server first proves the configuration
// works by uploading, reading back and deleting a small object with presigned links; a
// configuration that fails is not saved. Omitting secretKey keeps the registered one.
func (h *handler) saveDesktopStorage(w http.ResponseWriter, r *http.Request, u store.User) {
	s, ok := h.desktopReleases(w)
	if !ok || !h.maintainer(w, u) {
		return
	}
	if h.opts.DesktopReleases.Storage != nil || !desktoprelease.RegistrationAvailable() {
		fault(w, http.StatusConflict, "storage_not_registrable")
		return
	}
	var in struct {
		Endpoint  string  `json:"endpoint"`
		Bucket    string  `json:"bucket"`
		Prefix    string  `json:"prefix"`
		AccessKey string  `json:"accessKey"`
		SecretKey *string `json:"secretKey"`
		Revision  int64   `json:"revision"`
	}
	if !decodeStrict(w, r, &in) {
		return
	}
	rs, e := h.resolveDesktopStorage(r.Context(), s)
	if e != nil {
		internal(w, "desktop storage", e)
		return
	}
	var current int64
	if rs.record != nil {
		current = rs.record.Revision
	}
	if in.Revision != current {
		fault(w, http.StatusConflict, "settings_changed")
		return
	}
	next := desktoprelease.Storage{Endpoint: in.Endpoint, Bucket: in.Bucket, Prefix: in.Prefix, AccessKey: in.AccessKey}
	if in.SecretKey != nil && *in.SecretKey != "" {
		next.SecretKey = *in.SecretKey
	} else if rs.usable != nil {
		next.SecretKey = rs.usable.SecretKey
	}
	if e := next.Normalize(); e != nil {
		var se *desktoprelease.StorageError
		errors.As(e, &se)
		faultWithParams(w, http.StatusBadRequest, "invalid_storage", map[string]string{"field": se.Field})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), storageProbeTimeout)
	defer cancel()
	if e := next.Probe(ctx, &http.Client{Timeout: storageProbeTimeout}, h.now()); e != nil {
		var pe *desktoprelease.ProbeError
		reason := "试传失败"
		if errors.As(e, &pe) {
			reason = pe.Reason
		}
		faultWithParams(w, http.StatusBadRequest, "storage_unreachable", map[string]string{"reason": reason})
		return
	}
	sealed, e := desktoprelease.SealKeys(next)
	if e != nil {
		internal(w, "seal desktop storage keys", e)
		return
	}
	saved, e := s.SaveDesktopStorage(r.Context(), store.DesktopStorageRecord{Storage: next, Sealed: sealed}, in.Revision, u, h.now())
	if errors.Is(e, store.ErrDesktopSettingsChanged) {
		fault(w, http.StatusConflict, "settings_changed")
		return
	}
	if e != nil {
		internal(w, "save desktop storage", e)
		return
	}
	slog.Info("desktop release storage registered", "endpoint", next.Endpoint, "bucket", next.Bucket, "revision", saved.Revision, "by", u.ID)
	next.SecretKey = ""
	writeJSON(w, http.StatusOK, h.storageView(resolvedStorage{usable: &next, record: &saved}))
}

// usableStorage answers 409 storage_not_configured when no storage is configured, and 409
// storage_credentials_unreadable when registered keys no longer decrypt, so maintainers know to
// register the storage again rather than look for a missing configuration.
func (h *handler) usableStorage(w http.ResponseWriter, r *http.Request, s desktopReleaseStore) (*desktoprelease.Storage, bool) {
	rs, e := h.resolveDesktopStorage(r.Context(), s)
	if e != nil {
		internal(w, "desktop storage", e)
		return nil, false
	}
	if rs.usable == nil && rs.record != nil {
		slog.Warn("desktop release storage keys do not decrypt; register the storage again")
		fault(w, http.StatusConflict, "storage_credentials_unreadable")
		return nil, false
	}
	if rs.usable == nil {
		fault(w, http.StatusConflict, "storage_not_configured")
		return nil, false
	}
	return rs.usable, true
}

type signedRequest struct {
	Method string `json:"method"`
	URL    string `json:"url"`
	// Headers are the headers the signature covers; the client must send exactly these.
	Headers map[string]string `json:"headers"`
}

func signed(p desktoprelease.Presigned) signedRequest {
	return signedRequest{Method: p.Method, URL: p.URL, Headers: p.Headers}
}

// desktopUpload signs a link to upload one installer. The server chooses the object key from the
// version and SHA-256, so the link names only that version's path; a version that has been active
// is refused, so nothing is uploaded under a locked release.
func (h *handler) desktopUpload(w http.ResponseWriter, r *http.Request, u store.User) {
	s, ok := h.desktopReleases(w)
	if !ok || !h.maintainer(w, u) {
		return
	}
	storage, ok := h.usableStorage(w, r, s)
	if !ok {
		return
	}
	var in struct {
		Version string `json:"version"`
		File    string `json:"file"`
		SHA256  string `json:"sha256"`
		Size    int64  `json:"size"`
	}
	if !decodeStrict(w, r, &in) {
		return
	}
	if !desktoprelease.ValidVersion(in.Version) || !desktoprelease.ValidInstaller(in.File, in.Version) || !desktoprelease.ValidSHA256(in.SHA256) || in.Size <= 0 {
		fault(w, http.StatusBadRequest, "invalid_upload")
		return
	}
	locked, e := s.DesktopReleaseEverActive(r.Context(), in.Version)
	if e != nil {
		internal(w, "desktop release lock", e)
		return
	}
	if locked {
		fault(w, http.StatusConflict, "release_locked")
		return
	}
	key := desktoprelease.ObjectKey(storage.Prefix, in.Version, in.SHA256, in.File)
	put := storage.Presign(http.MethodPut, key, desktoprelease.LinkExpiry, h.now())
	writeJSON(w, http.StatusOK, map[string]any{
		"key": key, "method": put.Method, "url": put.URL, "headers": put.Headers, "expiresAt": put.ExpiresAt,
	})
}

// signDesktopDownload signs a 15-minute GET of one object under the prefix, so the admin tool can
// download what it uploaded and check it before registering the release.
func (h *handler) signDesktopDownload(w http.ResponseWriter, r *http.Request, u store.User) {
	s, ok := h.desktopReleases(w)
	if !ok || !h.maintainer(w, u) {
		return
	}
	storage, ok := h.usableStorage(w, r, s)
	if !ok {
		return
	}
	var in struct {
		Key string `json:"key"`
	}
	if !decodeStrict(w, r, &in) {
		return
	}
	if storage.Prefix == "" || !desktoprelease.ValidKey(storage.Prefix, in.Key) {
		fault(w, http.StatusBadRequest, "invalid_key")
		return
	}
	get := storage.Presign(http.MethodGet, in.Key, desktoprelease.LinkExpiry, h.now())
	writeJSON(w, http.StatusOK, map[string]any{
		"key": in.Key, "method": get.Method, "url": get.URL, "headers": get.Headers, "expiresAt": get.ExpiresAt,
	})
}

// desktopUploadProbe signs an upload and a download of one fresh test object under
// <prefix>/_probe/, for the admin tool's own storage test. The gateway refuses presigned deletes,
// so the tool cleans up through DELETE /uploads/probe instead.
func (h *handler) desktopUploadProbe(w http.ResponseWriter, r *http.Request, u store.User) {
	s, ok := h.desktopReleases(w)
	if !ok || !h.maintainer(w, u) {
		return
	}
	storage, ok := h.usableStorage(w, r, s)
	if !ok {
		return
	}
	key, now := storage.ProbeKey(), h.now()
	put := storage.Presign(http.MethodPut, key, desktoprelease.LinkExpiry, now)
	writeJSON(w, http.StatusOK, map[string]any{
		"key":       key,
		"upload":    signed(put),
		"download":  signed(storage.Presign(http.MethodGet, key, desktoprelease.LinkExpiry, now)),
		"expiresAt": put.ExpiresAt,
	})
}

// deleteDesktopProbe removes a test object for good: the server lists its versions and delete
// markers and deletes each by version id, signing the requests itself. Only keys under
// <prefix>/_probe/ are accepted, so this cannot remove an installer.
func (h *handler) deleteDesktopProbe(w http.ResponseWriter, r *http.Request, u store.User) {
	s, ok := h.desktopReleases(w)
	if !ok || !h.maintainer(w, u) {
		return
	}
	storage, ok := h.usableStorage(w, r, s)
	if !ok {
		return
	}
	key := r.URL.Query().Get("key")
	if !desktoprelease.ValidKey(storage.Prefix, key) || !strings.HasPrefix(key, storage.ProbeDir()+"/") {
		fault(w, http.StatusBadRequest, "invalid_key")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), storageProbeTimeout)
	defer cancel()
	if e := storage.DeleteAllVersions(ctx, &http.Client{Timeout: storageProbeTimeout}, key, h.now()); e != nil {
		var re *desktoprelease.RequestError
		reason := "删除失败"
		if errors.As(e, &re) {
			reason = re.Error()
		}
		faultWithParams(w, http.StatusBadGateway, "storage_unreachable", map[string]string{"reason": reason})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) desktopTeamSettings(w http.ResponseWriter, r *http.Request, _ store.User) {
	s, ok := h.desktopReleases(w)
	if !ok {
		return
	}
	t, e := s.DesktopTeamSettings(r.Context())
	if e != nil {
		internal(w, "desktop team settings", e)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (h *handler) saveDesktopTeamSettings(w http.ResponseWriter, r *http.Request, u store.User) {
	s, ok := h.desktopReleases(w)
	if !ok || !h.maintainer(w, u) {
		return
	}
	var in struct {
		Intranet desktoprelease.Sources `json:"intranet"`
		Revision int64                  `json:"revision"`
	}
	if !decodeStrict(w, r, &in) {
		return
	}
	if e := in.Intranet.Normalize(); e != nil {
		var te *desktoprelease.TeamSettingsError
		errors.As(e, &te)
		faultWithParams(w, http.StatusBadRequest, "invalid_team_settings", map[string]string{"field": te.Field, "reason": te.Reason})
		return
	}
	t, e := s.SaveDesktopTeamSettings(r.Context(), in.Intranet, in.Revision, u, h.now())
	if errors.Is(e, store.ErrDesktopSettingsChanged) {
		fault(w, http.StatusConflict, "settings_changed")
		return
	}
	if e != nil {
		internal(w, "save desktop team settings", e)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

// desktopStatsCache keeps computed statistics until the next hour, so several people looking at
// once do not recompute them: within an hour the answer is the first one computed.
type desktopStatsCache struct {
	mu      sync.Mutex
	hour    time.Time
	entries map[string]desktoprelease.Stats
}

func (c *desktopStatsCache) get(hour time.Time, key string) (desktoprelease.Stats, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hour.Equal(hour) {
		c.hour, c.entries = hour, map[string]desktoprelease.Stats{}
	}
	v, ok := c.entries[key]
	return v, ok
}

func (c *desktopStatsCache) put(hour time.Time, key string, v desktoprelease.Stats) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hour.Equal(hour) {
		c.entries[key] = v
	}
}

func (h *handler) desktopStats(w http.ResponseWriter, r *http.Request, _ store.User) {
	s, ok := h.desktopReleases(w)
	if !ok {
		return
	}
	q := r.URL.Query()
	name := q.Get("range")
	span, known := desktoprelease.StatsRanges[name]
	version := q.Get("version")
	if !known || len(version) > 64 {
		fault(w, http.StatusBadRequest, "invalid_range")
		return
	}
	current := h.now().UTC().Truncate(time.Hour)
	key := name + "\x00" + version
	if v, hit := h.desktopStatsCache.get(current, key); hit {
		writeJSON(w, http.StatusOK, v)
		return
	}
	rows, earliest, e := s.DesktopCheckins(r.Context(), desktoprelease.StatsWindow(current, span))
	if e != nil {
		internal(w, "desktop stats", e)
		return
	}
	v := desktoprelease.ComputeStats(rows, earliest, current, name, span, version)
	h.desktopStatsCache.put(current, key, v)
	writeJSON(w, http.StatusOK, v)
}
