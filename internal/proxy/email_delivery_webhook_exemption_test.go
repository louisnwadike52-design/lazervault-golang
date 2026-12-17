package proxy

import (
	"os"
	"strings"
	"testing"
)

// THE EMAIL DELIVERY WEBHOOKS ARE THE ONLY OTHER SUPPORT ROUTES THAT MAY SKIP JWT.
//
// Brevo and Resend post delivery/bounce receipts with no user token, so these
// two exact routes forward before the gate. They are safe only because
// support-service checks its own ?token= secret and correlates by the message id
// we stamped — so this guard pins the two things that keep it safe: EXACT paths
// (never a prefix, which would expose signed-in customers' support routes with
// no token), and registration BEFORE the JWT middleware (or the provider gets a
// 401 and no receipt ever lands). The Resend path is the one that actually fires
// today (EMAIL_PROVIDER=resend); it was missing from the exemption, so every
// Resend delivery/bounce callback was 401'd and no reply ever advanced past
// "sent".
//
// Source-level because each mistake is a one-character edit that no unit test
// reachable here would catch.
func TestEmailDeliveryWebhookExemptionIsExactAndPreJWT(t *testing.T) {
	src, err := os.ReadFile("../../main.go")
	if err != nil {
		t.Fatalf("cannot read main.go: %v", err)
	}
	text := string(src)

	start := strings.Index(text, "func interceptEmailDeliveryWebhook(")
	if start < 0 {
		t.Fatal("interceptEmailDeliveryWebhook is gone — if the webhook moved, " +
			"check by hand that no authenticated support route skips the JWT")
	}
	body := text[start:]
	if end := strings.Index(body[1:], "\nfunc "); end > 0 {
		body = body[:end]
	}

	if !strings.Contains(body, `path == "/v1/support/email/delivery"`) {
		t.Error("the webhook exemption lost its EXACT match on /v1/support/email/delivery (Brevo)")
	}
	if !strings.Contains(body, `path == "/v1/support/email/resend-delivery"`) {
		t.Error("the webhook exemption lost its EXACT match on /v1/support/email/resend-delivery " +
			"(Resend — the active provider; without it every delivery receipt is 401'd)")
	}
	if strings.Contains(body, "HasPrefix") {
		t.Error("the webhook exemption matches a PREFIX — every authenticated " +
			"support route under it would then be reachable with no token")
	}

	// It must run BEFORE the gate, or Brevo's webhook is 401'd and the receipt
	// never reaches the message row.
	hook := strings.Index(text, "interceptEmailDeliveryWebhook(supportProxy)")
	jwt := strings.Index(text, "middleware.JWTAuthMiddleware()")
	if hook < 0 || jwt < 0 {
		t.Fatal("could not locate the registration order")
	}
	if hook > jwt {
		t.Error("the email delivery webhook is registered AFTER JWTAuthMiddleware, " +
			"so Brevo's tokenless webhook is refused before it runs")
	}
}
