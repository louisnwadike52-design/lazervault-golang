package proxy

import "testing"

// THE DESK'S SURFACE IS AN ALLOW-LIST, and an allow-list is only as good as
// the thing that notices when it stops matching what the app calls.
//
// Asserted as a table of (method, path, want) rather than by reading the
// function, because the defect this catches is a path that LOOKS forwarded —
// right prefix, right verb — and is not, which is invisible until a responder
// taps a button and nothing happens.
func TestEscalationPathsAreForwardedToTheDesk(t *testing.T) {
	cases := []struct {
		method, path string
		want         bool
		why          string
	}{
		{"POST", "/v1/admin/support/tickets/abc/escalate", true,
			"a responder on a handset must be able to route a ticket they cannot answer"},
		{"POST", "/v1/admin/support/tickets/abc/return", true,
			"the technical team works from the same desk"},
		{"GET", "/v1/admin/support/technical/access", true,
			"the desk renders its technical filter from this"},

		// Verbs that would be a different capability.
		{"GET", "/v1/admin/support/tickets/abc/escalate", false,
			"escalate is a POST; a GET here is not a route we publish"},
		{"POST", "/v1/admin/support/technical/access", false,
			"access is a read"},

		// The segment-boundary trap this file already documents, re-asserted
		// for the new prefix: a path that merely STARTS with the allowed one
		// must not be forwarded.
		{"GET", "/v1/admin/support/technical/accessories", false,
			"a longer path must not match the access route by prefix"},
		{"POST", "/v1/admin/support/tickets/abc/escalate/all", false,
			"a third segment is a route nobody vetted"},

		// Still-forbidden admin surface, re-asserted so widening the list for
		// escalation cannot quietly widen it for everything.
		{"GET", "/v1/admin/support/settings", false,
			"operator settings are not part of the desk"},
		{"PUT", "/v1/admin/support/settings", false,
			"operator settings are not part of the desk"},
	}

	for _, c := range cases {
		if got := IsSupportDeskPath(c.method, c.path); got != c.want {
			t.Errorf("IsSupportDeskPath(%q, %q) = %v, want %v — %s",
				c.method, c.path, got, c.want, c.why)
		}
	}
}
