package proxy

import "testing"

// REPLY WITH AI MUST BE REACHABLE FROM THE DESK, AND NOTHING ELSE MAY BE.
//
// The allow-list is the only thing standing between the handset and the rest
// of the admin surface, and a feature left off it fails SILENTLY — the request
// is simply not forwarded, the app shows an error it cannot explain, and the
// server logs nothing because it never saw the call. That has happened here
// before (support message editing), so the route gets its own guard.
func TestTheDeskMayAskForADraft(t *testing.T) {
	const path = "/v1/admin/support/tickets/7f21665b-e6bf-4055-8de7-bc85b1607545/ai-draft"
	if !IsSupportDeskPath("POST", path) {
		t.Fatal("the desk cannot reach ai-draft — Reply with AI would fail on " +
			"the phone with no server-side trace of the attempt")
	}
	// A draft is produced by POST. Nothing else on that path is a route.
	for _, m := range []string{"GET", "PATCH", "DELETE", "PUT"} {
		if IsSupportDeskPath(m, path) {
			t.Errorf("%s on ai-draft is forwarded; only POST is a route", m)
		}
	}
}

// Allowing one new segment must not have widened anything else.
func TestTheDraftRouteDidNotWidenTheAllowList(t *testing.T) {
	const id = "/v1/admin/support/tickets/abc"
	for _, tc := range []struct {
		method, path, why string
	}{
		{"POST", id + "/ai-draft/send",
			"a deeper path under ai-draft is not a route — a 'send' variant " +
				"must never be reachable from a handset by accident"},
		{"POST", id + "/ai-drafts", "a near-miss segment is not the route"},
		{"POST", id + "/ai", "a prefix of the segment is not the route"},
		{"POST", "/v1/admin/support/ai-draft",
			"the draft is addressed to a TICKET; without one there is nothing " +
				"to answer and this is not a ticket path"},
	} {
		if IsSupportDeskPath(tc.method, tc.path) {
			t.Errorf("forwarded %s %s — %s", tc.method, tc.path, tc.why)
		}
	}
}
