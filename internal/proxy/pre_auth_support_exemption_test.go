package proxy

import (
	"os"
	"strings"
	"testing"
)

// EXACTLY ONE SUPPORT ROUTE MAY SKIP THE JWT GATE.
//
// A locked-out customer has no token, so raising a support request has to work
// without one. Everything else under /v1/support/ carries that customer's own
// tickets and chat — widening this to the prefix would publish them.
//
// Source-level because the mistake is a one-character edit (HasPrefix instead
// of ==, or moving the Use() below the JWT line), and neither changes a
// behaviour a unit test here could reach.
func TestOnlyThePreAuthSupportPathSkipsAuth(t *testing.T) {
	src, err := os.ReadFile("../../main.go")
	if err != nil {
		t.Fatalf("cannot read main.go: %v", err)
	}
	text := string(src)

	start := strings.Index(text, "func interceptPreAuthSupport(")
	if start < 0 {
		t.Fatal("interceptPreAuthSupport is gone — if pre-auth support moved, " +
			"check by hand that no authenticated support route skips the JWT")
	}
	body := text[start:]
	if end := strings.Index(body[1:], "\nfunc "); end > 0 {
		body = body[:end]
	}

	// All THREE pre-auth routes must stay exempt (create, read-back, reply).
	// Dropping read-back or reply would quietly leave a locked-out customer
	// unable to see an agent's answer in the app again.
	for _, exact := range []string{
		`path == "/v1/support/pre-auth/tickets"`,
		`path == "/v1/support/pre-auth/tickets/thread"`,
		`path == "/v1/support/pre-auth/tickets/reply"`,
	} {
		if !strings.Contains(body, exact) {
			t.Errorf("pre-auth exemption lost its EXACT match on %s", exact)
		}
	}
	if strings.Contains(body, "HasPrefix") {
		t.Error("the exemption matches a PREFIX — every authenticated support " +
			"route under it would then be reachable with no token, which " +
			"publishes customers' own tickets")
	}

	// And it must still run BEFORE the gate, or a locked-out user gets a 401.
	pre := strings.Index(text, "interceptPreAuthSupport(supportProxy)")
	jwt := strings.Index(text, "middleware.JWTAuthMiddleware()")
	if pre < 0 || jwt < 0 {
		t.Fatal("could not locate the registration order")
	}
	if pre > jwt {
		t.Error("pre-auth support is registered AFTER JWTAuthMiddleware, so the " +
			"customer it exists for is refused before it runs")
	}
}
