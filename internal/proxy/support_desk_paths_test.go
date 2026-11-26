package proxy

import "testing"

// What the app may reach on support-service's ADMIN surface.
//
// The risk this pins is drift in ONE direction: a careless widening (a prefix
// match, an extra method) publishes an admin capability on the public app
// gateway. Each refusal below is a capability deliberately NOT published.
func TestIsSupportDeskPath(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         bool
		why          string
	}{
		// ---- the desk's five jobs -------------------------------------------
		{"GET", "/v1/admin/support/tickets", true, "read the queue"},
		{"GET", "/v1/admin/support/tickets/", true, "the queue, trailing slash"},
		{"GET", "/v1/admin/support/tickets/abc-123", true, "open one ticket"},
		{"PATCH", "/v1/admin/support/tickets/abc-123", true, "change status or assignment"},
		{"POST", "/v1/admin/support/tickets/abc-123/messages", true, "reply"},
		{"POST", "/v1/admin/support/tickets/abc-123/read", true, "mark read"},

		// ---- NOT the desk ---------------------------------------------------
		{"POST", "/v1/admin/support/tickets", false,
			"creating a ticket AS an admin is a dashboard job, not a phone one"},
		{"DELETE", "/v1/admin/support/tickets/abc-123", false,
			"nothing on the desk deletes a ticket"},
		{"GET", "/v1/admin/support/settings", false,
			"support settings must not be readable from a handset"},
		{"PUT", "/v1/admin/support/settings", false,
			"and certainly not writable — this is where the AI switch lives"},
		{"GET", "/v1/admin/support/app-rating/summary", false,
			"the ratings summary is a dashboard surface"},
		{"GET", "/v1/admin/support", false, "the admin root is not a desk path"},
		{"GET", "/v1/admin/support/ticketsomething", false,
			"a prefix that merely STARTS with tickets is not a ticket route"},
		{"GET", "/v1/admin/users", false, "no other admin surface is proxied"},
		{"GET", "/v1/support/tickets", false,
			"the customer path is claimed by the other branch, not this one"},
		{"POST", "/v1/admin/support/tickets/abc/messages/xyz", false,
			"deeper paths are not routes the desk knows"},
	} {
		if got := IsSupportDeskPath(tc.method, tc.path); got != tc.want {
			t.Errorf("IsSupportDeskPath(%q, %q) = %v, want %v — %s",
				tc.method, tc.path, got, tc.want, tc.why)
		}
	}
}

// An empty or malformed path must never be forwarded.
func TestIsSupportDeskPathRejectsJunk(t *testing.T) {
	for _, p := range []string{"", "/", "/v1", "/v1/admin/support/tickets//",
		"../v1/admin/support/tickets"} {
		if IsSupportDeskPath("GET", p) {
			t.Errorf("forwarded junk path %q", p)
		}
	}
}
