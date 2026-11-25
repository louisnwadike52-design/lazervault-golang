package proxy

import "strings"

// THE IN-APP SUPPORT DESK's reachable surface.
//
// The desk lets an admin work tickets from the phone, so the app has to reach
// support-service's ADMIN routes — which otherwise exist only behind
// admin-gateway, on a port no handset can see.
//
// ## Why an allowlist and not a prefix
//
// Forwarding all of /v1/admin/support/* would publish every admin capability
// support-service has on the public app gateway: settings, the AI switch,
// email-connection config, the rating summary. The desk needs none of those.
// Authority would still be enforced (support-service re-checks the admin claim
// on every one of these routes, which is what actually protects them) — but
// publishing a capability nobody uses is how a surface grows until something on
// it is wrong.
//
// So the list is the five things the desk does: read the queue, open a ticket,
// reply, change its status, mark it read. Adding a sixth should be a deliberate
// edit here, with the method named.
//
// ## This is not the authorisation
//
// Being on this list only decides whether the request is PROXIED.
// support-service's requireAdmin decides whether it is answered, and a customer
// whose token carries no admin role gets 403 from support-service on every path
// here.
func IsSupportDeskPath(method, path string) bool {
	// "MAY I SEE THE TECHNICAL QUEUE?" — a single boolean, outside the
	// /tickets prefix, which is why it is matched before it.
	//
	// Forwarded because the desk renders a filter from it, and because
	// support-service answers 200-with-false rather than 403: a responder
	// without the role is told "no", not "error", so the app can hide the
	// filter instead of showing a broken one.
	if path == "/v1/admin/support/technical/access" {
		return method == "GET"
	}

	// path is the gateway's wildcard capture: "/v1/admin/support/tickets/...".
	const base = "/v1/admin/support/tickets"
	if !strings.HasPrefix(path, base) {
		return false
	}
	rest := strings.TrimPrefix(path, base)

	// The prefix must end at a SEGMENT boundary. Without this,
	// "/v1/admin/support/ticketsomething" matched the prefix and was then read
	// as the queue — forwarding an admin route nobody vetted, which is the
	// precise failure an allowlist exists to prevent.
	if rest != "" && !strings.HasPrefix(rest, "/") {
		return false
	}

	// The queue itself.
	if rest == "" || rest == "/" {
		return method == "GET"
	}

	// Everything else addresses ONE ticket: /{id}, /{id}/messages, /{id}/read.
	seg := strings.Split(strings.Trim(rest, "/"), "/")
	if len(seg) == 0 || seg[0] == "" {
		return false
	}
	switch len(seg) {
	case 1: // /{id}
		// GET reads the ticket and its messages; PATCH changes status,
		// priority or assignment.
		return method == "GET" || method == "PATCH"
	case 2: // /{id}/messages, /{id}/read, /{id}/escalate, /{id}/return
		switch seg[1] {
		case "messages":
			return method == "POST"
		case "read":
			return method == "POST"
		// ESCALATION FROM THE PHONE. A responder working the desk on a handset
		// meets exactly the tickets they cannot answer, and routing one to the
		// technical team is the action they need at that moment — telling them
		// to find a laptop is how a ticket sits for a day.
		//
		// Authority is unchanged: support-service demands a note on escalate
		// and a technical role on return, whatever gateway the call arrived
		// through.
		case "escalate":
			return method == "POST"
		case "return":
			return method == "POST"
		// REPLY WITH AI, from the phone.
		//
		// The desk exists because support arrives at every hour and the
		// dashboard needs a laptop; a responder on a handset is exactly the
		// one who most needs a draft to edit rather than a blank box and a
		// thumb keyboard.
		//
		// SAFE TO FORWARD BECAUSE IT SENDS NOTHING. The draft comes back as
		// JSON for the responder to read; the only route that writes to a
		// customer's thread is /messages, which is already on this list and
		// unchanged. Authority is also unchanged — support-service applies
		// the same requireAdmin to this route as to every other one here.
		case "ai-draft":
			return method == "POST"
		}
		return false
	default:
		return false
	}
}
