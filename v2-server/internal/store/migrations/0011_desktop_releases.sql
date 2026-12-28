-- Ora desktop updates served from v2-server instead of GitHub, for deployments whose desktops
-- cannot reach GitHub. These tables are platform-wide, not per tenant: there is one desktop.
-- Actors are recorded by id (nulled if the account row goes) and by the display name they had.

-- A registered release and its packages, keyed by platform ("windows-x86_64"): the object key in
-- the private bucket, signature, sha256 and size. source_commit is the commit the packages were built from, absent for imported
-- packages.
CREATE TABLE v2_desktop_releases (
	version       text PRIMARY KEY,
	source_commit text,
	release_notes jsonb,
	packages      jsonb NOT NULL,
	created_by_id uuid REFERENCES users (id) ON DELETE SET NULL,
	created_by    text NOT NULL,
	created_at    timestamptz NOT NULL,
	updated_at    timestamptz NOT NULL
);

-- Append-only switches of the active release; the last row is the active one and a null version
-- pauses updates. The active release is never stored elsewhere, so the two cannot disagree. A
-- release that appears here has been active and is locked: it cannot be deleted and its path takes
-- no more uploads.
CREATE TABLE v2_desktop_release_activations (
	id       bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	version  text REFERENCES v2_desktop_releases (version),
	actor_id uuid REFERENCES users (id) ON DELETE SET NULL,
	actor    text NOT NULL,
	at       timestamptz NOT NULL
);

-- The single row of the download quota: its parameters (null means the defaults) with their
-- revision, and the quota state. quota is null until first adjusted (the minimum); round counts
-- evaluation rounds, and only tickets issued in the current round are its samples. Issuing a
-- ticket locks this row, so several server processes never over-issue.
CREATE TABLE v2_desktop_distribution (
	singleton       boolean PRIMARY KEY DEFAULT true CHECK (singleton),
	settings        jsonb,
	revision        bigint NOT NULL DEFAULT 1,
	updated_by_id   uuid REFERENCES users (id) ON DELETE SET NULL,
	updated_by      text,
	updated_at      timestamptz,
	quota           double precision,
	round           bigint NOT NULL DEFAULT 0,
	round_pressured boolean NOT NULL DEFAULT false,
	totals_since    timestamptz
);
INSERT INTO v2_desktop_distribution DEFAULT VALUES;

-- Download tickets, kept 30 days. A null result is a download in progress; an unreported ticket
-- past expires_at becomes 'expired', a failed sample. A report after that keeps the result and is
-- kept for reference only, in reported_result and the columns after it. sampled marks a ticket already counted
-- (once at most); sample_ok and sample_ms are set when it counted toward its round's evaluation.
CREATE TABLE v2_desktop_tickets (
	id          text PRIMARY KEY,
	install     text NOT NULL,
	version     text NOT NULL,
	target      text NOT NULL,
	round       bigint NOT NULL,
	issued_at   timestamptz NOT NULL,
	expires_at  timestamptz NOT NULL,
	result      text CHECK (result IN ('succeeded', 'failed', 'expired')),
	finished_at timestamptz,
	reported_at timestamptz,
	reported_result text CHECK (reported_result IN ('succeeded', 'failed')),
	bytes       bigint,
	duration_ms bigint,
	error       text,
	sampled     boolean NOT NULL DEFAULT false,
	sample_ok   boolean,
	sample_ms   bigint
);
CREATE INDEX v2_desktop_tickets_issued ON v2_desktop_tickets (issued_at);
CREATE INDEX v2_desktop_tickets_live ON v2_desktop_tickets (install) WHERE result IS NULL;
CREATE INDEX v2_desktop_tickets_samples ON v2_desktop_tickets (round) WHERE sample_ok IS NOT NULL;

-- Installs told to wait and not granted since, for the waiting count; pruned after the longest
-- retry interval.
CREATE TABLE v2_desktop_download_waits (
	install text PRIMARY KEY,
	at      timestamptz NOT NULL
);

-- Append-only quota changes, kept 30 days.
CREATE TABLE v2_desktop_quota_changes (
	id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	at         timestamptz NOT NULL,
	from_quota integer NOT NULL,
	to_quota   integer NOT NULL,
	reason     text NOT NULL
);
CREATE INDEX v2_desktop_quota_changes_at ON v2_desktop_quota_changes (at);

-- Every install that checked for updates in the last 90 days and the version it reported last.
CREATE TABLE v2_desktop_clients (
	install    text PRIMARY KEY,
	version    text NOT NULL,
	first_seen timestamptz NOT NULL,
	last_seen  timestamptz NOT NULL
);
CREATE INDEX v2_desktop_clients_seen ON v2_desktop_clients (last_seen);

-- One row per install per hour it checked, with the last version it reported in that hour; the
-- source of the active-user statistics. Kept 90 days.
CREATE TABLE v2_desktop_client_hours (
	hour    timestamptz NOT NULL,
	install text NOT NULL,
	version text NOT NULL,
	PRIMARY KEY (hour, install)
);

-- Storage registered through the API when the deployment configures none. sealed_keys holds the
-- access and secret key encrypted with V2_MARKET_CREDENTIAL_KEY; access_key is kept in clear only
-- to show its last characters.
CREATE TABLE v2_desktop_release_storage (
	singleton     boolean PRIMARY KEY DEFAULT true CHECK (singleton),
	endpoint      text NOT NULL,
	bucket        text NOT NULL,
	prefix        text NOT NULL,
	access_key    text NOT NULL,
	sealed_keys   bytea NOT NULL,
	revision      bigint NOT NULL,
	updated_by_id uuid REFERENCES users (id) ON DELETE SET NULL,
	updated_by    text NOT NULL,
	updated_at    timestamptz NOT NULL
);

-- Settings the admin tool shares across the team: the intranet package mirrors.
CREATE TABLE v2_desktop_team_settings (
	singleton     boolean PRIMARY KEY DEFAULT true CHECK (singleton),
	intranet      jsonb NOT NULL,
	revision      bigint NOT NULL,
	updated_by_id uuid REFERENCES users (id) ON DELETE SET NULL,
	updated_by    text NOT NULL,
	updated_at    timestamptz NOT NULL
);
