package jed

import (
	"errors"
	"testing"
)

// A page-client commit the owner certainly did not commit (here its write transaction was revoked)
// leaves the client's resident remap list as it was before the commit (deferred-interior.md §9.11):
// the commit installs its own list for its walks, and a later commit plans its deferral from the
// resident list, so a list left behind names pages the rejected commit never wrote.
func TestRejectedClientCommitRestoresTheRemapList(t *testing.T) {
	owner, client := remoteFixture(t)
	st := client.core.storage
	before := st.paging.remap

	s := mustSession(client, SessionOptions{})
	tx, err := s.Begin(t.Context(), TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), "UPDATE t SET v = 'changed' WHERE id = 1000"); err != nil {
		t.Fatal(err)
	}
	po := owner.core.pageOwner()
	if po == nil {
		t.Fatal("the owner handle has no page-service owner")
	}
	// The owner revokes the write transaction while the client's commit is past its plan, after it
	// installed the commit's list and before it sends the delta.
	revoked := false
	clientCommitPlannedHook = func() {
		if !revoked {
			revoked = true
			for _, sc := range po.connections() {
				sc.revoke()
			}
		}
	}
	defer func() { clientCommitPlannedHook = nil }()
	err = tx.Commit(t.Context())
	clientCommitPlannedHook = nil
	if !revoked {
		t.Fatal("the commit never reached its plan")
	}
	var e *EngineError
	if !errors.As(err, &e) || e.Code() != "25P03" {
		t.Fatalf("commit after the revocation: %v, want 25P03", err)
	}
	if st.paging.remap != before {
		t.Fatalf("the rejected commit left its remap list (%d entries) installed", st.paging.remap.len())
	}

	// The next commits plan from the restored list, and the file stays sound.
	for _, sql := range []string{
		"UPDATE t SET v = 'later' WHERE id = 10",
		"UPDATE t SET v = 'last' WHERE id = 1990",
	} {
		if _, err := client.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	report, err := owner.IntegrityCheck(t.Context(), "main", IntegrityCheckOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !report.OK() {
		t.Fatalf("integrity findings after the rejected commit: %+v", report.Findings)
	}
	var got string
	if err := owner.QueryRow(t.Context(), "SELECT string_agg(v, ',' ORDER BY id) FROM t WHERE id IN (10, 1000, 1990)").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "later," + lpadX("1000") + ",last"; got != want {
		t.Fatalf("rows after the rejected commit: %q", got)
	}
}

// A revocation a page read reports inside the commit, after the pager began it (here the live-page
// verification walk's), also leaves the handle usable (deferred-interior.md §9.11): the owner holds
// no write transaction and no commit frame was sent, so the next commit runs.
func TestRevocationACommitReadReportsLeavesTheHandleUsable(t *testing.T) {
	owner, client := remoteFixture(t)
	prev := verifyLivePages.Load()
	setVerifyLivePages(true)
	defer setVerifyLivePages(prev)
	st := client.core.storage

	s := mustSession(client, SessionOptions{})
	tx, err := s.Begin(t.Context(), TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), "UPDATE t SET v = 'changed' WHERE id = 1000"); err != nil {
		t.Fatal(err)
	}
	po := owner.core.pageOwner()
	if po == nil {
		t.Fatal("the owner handle has no page-service owner")
	}
	// Revoke after the plan and empty the client's pool, so the verification walk's next page read
	// reaches the owner and reports the revocation before any commit frame is sent.
	revoked := false
	clientCommitPlannedHook = func() {
		if !revoked {
			revoked = true
			for _, sc := range po.connections() {
				sc.revoke()
			}
			st.paging.pool.invalidateAll()
		}
	}
	defer func() { clientCommitPlannedHook = nil }()
	err = tx.Commit(t.Context())
	clientCommitPlannedHook = nil
	if !revoked {
		t.Fatal("the commit never reached its plan")
	}
	var e *EngineError
	if !errors.As(err, &e) || e.Code() != "25P03" {
		t.Fatalf("commit after the revocation: %v, want 25P03", err)
	}
	if _, err := client.Exec(t.Context(), "UPDATE t SET v = 'later' WHERE id = 10"); err != nil {
		t.Fatalf("the next client commit: %v", err)
	}
	report, err := owner.IntegrityCheck(t.Context(), "main", IntegrityCheckOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !report.OK() {
		t.Fatalf("integrity findings: %+v", report.Findings)
	}
}

func lpadX(s string) string {
	b := make([]byte, 200-len(s))
	for i := range b {
		b[i] = 'x'
	}
	return string(b) + s
}

// A page client's integrity check resolves its pinned generation's child pointers through that
// generation's remap list, not the resident one (deferred-interior.md §9.11): here the client adopts a
// newer generation, whose list redirects a retained interior to a leaf missing a row, between the
// check's pin and its walk.
func TestClientIntegrityCheckUsesThePinnedRemapList(t *testing.T) {
	owner, client := remoteFixture(t)
	st := client.core.storage
	fired := false
	integrityPinnedHook = func() {
		if fired {
			return
		}
		fired = true
		before := st.paging.remap
		if _, err := owner.Exec(t.Context(), "DELETE FROM t WHERE id = 1000"); err != nil {
			t.Error(err)
			return
		}
		var n int64
		if err := client.QueryRow(t.Context(), "SELECT count(*) FROM t").Scan(&n); err != nil || n != 1999 {
			t.Errorf("client read after the owner's delete: %d, %v", n, err)
		}
		if st.paging.remap == before || st.paging.remap.len() == 0 {
			t.Errorf("the client's adoption installed no new remap list (%d entries)", st.paging.remap.len())
		}
	}
	defer func() { integrityPinnedHook = nil }()
	report, err := client.IntegrityCheck(t.Context(), "main", IntegrityCheckOptions{})
	integrityPinnedHook = nil
	if err != nil {
		t.Fatal(err)
	}
	if !fired {
		t.Fatal("the check never pinned")
	}
	if !report.OK() {
		t.Fatalf("findings checking the pinned generation: %+v", report.Findings)
	}
}
