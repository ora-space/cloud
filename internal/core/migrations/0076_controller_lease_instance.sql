-- The global coordination lease belongs to one Controller process, not only to its persistent
-- ControllerId: another process declaring the same id must not adopt a valid holder's epoch and
-- write stale Node evidence under it (circus#345). Existing rows keep the empty instance so a
-- caller that names no instance continues to renew the lease it already holds.
ALTER TABLE controller_leases ADD COLUMN instance_id text NOT NULL DEFAULT '';
