package core

import (
	"context"
	"strings"
)

// ControlRequest contains a verified service principal, never a header-selected role. SubmissionID
// is the caller-chosen identity of one logical state change; when set, the same identity with the
// same content replays the recorded response instead of reapplying.
type ControlRequest struct {
	Action, OperationID, EffectID, WorkspaceID, TicketID string
	SubmissionID                                         string
	Body                                                 Object
	Service                                              *Claims
	Identity                                             *Claims
	verification                                         *revisionVerification
	artifacts                                            *artifactVerification
}

// Control is the finite internal command API. Controllers have no table-write or SQL interface.
// Committed plugin instance writebacks broadcast space invalidation notices exactly like public
// mutations, so live subscribers see fan-out progress without polling.
func (s *Store) Control(ctx context.Context, r *ControlRequest) (Object, error) {
	// Object storage is contacted between two short transactions. A committed replay never
	// requires the objects or endpoint to still be reachable.
	if r.Action == "clone_takeover" && revisionSuccess(r.Body.O("result")) {
		prepared, err := s.prepareRevision(ctx, r)
		if err != nil {
			return nil, err
		}
		copyRequest := *r
		copyRequest.verification = prepared
		r = &copyRequest
	}
	// A scheduled run's artifacts are checked the same way: the object store is asked between two
	// short transactions, and the answer travels bound to the frozen execution input.
	if r.Action == "clone_takeover" && r.Body.O("result").S("outcome") == "scheduled_artifacts_delivered" {
		prepared, err := s.prepareArtifactVerification(ctx, r)
		if err != nil {
			return nil, err
		}
		copyRequest := *r
		copyRequest.artifacts = prepared
		r = &copyRequest
	}
	out, err := s.transact(ctx, func(t *transaction) (response Object) {
		defer func() {
			if t.residualFactConflict && response != nil {
				response["residualFactConflict"] = true
			}
		}()
		if r.Action == "access" || r.Action == "admit" {
			require(r.Service.Role == "controller", 403, "service_forbidden")
			if r.Action == "admit" || r.Body.S("action") == "execute" {
				leaseValid(t, r)
			}
			return access(t, r)
		}
		if strings.HasPrefix(r.Action, "node_") {
			require(r.Service.Role == "node", 403, "service_forbidden")
			return nodeCommand(t, r)
		}
		require(r.Service.Role == "controller", 403, "service_forbidden")
		if strings.HasPrefix(r.Action, "lease_") {
			return lease(t, r)
		}
		// Recovery reads need no lease: a replacement worker locates original executions before
		// it can hold one, and reading fences nothing.
		if r.Action == "clone_get" || r.Action == "clone_pending" {
			return cloneCommand(t, r)
		}
		leaseValid(t, r)
		t.residualFactSource = Object{
			"kind": "controller", "holderId": r.Service.Subject,
			"epoch": r.Body.N("epoch"), "submissionId": r.SubmissionID,
		}
		refreshRuntimeControls(t)
		if r.Action == "effect_permit" {
			return effectPermit(t, r)
		}
		if r.Action == "provisioning_fact" {
			// D5's independent fact-takeover entry: a lease holder submits real results about an
			// abandoned creation without re-claiming the failed operation (agent_run_provisioning_fact).
			// The fingerprint also binds the fact's target: the operation and effect identities travel
			// in the request fields, so a replay naming a different target is a conflict, not a replay.
			return submittedTarget(t, r, func() Object { return provisioningFact(t, r) })
		}
		if strings.HasPrefix(r.Action, "force_") {
			return submitted(t, r, func() Object { return forceStopCommand(t, r) })
		}
		if strings.HasPrefix(r.Action, "runtime_") {
			return submitted(t, r, func() Object { return runtimeControlCommand(t, r) })
		}
		if r.Action == "claim" {
			return claim(t, r)
		}
		if r.Action == "live_sandboxes" {
			return liveSandboxes(t)
		}
		if isCloneAction(r.Action) {
			return cloneCommand(t, r)
		}
		if strings.HasPrefix(r.Action, "report_node_") {
			return submitted(t, r, func() Object { return nodeReport(t, r) })
		}
		// The submission wraps the operation lookup too: a replay after the version moved on must
		// return the recorded response, not fail the version check it already passed.
		return submitted(t, r, func() Object { return operationCommand(t, r) })
	})
	if err == nil && out.B("residualFactConflict") {
		return nil, &Fault{Status: 409, Code: "residual_fact_conflict", Params: Object{}}
	}
	return out, err
}

// operationCommand runs one Effect-level action on the operation the caller claimed.
func operationCommand(t *transaction, r *ControlRequest) Object {
	if r.Action == "effect_result" && validID(r.OperationID) {
		if completed := t.one("SELECT * FROM operations WHERE id=$1 AND state IN ('succeeded','failed')", r.OperationID); completed != nil && controlledOperationRoot(t, completed) != nil {
			return effectResult(t, r, completed)
		}
		// A completed residual operation has no execution authority left, but its original
		// effect receipts still arrive through this existing intake. Do not require a running
		// operation or its old version merely to preserve an identical fact or audit a conflict.
		completed := t.one(`SELECT o.* FROM operations o JOIN agent_run_residuals ar ON ar.reclaim_operation_id=o.id
 WHERE o.id=$1 AND o.kind='delete_workspace' AND o.state='succeeded'
 AND ar.reclaim_state='cleared' AND ar.reclaim_mode='owned_delete'`, r.OperationID)
		if completed != nil {
			return effectResult(t, r, completed)
		}
	}
	o := operation(t, r)
	switch r.Action {
	case "snapshot":
		return snapshot(t, o)
	case "plan":
		return planEffect(t, r, o)
	case "effect_result":
		return effectResult(t, r, o)
	case "advance":
		return advance(t, r, o)
	case "defer":
		state := r.Body.S("state")
		code := r.Body.S("errorCode")
		require(state == "blocked" || state == "retry_wait", 400, "invalid_operation_state")
		require(deferCodes[code], 400, "invalid_error_code")
		delay := r.Body.N("retrySeconds")
		if code != "node_unavailable" && code != "clone_result_pending" && code != "clone_result_timeout" {
			require(delay >= 1 && delay <= 3600, 400, "invalid_retry_delay")
		}
		// Result takeover may have committed just before this stale unknown observation. Continue
		// from the original known result instead of parking a creation nobody can publicly retry.
		if code == "clone_result_unknown" && resumeKnownWorkspaceClone(t, o) {
			return t.one("SELECT * FROM operations WHERE id=$1", o.S("id"))
		}
		if deferCloneWait(t, o, code) {
			return t.one("SELECT * FROM operations WHERE id=$1", o.S("id"))
		}
		if code == "node_unavailable" && state == "retry_wait" {
			deferUnavailableNode(t, o)
			return t.one("SELECT * FROM operations WHERE id=$1", o.S("id"))
		}
		if row := residualOperation(t, o); row != nil && (row.S("reclaimMode") == "owned_delete" || row.S("reclaimMode") == "controlled") && row["reclaimConflictedAt"] == nil {
			// A3 has no public/operator retry path for this hidden Workspace. Preserve the
			// same retryable operation even when the existing Controller requests blocked
			// for an unconfirmed termination; plan/permit still require fresh real evidence.
			state = "retry_wait"
		}
		if o.S("step") == "clone" && code == "clone_failed" {
			deferWorkspaceClone(t, o)
			return t.one("SELECT * FROM operations WHERE id=$1", o.S("id"))
		}
		t.exec("UPDATE operations SET state=$2,error_code=$3,retry_at=clock_timestamp()+($4 * interval '1 second'),version=version+1,updated_at=now() WHERE id=$1", o.S("id"), state, code, delay)
		if state == "blocked" && o.S("kind") == "create_workspace" && o.S("workspaceId") != "" {
			// ADR D5: the first persistent `blocked` of a run Workspace creation freezes its absolute
			// abandonment deadline in this same transaction. The freeze is a no-op for public
			// Workspace creations (no business run) and for every later blocked write (deadline set).
			t.store.freezeWorkspaceCreationDeadline(t, o.S("workspaceId"))
		}
		return t.one("SELECT * FROM operations WHERE id=$1", o.S("id"))
	default:
		reject(404, "not_found")
	}
	return nil
}

func lease(t *transaction, r *ControlRequest) Object {
	old := t.one("SELECT *,expires_at>clock_timestamp() AS valid FROM controller_leases WHERE name='global'")
	if r.Action == "lease_acquire" {
		switch {
		case old == nil:
			t.exec("INSERT INTO controller_leases(name,holder_id,instance_id,epoch,expires_at) VALUES('global',$1,$2,1,clock_timestamp()+interval '30 seconds')", r.Service.Subject, r.Service.Instance)
		case old.B("valid"):
			// A valid lease is confirmed only by the process instance that already holds it. Another
			// process behind the same persistent ControllerId must wait for expiry instead of
			// adopting the live holder's epoch, which would let its stale Node reports pass the fence.
			require(old.S("holderId") == r.Service.Subject && old.S("instanceId") == r.Service.Instance, 409, "lease_held")
		default:
			t.exec("UPDATE controller_leases SET holder_id=$1,instance_id=$2,epoch=epoch+1,expires_at=clock_timestamp()+interval '30 seconds' WHERE name='global'", r.Service.Subject, r.Service.Instance)
		}
	} else {
		leaseValid(t, r)
		switch r.Action {
		case "lease_renew":
			t.exec("UPDATE controller_leases SET expires_at=clock_timestamp()+interval '30 seconds' WHERE name='global'")
		case "lease_release":
			t.exec("UPDATE controller_leases SET expires_at=clock_timestamp() WHERE name='global'")
		case "lease_check":
			// Read-only: proves the caller holds the current lease without extending it.
		default:
			reject(404, "not_found")
		}
	}
	row := t.one("SELECT * FROM controller_leases WHERE name='global'")
	// The process instance is Cloud-internal: neither the JSON nor the gRPC Lease carries it.
	delete(row, "instanceId")
	return row
}

func leaseValid(t *transaction, r *ControlRequest) {
	l := t.one("SELECT * FROM controller_leases WHERE name='global' AND holder_id=$1 AND instance_id=$2 AND epoch=$3 AND expires_at>clock_timestamp()", r.Service.Subject, r.Service.Instance, r.Body.N("epoch"))
	require(l != nil, 409, "stale_controller")
}

// claim hands the oldest claimable operation to the Controller. An operation that must not be handed
// out yet is parked in this same transaction and the claim moves on to the next one, so a waiter at
// the head of the queue never makes a claim come back empty while other work is claimable
// (operation D2). Each parked operation leaves the claimable set, so the loop ends.
func claim(t *transaction, r *ControlRequest) Object {
	schedulePluginMaintenance(t)
	for {
		o := t.one("SELECT * FROM operations WHERE state='queued' OR (state='retry_wait' AND retry_at<=clock_timestamp()) OR state='running' ORDER BY created_at,id LIMIT 1")
		if o == nil {
			return Object{"operation": nil}
		}
		if !readyToHandOut(t, o) {
			continue
		}
		t.exec("UPDATE operations SET state='running',controller_epoch=$2,version=version+1,updated_at=now() WHERE id=$1", o.S("id"), r.Body.N("epoch"))
		o = t.one("SELECT * FROM operations WHERE id=$1", o.S("id"))
		if o.S("step") == "plugin" {
			enterPluginStep(t, o)
			o = t.one("SELECT * FROM operations WHERE id=$1", o.S("id"))
		}
		return snapshot(t, o)
	}
}

// readyToHandOut decides, before a Controller sees an operation, the conditions only Cloud can
// judge. A clone step needs its frozen snapshot input (operation D1, D2). delete_project does not
// start quiescing while a sync or publish of the Project may still write to its repository
// (operation D6); like a snapshot wait this consumes no attempt and fails nothing.
func readyToHandOut(t *transaction, o Object) bool {
	switch {
	case o.S("step") == "clone":
		return freezeCloneInput(t, o)
	case o.S("kind") == "delete_project" && o.S("step") == "quiesce" && repositoryOperationsUnfinished(t, o.S("projectId")):
		parkOperation(t, o, "retry_wait", repositoryOperationRunning, repositoryWaitSeconds)
		return false
	}
	return true
}

func operation(t *transaction, r *ControlRequest) Object {
	require(validID(r.OperationID), 404, "not_found")
	o := t.one("SELECT * FROM operations WHERE id=$1", r.OperationID)
	require(o != nil, 404, "not_found")
	require(o.S("state") == "running" && o.N("controllerEpoch") == r.Body.N("epoch"), 409, "stale_operation")
	version(o, r.Body.N("version"))
	return o
}

// snapshot is everything a Controller needs to drive one operation. Workspaces carry their own
// branch name and baseline commit, and a clone step carries its frozen input; the retired Project
// storage and worktree rows are not part of it. clones lists this operation's Workspace clone executions so a recovering Controller finds the
// original execution instead of registering a second one.
func snapshot(t *transaction, o Object) Object {
	// The Project's external repository and credential reference stay in Cloud: a Workspace clones
	// only the snapshot input frozen into its clone step.
	p := t.one("SELECT p.* FROM projects p WHERE p.id=$1", o.S("projectId"))
	out := Object{
		"operation":  o,
		"project":    p,
		"workspaces": t.list("SELECT w.* FROM workspaces w WHERE w.project_id=$1 AND w.deleted_at IS NULL ORDER BY w.id", o.S("projectId")),
		"sandboxes":  t.list("SELECT s.* FROM sandbox_instances s JOIN workspaces w ON w.id=s.workspace_id WHERE w.project_id=$1 ORDER BY s.id", o.S("projectId")),
		"nodes":      t.list("SELECT n.* FROM node_instances n JOIN sandbox_instances s ON s.id=n.sandbox_instance_id JOIN workspaces w ON w.id=s.workspace_id WHERE w.project_id=$1 ORDER BY n.id", o.S("projectId")),
		// Retired plugin effects stay in the table as history and are not part of the live snapshot.
		"effects": t.list("SELECT * FROM external_effects WHERE operation_id=$1 AND kind NOT IN ('plugin_ensure','plugin_delete') ORDER BY created_at,id", o.S("id")),
		"clones":  t.list("SELECT * FROM clone_executions WHERE operation_id=$1 ORDER BY created_at,execution_id", o.S("id")),
		// nodeExecutionColumns, not `*`: the table carries Cloud-internal columns the Controller's
		// closed ExecutionRecord contract has no field for. See its doc comment.
		"pluginExecutions": t.list("SELECT "+nodeExecutionColumns+" FROM node_executions WHERE operation_id=$1 AND kind IN ('install_plugins','remove_plugins') ORDER BY created_at,execution_id", o.S("id")),
	}
	if input := pluginInputOf(o); len(input) > 0 {
		out["pluginInput"] = input
	}
	if input := cloneInputOf(o); input != nil && o.S("step") == "clone" {
		out["cloneInput"] = input
	}
	return out
}

func operationWorkspaces(t *transaction, o Object) []Object {
	if o.S("workspaceId") != "" {
		return t.list("SELECT * FROM workspaces WHERE id=$1", o.S("workspaceId"))
	}
	return t.list("SELECT * FROM workspaces WHERE project_id=$1 AND deleted_at IS NULL ORDER BY id", o.S("projectId"))
}

// reconciled requires every effect of the operation to have been reconciled by the current epoch.
// Retired storage and worktree effects of an operation that crossed migration 0016 are history no
// Substrate serves any more, so they cannot be reconciled and do not block it.
func reconciled(t *transaction, o Object) {
	require(t.one("SELECT id FROM external_effects WHERE operation_id=$1 AND reconciled_epoch<>$2 AND kind NOT IN ('storage_ensure','worktree_ensure','worktree_delete','storage_delete','plugin_ensure','plugin_delete')", o.S("id"), o.N("controllerEpoch")) == nil, 409, "reconcile_required")
}

func effectFor(t *transaction, oid, kind, wid string) Object {
	return t.one("SELECT * FROM external_effects WHERE operation_id=$1 AND kind=$2 AND workspace_id IS NOT DISTINCT FROM $3::uuid", oid, kind, nullable(wid))
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func planEffect(t *transaction, r *ControlRequest, o Object) Object {
	reconciled(t, o)
	kind, wid := r.Body.S("kind"), r.Body.S("workspaceId")
	require(validID(wid), 400, "invalid_effect_scope")
	requireNoResidualConflict(t, wid)
	requireNoControlledReclamation(t, wid, o.S("id"))
	checkResidualEffect(t, o, kind, wid, nil)
	found := false
	for _, w := range operationWorkspaces(t, o) {
		if w.S("id") == wid {
			found = true
		}
	}
	require(found, 403, "invalid_effect_scope")
	requireNoForceStop(t, wid)
	require(kind != "plugin_ensure" && kind != "plugin_delete", 409, "invalid_step")
	if existing := effectFor(t, o.S("id"), kind, wid); existing != nil {
		return Object{"effect": existing, "operation": o}
	}
	// The effect id doubles as the preallocated sandbox instance id, so it is
	// drawn before the step-specific request building below.
	id := newID()
	var request Object
	// Plugin installs are Node executions of the plugin step, not Substrate effects. The three
	// lifecycle effects are the only ones still planned.
	allowed := map[string]string{"sandbox": "sandbox_ensure", "terminate": "sandbox_terminate", "cleanup": "workspace_data_delete"}
	require(allowed[o.S("step")] == kind, 409, "invalid_step")
	request = Object{"kind": kind, "projectId": o.S("projectId"), "workspaceId": wid}
	if kind == "sandbox_ensure" {
		w := t.one("SELECT * FROM workspaces WHERE id=$1", wid)
		require(w.S("desiredState") == "running", 409, "resource_unavailable")
		require(t.one("SELECT id FROM sandbox_instances WHERE workspace_id=$1 AND terminated_at IS NULL", wid) == nil, 409, "termination_unconfirmed")
		t.exec("UPDATE workspaces SET runtime_generation=runtime_generation+1,observed_state='starting',version=version+1 WHERE id=$1", wid)
		t.exec("INSERT INTO sandbox_instances(id,workspace_id,generation,observed_state) SELECT $1,id,runtime_generation,'allocating' FROM workspaces WHERE id=$2", id, wid)
	}
	if kind == "sandbox_terminate" {
		s := t.one("SELECT * FROM sandbox_instances WHERE workspace_id=$1 AND terminated_at IS NULL", wid)
		require(s != nil, 409, "no_current_sandbox")
		request["sandboxInstanceId"] = s.S("id")
		t.exec("UPDATE sandbox_instances SET observed_state='terminating' WHERE id=$1", s.S("id"))
	}
	if kind == "workspace_data_delete" {
		// The data is deleted only once no sandbox of this Workspace can still write to it.
		require(t.one("SELECT id FROM sandbox_instances WHERE workspace_id=$1 AND terminated_at IS NULL", wid) == nil, 409, "termination_unconfirmed")
	}
	t.exec("INSERT INTO external_effects(id,operation_id,project_id,workspace_id,kind,state,request,reconciled_epoch) VALUES($1,$2,$3,$4,$5,'planned',$6,$7)", id, o.S("id"), o.S("projectId"), nullable(wid), kind, jsonText(request), o.N("controllerEpoch"))
	t.exec("UPDATE operations SET version=version+1,updated_at=now() WHERE id=$1", o.S("id"))
	return Object{"effect": t.one("SELECT * FROM external_effects WHERE id=$1", id), "operation": t.one("SELECT * FROM operations WHERE id=$1", o.S("id"))}
}

func effectResult(t *transaction, r *ControlRequest, o Object) Object {
	require(validID(r.EffectID), 404, "not_found")
	e := t.one("SELECT * FROM external_effects WHERE id=$1 AND operation_id=$2", r.EffectID, o.S("id"))
	require(e != nil, 404, "not_found")
	require(e.S("kind") != "plugin_ensure" && e.S("kind") != "plugin_delete", 409, "invalid_step")
	residual := residualEffectRow(t, e)
	state := r.Body.S("state")
	require(state == "running" || state == "succeeded" || state == "failed" || state == "absent", 400, "invalid_effect_state")
	result := r.Body.O("result")
	external := r.Body.S("externalId")
	if state == "absent" {
		state = "planned"
	} else {
		require(external != "" && len(external) <= 200, 400, "external_id_required")
		if e.S("externalId") != "" && residual == nil {
			require(external == e.S("externalId"), 409, "external_binding_conflict")
		}
	}
	if state == "succeeded" {
		switch e.S("kind") {
		case "sandbox_terminate":
			require(result.B("terminated"), 409, "termination_unconfirmed")
		case "workspace_data_delete":
			require(result.B("removed"), 400, "invalid_cleanup_evidence")
		case "sandbox_ensure":
			// nodeId is the identity the sandbox's Node must present; node reports are checked against it.
			node := result.S("nodeId")
			require(result.S("sandboxInstanceId") == e.S("id") && node != "" && len(node) <= 200, 400, "invalid_sandbox_evidence")
		case "plugin_ensure":
			// Success evidence must name the exact version the effect was
			// planned with: a Node may not substitute its own resolution.
			require(result.B("installed") && result.S("version") == e.O("request").S("version"), 400, "invalid_plugin_evidence")
		case "plugin_delete":
			require(result.B("removed"), 400, "invalid_cleanup_evidence")
		}
	}
	if residual != nil {
		fact := Object{
			"kind": "effect", "effectKind": e.S("kind"), "state": state,
			"externalId": external, "result": result,
		}
		if !acceptResidualEffectFact(t, residual, e, fact) {
			return Object{"effect": e, "operation": t.one("SELECT * FROM operations WHERE id=$1", o.S("id"))}
		}
		if residual.S("reclaimState") == "cleared" && residual.S("reclaimOperationId") == o.S("id") && (o.S("state") == "succeeded" || o.S("state") == "failed") {
			// Receipt only: neither canonical effects, operation versions nor resource rows may
			// advance again after atomic completion. Contradictions already committed their block.
			return Object{"effect": e, "operation": o}
		}
	}
	if r.Body.S("state") == "absent" {
		require(e.S("state") == "planned", 409, "external_state_conflict")
	}
	if e.S("state") == "succeeded" {
		require(state == "succeeded" && jsonText(result) == jsonText(e.O("result")), 409, "external_state_conflict")
	}
	if state == "failed" && (e.S("kind") == "plugin_ensure" || e.S("kind") == "plugin_delete") {
		// A failed install/remove surfaces on the space row immediately so the
		// UI can render the failure while the operation waits for retry.
		message := result.S("error")
		if message == "" {
			message = "external_failure"
		}
		pluginInstanceWriteback(t, o, "", "failed", "", &message, 0)
	}
	t.exec("UPDATE external_effects SET state=$2,external_id=COALESCE($3,external_id),result=$4,reconciled_epoch=$5 WHERE id=$1", e.S("id"), state, nullable(external), jsonText(result), o.N("controllerEpoch"))
	t.exec("UPDATE operations SET version=version+1,updated_at=now() WHERE id=$1", o.S("id"))
	return Object{"effect": t.one("SELECT * FROM external_effects WHERE id=$1", e.S("id")), "operation": t.one("SELECT * FROM operations WHERE id=$1", o.S("id"))}
}

func commitID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func completedEffect(t *transaction, o Object, kind, wid string) Object {
	e := effectFor(t, o.S("id"), kind, wid)
	require(e != nil && e.S("state") == "succeeded" && e.N("reconciledEpoch") == o.N("controllerEpoch"), 409, "effect_incomplete")
	return e
}

func advance(t *transaction, r *ControlRequest, o Object) Object {
	reconciled(t, o)
	checkResidualOperation(t, o)
	next := ""
	wid := o.S("workspaceId")
	switch o.S("step") {
	case "sandbox":
		e := completedEffect(t, o, "sandbox_ensure", wid)
		t.exec("UPDATE sandbox_instances SET substrate_sandbox_id=$2,observed_state='starting' WHERE id=$1 AND substrate_sandbox_id IS NULL AND terminated_at IS NULL", e.S("id"), e.S("externalId"))
		next = "node"
	case "node":
		currentNode(t, wid)
		t.exec("UPDATE sandbox_instances SET observed_state='running' WHERE workspace_id=$1 AND terminated_at IS NULL", wid)
		switch o.S("kind") {
		case "create_project", "create_workspace":
			// A new Workspace has a connected Node but no code yet: admission waits for clone and plugins.
			next = "clone"
		case "start", "restart":
			next = finishPluginGate(t, o, wid)
		default:
			openWorkspace(t, o, wid)
			next = "done"
		}
	case "clone":
		advanceClone(t, o, wid)
		next = finishPluginGate(t, o, wid)
	case "quiesce":
		// Repository Operations already running when the Project entered deleting may still write
		// to its Git Server repository; deletion starts only after they have all ended.
		if o.S("kind") == "delete_project" {
			require(!repositoryOperationsUnfinished(t, o.S("projectId")), 409, "repository_operation_unfinished")
		}
		for _, w := range operationWorkspaces(t, o) {
			checkResidualCleanupActivities(t, w, o)
			live := t.one("SELECT id FROM sandbox_instances WHERE workspace_id=$1 AND terminated_at IS NULL", w.S("id"))
			if live != nil {
				require(t.one("SELECT id FROM node_instances WHERE sandbox_instance_id=$1 AND ended_at IS NULL AND idle_admission_epoch=$2 AND connection_state='connected' AND last_seen_at>clock_timestamp()-interval '30 seconds'", live.S("id"), w.N("admissionEpoch")) != nil, 409, "idle_unconfirmed")
			}
		}
		next = "terminate"
	case "terminate":
		for _, w := range operationWorkspaces(t, o) {
			live := t.one("SELECT id FROM sandbox_instances WHERE workspace_id=$1 AND terminated_at IS NULL", w.S("id"))
			if live != nil {
				completedEffect(t, o, "sandbox_terminate", w.S("id"))
				if row := residualOperation(t, o); row != nil {
					require(residualSandboxTerminated(t, row, live.S("id")), 409, "termination_unconfirmed")
				}
				t.exec("UPDATE node_instances SET ended_at=now(),connection_state='ended',version=version+1 WHERE sandbox_instance_id=$1 AND ended_at IS NULL", live.S("id"))
				t.exec("UPDATE sandbox_instances SET observed_state='terminated',terminated_at=now() WHERE id=$1", live.S("id"))
			}
		}
		switch o.S("kind") {
		case "restart":
			t.exec("UPDATE workspaces SET desired_state='running',observed_state='starting',version=version+1 WHERE id=$1", wid)
			t.exec("UPDATE runtime_controls SET control_epoch=control_epoch+1,binding_confirmed=false,bound_sandbox_id=NULL,input_closed=false,version=version+1 WHERE workspace_id=$1", wid)
			next = "sandbox"
		case "stop", "administrative_stop":
			t.exec("UPDATE workspaces SET observed_state='stopped',version=version+1 WHERE id=$1", wid)
			next = "done"
		default:
			next = "cleanup"
		}
	case "cleanup":
		if !completeResidualReclamation(t, o) {
			return t.one("SELECT * FROM operations WHERE id=$1", o.S("id"))
		}
		// Each Workspace's data was deleted by its own effect, planned only after its sandbox ended.
		for _, w := range operationWorkspaces(t, o) {
			completedEffect(t, o, "workspace_data_delete", w.S("id"))
		}
		if o.S("kind") == "delete_project" {
			require(t.one("SELECT s.id FROM sandbox_instances s JOIN workspaces w ON w.id=s.workspace_id WHERE w.project_id=$1 AND s.terminated_at IS NULL", o.S("projectId")) == nil, 409, "termination_unconfirmed")
			for _, w := range operationWorkspaces(t, o) {
				deleteWorkspace(t, w.S("id"))
			}
			t.exec("UPDATE projects SET lifecycle='deleted',deleted_at=now(),version=version+1 WHERE id=$1", o.S("projectId"))
		} else {
			deleteWorkspace(t, wid)
		}
		next = "done"
	case "plugin":
		// Item failures are already on the instances. The step still finishes so one broken plugin
		// cannot keep the Workspace from becoming ready.
		require(pluginStepSettled(t, o), 409, "plugin_incomplete")
		if openAfterPlugins(o.S("kind")) {
			openWorkspace(t, o, wid)
		}
		next = "done"
	default:
		reject(409, "invalid_step")
	}
	if next == "done" {
		t.exec("UPDATE operations SET step='done',state='succeeded',error_code=NULL,retry_at=NULL,node_unavailable_attempts=0,result=jsonb_build_object('resourceId',COALESCE(workspace_id,project_id)),version=version+1,updated_at=now() WHERE id=$1", o.S("id"))
		finishRuntimeMaintenance(t, o.S("id"))
		if w := t.one("SELECT issue_run_id, workflow_run_id FROM workspaces WHERE id=$1", nullable(wid)); w != nil {
			// A Workspace belongs to at most one run of either kind (0039's XOR), so at most one binding
			// fires. `create_workspace` settlement is IssueRun business: a workflow run reads its
			// Workspace's readiness from the row itself. `delete_workspace` is the one terminal every run
			// Workspace shares, and both kinds record their own release fact from it.
			runID := w.S("issueRunId")
			if runID == "" {
				runID = w.S("workflowRunId")
			}
			if runID != "" {
				switch o.S("kind") {
				case "create_workspace":
					if w.S("issueRunId") != "" {
						runWorkspaceSettled(t, runID, "ready")
					}
				case "delete_workspace":
					if controlledOperationRoot(t, o) == nil {
						runWorkspaceDeleted(t, runID)
					}
				}
			}
		}
	} else {
		t.exec("UPDATE operations SET step=$2,node_unavailable_attempts=0,version=version+1,updated_at=now() WHERE id=$1", o.S("id"), next)
		if next == "clone" {
			// The step is frozen in the transaction that enters it; without a snapshot the operation
			// leaves the Controller here, parked or failed, and returns through a later claim.
			freezeCloneInput(t, t.one("SELECT * FROM operations WHERE id=$1", o.S("id")))
		}
	}
	return t.one("SELECT * FROM operations WHERE id=$1", o.S("id"))
}

// currentNode requires the Node evidence the node step is built on: an initialized, connected Node
// with a fresh heartbeat on the running Workspace's current, live sandbox generation.
func currentNode(t *transaction, wid string) Object {
	w := t.one("SELECT * FROM workspaces WHERE id=$1", wid)
	require(w.S("desiredState") == "running", 409, "resource_unavailable")
	n := t.one("SELECT n.* FROM node_instances n JOIN sandbox_instances s ON s.id=n.sandbox_instance_id WHERE s.workspace_id=$1 AND s.generation=$2 AND s.terminated_at IS NULL AND n.ended_at IS NULL AND n.initialized AND n.connection_state='connected' AND n.last_seen_at>clock_timestamp()-interval '30 seconds'", wid, w.N("runtimeGeneration"))
	require(n != nil, 409, "node_not_ready")
	return n
}

// openWorkspace commits Workspace readiness and admission together with the operation's success.
// The Node is checked again so admission never opens on a Node that went away since the node step.
func openWorkspace(t *transaction, o Object, wid string) {
	currentNode(t, wid)
	t.exec("UPDATE workspaces SET observed_state='ready',admission_open=true,version=version+1 WHERE id=$1", wid)
	t.exec("UPDATE projects SET lifecycle='active',version=version+1 WHERE id=$1 AND lifecycle='provisioning'", o.S("projectId"))
}

func deleteWorkspace(t *transaction, wid string) {
	t.exec("UPDATE workspaces SET observed_state='deleted',admission_open=false,deleted_at=now(),version=version+1 WHERE id=$1", wid)
	t.exec("UPDATE tasks SET deleted_at=now(),version=version+1 WHERE workspace_id=$1", wid)
}
