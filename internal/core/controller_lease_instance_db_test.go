package core

// The global coordination lease belongs to one Controller process, not only to the persistent
// ControllerId its calls declare. A takeover after lease expiry gives the replacement process the
// next epoch; the paused original process, declaring the same ControllerId, must neither confirm
// that live lease nor write Node evidence under the adopted epoch (circus#345). The scene uses the
// real PostgreSQL control transactions, including the Node report that closes and restores
// admission.

import (
	"context"
	"errors"
	"testing"

	"github.com/golang-jwt/jwt/v5"
)

func leaseProcess(subject, instance string) *Claims {
	return &Claims{Kind: "service", Role: "controller", Instance: instance, RegisteredClaims: jwt.RegisteredClaims{Subject: subject}}
}

func leaseTestRow(t *testing.T, s *Store, query string, args ...any) Object {
	t.Helper()
	out, err := s.transact(context.Background(), func(tx *transaction) Object { return tx.one(query, args...) })
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func expectFault(t *testing.T, err error, status int, code string) {
	t.Helper()
	var fault *Fault
	if !errors.As(err, &fault) || fault.Status != status || fault.Code != code {
		t.Fatalf("fault = %v; want %d %s", err, status, code)
	}
}

func TestTakeoverLeaseDoesNotAdoptAnotherProcessSameControllerID(t *testing.T) {
	s := dispatcherDB(t)
	seed := seedDispatchScene(t, s.Pool, false)
	workspace := leaseTestRow(t, s, "SELECT id FROM workspaces WHERE project_id=$1 AND kind='main'", seed.project).S("id")
	if _, err := s.Pool.Exec(`UPDATE workspaces SET desired_state='running',observed_state='ready',admission_open=true,base_commit_id=$2,version=version+1 WHERE id=$1`, workspace, baseCommit); err != nil {
		t.Fatal(err)
	}
	sandboxID, _ := bindConnectedNode(t, s, workspace)
	if _, err := s.Pool.Exec(`UPDATE sandbox_instances SET substrate_sandbox_id='substrate-sandbox' WHERE id=$1`, sandboxID); err != nil {
		t.Fatal(err)
	}
	node := leaseTestRow(t, s, "SELECT id,version FROM node_instances WHERE sandbox_instance_id=$1 AND ended_at IS NULL", sandboxID)

	// The paused original process held epoch 3 until its lease expired.
	if _, err := s.Pool.Exec(`INSERT INTO controller_leases(name,holder_id,instance_id,epoch,expires_at) VALUES('global','local-controller','process-a',3,clock_timestamp()-interval '1 second')`); err != nil {
		t.Fatal(err)
	}
	processA, processB := leaseProcess("local-controller", "process-a"), leaseProcess("local-controller", "process-b")

	// The replacement process takes epoch 4 for the same persistent ControllerId.
	taken, err := s.Control(context.Background(), &ControlRequest{Action: "lease_acquire", Body: Object{}, Service: processB})
	if err != nil {
		t.Fatal(err)
	}
	if taken.N("epoch") != 4 || taken.S("holderId") != "local-controller" {
		t.Fatalf("replacement lease = %v; want epoch 4 held by local-controller", taken)
	}
	// The holder process repeating the call still confirms its own lease.
	confirmed, err := s.Control(context.Background(), &ControlRequest{Action: "lease_acquire", Body: Object{}, Service: processB})
	if err != nil || confirmed.N("epoch") != 4 {
		t.Fatalf("same instance confirm = %v (%v); want epoch 4", confirmed, err)
	}
	// The other process behind the same ControllerId cannot adopt the live epoch.
	_, err = s.Control(context.Background(), &ControlRequest{Action: "lease_acquire", Body: Object{}, Service: processA})
	expectFault(t, err, 409, "lease_held")

	report := func(epoch int64, submission string) error {
		_, err := s.Control(context.Background(), &ControlRequest{
			Action: "report_node_status", SubmissionID: submission, Service: processA,
			Body: Object{"epoch": epoch, "nodeInstanceId": node.S("id"), "version": node.N("version"), "connectionState": "disconnected", "initialized": true},
		})
		return err
	}
	// Its remembered old epoch is stale, and even the current epoch does not match its process instance.
	expectFault(t, report(3, "stale-process-old-epoch"), 409, "stale_controller")
	expectFault(t, report(4, "stale-process-current-epoch"), 409, "stale_controller")
	workspaceAfter := leaseTestRow(t, s, "SELECT * FROM workspaces WHERE id=$1", workspace)
	if workspaceAfter.S("observedState") != "ready" || !workspaceAfter.B("admissionOpen") {
		t.Fatalf("stale process writes closed the Workspace: %s admission=%v", workspaceAfter.S("observedState"), workspaceAfter.B("admissionOpen"))
	}
	if nodeAfter := leaseTestRow(t, s, "SELECT * FROM node_instances WHERE id=$1", node.S("id")); nodeAfter.S("connectionState") != "connected" || nodeAfter.N("version") != node.N("version") {
		t.Fatalf("stale process changed the Node: %v", nodeAfter)
	}

	// Only the holder process can report a session loss, which is the write that closed admission.
	disconnected, err := s.Control(context.Background(), &ControlRequest{
		Action: "report_node_status", SubmissionID: "holder-disconnect", Service: processB,
		Body: Object{"epoch": int64(4), "nodeInstanceId": node.S("id"), "version": node.N("version"), "connectionState": "disconnected", "initialized": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if w := leaseTestRow(t, s, "SELECT * FROM workspaces WHERE id=$1", workspace); w.S("observedState") != "unavailable" || w.B("admissionOpen") {
		t.Fatalf("the holder's disconnect must close admission: %s admission=%v", w.S("observedState"), w.B("admissionOpen"))
	}
	if _, err := s.Control(context.Background(), &ControlRequest{
		Action: "report_node_status", SubmissionID: "holder-reconnect", Service: processB,
		Body: Object{"epoch": int64(4), "nodeInstanceId": node.S("id"), "version": disconnected.N("version"), "connectionState": "connected", "initialized": true},
	}); err != nil {
		t.Fatal(err)
	}
	if w := leaseTestRow(t, s, "SELECT * FROM workspaces WHERE id=$1", workspace); w.S("observedState") != "ready" || !w.B("admissionOpen") {
		t.Fatalf("the holder's reconnect must restore admission: %s admission=%v", w.S("observedState"), w.B("admissionOpen"))
	}

	// Releasing hands the lease to another process with a new epoch.
	if _, err := s.Control(context.Background(), &ControlRequest{Action: "lease_release", Body: Object{"epoch": int64(4)}, Service: processB}); err != nil {
		t.Fatal(err)
	}
	next, err := s.Control(context.Background(), &ControlRequest{Action: "lease_acquire", Body: Object{}, Service: processA})
	if err != nil || next.N("epoch") != 5 {
		t.Fatalf("released lease acquire = %v (%v); want epoch 5", next, err)
	}
}
