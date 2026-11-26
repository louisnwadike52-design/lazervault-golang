package proxy

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"

	accountspb "accounts-service/proto"
	groupaccountspb "group-accounts-service/proto"
	pb "lazervaultGo/pb"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog/log"
	"google.golang.org/grpc/metadata"
)

// UnifiedSearchProxy composes a LOCAL-first → GLOBAL user search as a single
// BFF aggregation over two EXISTING gRPC APIs (no new microservice RPC):
//
//  1. LOCAL: the caller's own SAVED RECIPIENTS (accounts-service ListRecipients),
//     matched in-gateway on alias, name, email, phone, account number — with
//     ALIAS matches ranked first. This is what lets "send 500 to Mum" resolve
//     a user-defined nickname before hitting the global directory.
//  2. GLOBAL: the platform user directory (auth-service SearchUsers: username,
//     name, email, phone), paginated, de-duplicated against the local matches.
//  3. ORG: users that belong to organization/group accounts
//     (group-accounts-service SearchUsers). These would otherwise never appear
//     in the directory search, so an org-only member was previously
//     un-findable. Deduped against local + global + self, appended to global.
//
// A single user's saved-recipient set is small and indexed by user_id, so we
// pull it once (bounded by localRecipientCap) and filter in memory — cheap, no
// N+1, no proto churn. Reusable by Flutter, chat, and voice over HTTP.
type UnifiedSearchProxy struct {
	recipientClient accountspb.RecipientServiceClient
	authClient      pb.AuthServiceClient
	// groupAcctClient is optional — when nil (dial failed at boot) org users are
	// simply omitted and the local + global search still works.
	groupAcctClient groupaccountspb.GroupAccountServiceClient
	// accountsClient answers "can this person actually be paid". Optional: when
	// nil the search behaves exactly as it did before the filter existed.
	accountsClient accountspb.AccountsServiceClient
}

// NewUnifiedSearchProxy builds the proxy from the same gRPC clients the
// recipient/auth proxies already use. groupAcctClient may be nil (org search
// then degrades gracefully).
func NewUnifiedSearchProxy(rc accountspb.RecipientServiceClient, ac pb.AuthServiceClient, gac groupaccountspb.GroupAccountServiceClient) *UnifiedSearchProxy {
	return &UnifiedSearchProxy{recipientClient: rc, authClient: ac, groupAcctClient: gac}
}

// WithAccountsClient enables the payable filter.
//
// Separate from the constructor so every existing caller keeps compiling and so
// the filter is explicitly opt-in at the wiring site rather than an invisible
// behaviour change.
func (p *UnifiedSearchProxy) WithAccountsClient(ac accountspb.AccountsServiceClient) *UnifiedSearchProxy {
	p.accountsClient = ac
	return p
}

// keepPayable drops directory users who cannot receive money.
//
// The directory finds PEOPLE; it does not know who has a wallet. A user who
// never finished KYC has no personal account, so picking them could only ever
// end in an error — after the sender had chosen them, typed an amount and
// entered their PIN. Filtering here fixes every recipient picker at once
// (Send Funds, split-bill, request, tag-pay) instead of each one separately.
//
// SAVED recipients are deliberately NOT filtered. The user put them there, they
// may be external bank accounts with no LazerVault user at all, and silently
// removing someone's own saved contact is worse than letting the transfer fail
// with a message.
//
// Degrades OPEN on any failure: if accounts-service is unreachable or errors,
// the unfiltered list is returned. An over-inclusive search that occasionally
// errors later beats a search that mysteriously finds nobody.
// keepPayable drops people who cannot receive, and FILLS IN the account each
// of the survivors should be paid into.
//
// The second half is why this is not just a filter. auth-service's user search
// returns primary_account_id as "" with the comment "Populated by calling
// service via accounts-service lookup" — and no calling service ever did it,
// so every directory hit in every surface carried an empty account id. The
// chat and voice agents then used the USER id as the destination, which is how
// "send to praiz" (2026-10-06) resolved the right person and still could not
// pay them.
//
// The id costs nothing extra: this call already finds the account in order to
// decide payability, and now returns it instead of discarding it.
func (p *UnifiedSearchProxy) keepPayable(
	ctx context.Context, items []unifiedResultItem, currency string,
	preferredCurrency string,
) []unifiedResultItem {
	if p.accountsClient == nil || len(items) == 0 {
		return items
	}

	ids := make([]string, 0, len(items))
	for _, it := range items {
		if it.UserID != "" {
			ids = append(ids, it.UserID)
		}
	}
	if len(ids) == 0 {
		return items
	}

	resp, err := p.accountsClient.FilterPayableUsers(ctx, &accountspb.FilterPayableUsersRequest{
		UserIds:  ids,
		Currency: currency,
		// Orders WHICH account is named; never narrows who is offered. Without
		// it a caller who sends NGN could be handed someone's GBP wallet as
		// the destination, because this endpoint deliberately does not filter
		// by currency (see the call site).
		PreferredCurrency: preferredCurrency,
	})
	if err != nil || resp == nil {
		log.Error().Err(err).Msg("unified-search: payable filter failed; returning unfiltered results")
		return items
	}

	payable := make(map[string]bool, len(resp.GetPayableUserIds()))
	for _, id := range resp.GetPayableUserIds() {
		payable[id] = true
	}
	accounts := resp.GetPrimaryAccountIds()

	kept := make([]unifiedResultItem, 0, len(items))
	for _, it := range items {
		// An item with no user id is not a directory person (it is an external
		// or group entry) and is left alone.
		if it.UserID == "" || payable[it.UserID] {
			// Fill the destination account, but never overwrite one a SAVED
			// recipient already pinned: a saved payee may be tied to a family
			// or business account deliberately, and the "primary" account is
			// not where that money should go.
			if it.PrimaryAccountID == "" && it.InternalAccountID == "" {
				if acct := accounts[it.UserID]; acct != "" {
					it.PrimaryAccountID = acct
				}
			}
			kept = append(kept, it)
		}
	}
	return kept
}

// localRecipientCap bounds the saved-recipient set we pull for in-gateway
// matching. A single user's saved list is small; 500 covers essentially
// everyone while keeping the call cheap.
const localRecipientCap = 500

// minQueryRunes mirrors auth-service's minimum query length (2) so we never
// fan out an unbounded search on a single character.
const minQueryRunes = 2

// unifiedResultItem is the merged shape returned for both saved and global hits.
type unifiedResultItem struct {
	Source           string `json:"source"`       // "saved" | "global"
	UserID           string `json:"user_id"`      // internal user UUID (empty for external saved recipients)
	RecipientID      string `json:"recipient_id"` // saved recipient id (saved only)
	DisplayName      string `json:"display_name"` // alias if present, else name/username
	Name             string `json:"name"`
	Alias            string `json:"alias"`
	Username         string `json:"username"`
	Email            string `json:"email"`
	PhoneNumber      string `json:"phone_number"`
	AccountNumber    string `json:"account_number"`
	BankName         string `json:"bank_name"`
	ProfilePicture   string `json:"profile_picture"`
	PrimaryAccountID string `json:"primary_account_id"`
	// InternalAccountID is the saved recipient's DESTINATION account — the
	// account id the payee was pinned to, which is not necessarily their
	// primary one (a saved number often belongs to a family or business
	// account). Set for saved internal rows only; for a directory row the
	// caller has not chosen an account yet, so PrimaryAccountID is the right
	// default there.
	InternalAccountID string `json:"internal_account_id"`
	AccountHolderName string `json:"account_holder_name"`
	IsLazervault      bool   `json:"is_lazervault_user"`
	IsSaved           bool   `json:"is_saved"`
	IsFavorite        bool   `json:"is_favorite"`
	MatchedField      string `json:"matched_field"` // alias|name|email|phone|account|username|""
	Type              string `json:"type"`          // internal|external
}

// HandleUnifiedSearch serves GET /api/v1/users/search-unified?q=&limit=&offset=
//
// Response: {local:[...], global:[...], has_more:bool, next_offset:int}.
// `local` is populated only on the first page (offset==0); subsequent pages
// continue paginating the global directory.
func (p *UnifiedSearchProxy) HandleUnifiedSearch(c *gin.Context) {
	query := strings.TrimSpace(c.Query("q"))
	if query == "" {
		query = strings.TrimSpace(c.Query("query"))
	}
	limit := atoiDefault(c.Query("limit"), 20)
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	offset := atoiDefault(c.Query("offset"), 0)
	if offset < 0 {
		offset = 0
	}

	// internal_only scopes results to LazerVault USERS — the "find a person"
	// mode used by the split-bill participant picker and the send-funds person
	// search. When true we drop saved EXTERNAL bank recipients (a Kuda/GTB
	// account is not a LazerVault user and can't be a split participant / tagged
	// / paid in-app), keeping only saved internal recipients + the directory.
	// Default false preserves the existing behavior for the external-bank
	// send-funds flow, which legitimately searches saved external recipients.
	internalOnly := c.Query("internal_only") == "true" || c.Query("lazervault_only") == "true"

	if len([]rune(query)) < minQueryRunes {
		c.JSON(http.StatusOK, gin.H{
			"local": []unifiedResultItem{}, "global": []unifiedResultItem{},
			"has_more": false, "next_offset": 0,
		})
		return
	}

	// Forward the caller's bearer token to downstream gRPC so both services
	// authenticate as the SAME user (local recipients are per-user; global
	// search runs in the caller's auth context).
	outCtx := p.outgoingCtx(c)

	// The authenticated caller — NEVER return the user to themselves (you can't
	// send to / tag / split with yourself). Set by JWTAuthMiddleware.
	callerID := strings.TrimSpace(c.GetString("user_id"))

	// TEMP diagnostic: confirm auth is reaching the downstream calls.
	log.Info().
		Str("q", query).
		Bool("has_auth_header", c.GetHeader("Authorization") != "").
		Bool("has_caller_id", callerID != "").
		Int("offset", offset).
		Msg("unified-search: handling request")

	q := strings.ToLower(query)
	digits := digitsOnly(query)

	// ---- Phase 1: LOCAL saved recipients (first page only) ----
	local := []unifiedResultItem{}
	localUserIDs := map[string]bool{}
	if offset == 0 {
		page, pageSize := int32(1), int32(localRecipientCap)
		lr, lerr := p.recipientClient.ListRecipients(outCtx, &accountspb.ListRecipientsRequest{
			Page: &page, PageSize: &pageSize,
		})
		if lerr != nil {
			log.Error().Err(lerr).Str("q", query).Msg("unified-search: ListRecipients (local) failed")
		}
		if lerr == nil && lr != nil {
			for _, r := range lr.GetRecipients() {
				if callerID != "" && r.GetInternalUserId() == callerID {
					continue // never the caller themselves
				}
				// Person-search mode: keep only saved recipients that ARE LazerVault
				// users (internal type / linked internal user id). External bank
				// recipients have no user identity to resolve against.
				if internalOnly && r.GetType() != "internal" && r.GetInternalUserId() == "" {
					continue
				}
				field := matchRecipient(r, q, digits)
				if field == "" {
					continue
				}
				local = append(local, recipientToItem(r, field))
				if uid := r.GetInternalUserId(); uid != "" {
					localUserIDs[uid] = true
				}
			}
			// alias matches first, then favorites, then name A→Z.
			sort.SliceStable(local, func(i, j int) bool {
				ai, aj := local[i].MatchedField == "alias", local[j].MatchedField == "alias"
				if ai != aj {
					return ai
				}
				if local[i].IsFavorite != local[j].IsFavorite {
					return local[i].IsFavorite
				}
				return strings.ToLower(local[i].DisplayName) < strings.ToLower(local[j].DisplayName)
			})
			// Saved INTERNAL recipients don't store a username, but username-keyed
			// surfaces (split-bill, tag-pay, family invite) reject empty usernames
			// as "not on LazerVault". Resolve the handle from the directory so a
			// saved LazerVault contact picked by alias is fully usable.
			p.enrichUsernames(outCtx, local)
		}
	}

	// ---- Phase 2: DIRECTORY users (auth-service, paginated, deduped vs local+self)
	directory := []unifiedResultItem{}
	hasMore := false
	gr, gerr := p.authClient.SearchUsers(outCtx, &pb.UserSearchRequest{
		Query: query, Limit: int32(limit), Offset: int32(offset),
	})
	if gerr != nil {
		log.Error().Err(gerr).Str("q", query).Msg("unified-search: SearchUsers (global) failed")
	}
	if gerr == nil && gr != nil {
		raw := gr.GetUsers()
		hasMore = len(raw) >= limit // full page back ⇒ probably more
		for _, u := range raw {
			if callerID != "" && u.GetUserId() == callerID {
				continue // never the caller themselves
			}
			if localUserIDs[u.GetUserId()] {
				continue // already shown as a saved contact above
			}
			directory = append(directory, userToItem(u))
		}
	}

	// ---- Phase 3: FINANCIAL CONNECTIONS (org/group members) ----
	// Ranked ABOVE the general directory — a group/org connection is a stronger
	// relationship than a stranger, so the search order is:
	//   saved recipients (alias-first) → financial connections → general users.
	// FIRST PAGE ONLY: org search isn't paginated, so fetching it per-page would
	// duplicate members across load-more pages. Best-effort: a failure here must
	// never blank the whole result.
	orgItems := []unifiedResultItem{}
	orgSeen := make(map[string]bool)
	if offset == 0 && p.groupAcctClient != nil {
		if or, oerr := p.groupAcctClient.SearchUsers(outCtx, &groupaccountspb.SearchUsersRequest{
			Query: query, Limit: int32(limit),
		}); oerr != nil {
			log.Error().Err(oerr).Str("q", query).Msg("unified-search: SearchUsers (org) failed")
		} else if or != nil {
			for _, m := range or.GetUsers() {
				uid := m.GetUserId()
				if uid == "" || orgSeen[uid] {
					continue
				}
				if callerID != "" && uid == callerID {
					continue // never the caller themselves
				}
				if localUserIDs[uid] {
					continue // already shown as a saved contact above
				}
				orgSeen[uid] = true
				orgItems = append(orgItems, groupMemberToItem(m))
			}
		}
	}

	// Assemble global = financial connections FIRST, then the general directory
	// with anyone already shown as a connection removed (the connection wins).
	global := make([]unifiedResultItem, 0, len(orgItems)+len(directory))
	global = append(global, orgItems...)
	for _, d := range directory {
		if d.UserID != "" && orgSeen[d.UserID] {
			continue
		}
		global = append(global, d)
	}

	// Drop anyone who cannot actually be paid.
	//
	// Applied to `global` only — directory people and org members, who are
	// offered BY the platform. Saved recipients are the user's own list and are
	// left untouched.
	//
	// Filtered after the merge so one call covers both sources, and after dedupe
	// so the same person is not asked about twice.
	//
	// No currency is passed: this endpoint has no amount or source wallet yet,
	// so the question here is the weaker "has a personal account at all". The
	// currency-specific check belongs at the point the transfer is priced, where
	// the sending wallet is known.
	// The caller's own currency, from the header the app already sends. Used
	// only to PICK the destination account, not to filter — see keepPayable.
	// Empty is fine and means "no preference", i.e. exactly today's ordering.
	global = p.keepPayable(outCtx, global, "", strings.ToUpper(strings.TrimSpace(c.GetHeader("X-Currency"))))

	// Don't mask a real failure as "no matches": if the directory search errored
	// and we have nothing local to fall back on, surface it so the app shows an
	// error state (and the cause lands in the gateway log above) instead of an
	// empty, misleading 200.
	if gerr != nil && len(local) == 0 {
		c.JSON(http.StatusBadGateway, gin.H{
			"error":   "search_unavailable",
			"message": "Search is temporarily unavailable. Please try again.",
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"local":       local,
		"global":      global,
		"has_more":    hasMore,
		"next_offset": offset + limit,
	})
}

// enrichUsernames fills in the LazerVault @handle for saved INTERNAL
// recipients that don't carry one (the recipient row stores no username).
//
// ONE BULK LOOKUP, MATCHED BY ID.
//
// This used to issue up to twelve directory NAME searches — originally
// sequential, later concurrent — on the hot path of every recipient search,
// to fill in a cosmetic handle. Each is a trigram scan over the whole user
// table, so at platform scale twelve of them cost twelve scans whether or not
// they overlap in time; concurrency only hid the latency.
//
// Matching by NAME was also wrong, not merely slow. Two people share a name
// and the loop took whichever row happened to carry the right id; and a holder
// who has opted out of search does not come back from a name query at all, so
// their @handle silently stopped appearing to payers who had already saved
// them. GetUsersDisplayByIds resolves every id in one `id IN (...)` query,
// matches on the id itself, and is deliberately unfiltered — drawing the name
// of someone the payer has ALREADY saved is not choosing a payee.
//
// Still bounded to maxEnrich: the cap is now about response size rather than
// query count, but an unbounded id list crossing a service boundary is still
// a fan-out waiting to happen.
func (p *UnifiedSearchProxy) enrichUsernames(ctx context.Context, items []unifiedResultItem) {
	const maxEnrich = 12

	idx := make([]int, 0, maxEnrich)
	ids := make([]string, 0, maxEnrich)
	for i := range items {
		if len(idx) >= maxEnrich {
			break
		}
		it := &items[i]
		if it.Source != "saved" || !it.IsLazervault || it.UserID == "" ||
			it.Username != "" {
			continue
		}
		// The NAME is no longer required — it was only ever the query. A saved
		// recipient with an id and no name is exactly the row this is most
		// worth running for.
		idx = append(idx, i)
		ids = append(ids, it.UserID)
	}
	if len(ids) == 0 {
		return
	}

	// THE SERVICE NAME IS ASSERTED HERE, not relayed.
	//
	// auth-service gates this RPC on `x-service-name` being on its own
	// allow-list. outgoingCtx builds metadata from scratch — it never copies
	// inbound headers — so the only way that header exists on this call is
	// because this line puts it there, which is what stops a client-supplied
	// value from ever reaching the check. The same shape group-accounts-service
	// uses, and the reason auth's allow-list names services rather than
	// gateways in general.
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Set("x-service-name", "core-gateway")
	resp, err := p.authClient.GetUsersDisplayByIds(
		metadata.NewOutgoingContext(ctx, md),
		&pb.GetUsersDisplayByIdsRequest{UserIds: ids})
	if err != nil || resp == nil {
		// Enrichment is cosmetic. A failure leaves the rows exactly as the
		// recipient table has them, which is what they looked like before any
		// of this existed.
		return
	}

	byID := make(map[string]*pb.UserDisplayInfo, len(resp.GetUsers()))
	for _, u := range resp.GetUsers() {
		if u.GetUserId() != "" {
			byID[u.GetUserId()] = u
		}
	}

	for _, i := range idx {
		it := &items[i]
		u, ok := byID[it.UserID]
		if !ok {
			// An id with no user behind it is normal: a saved-recipient row can
			// outlive the account it names.
			continue
		}
		if it.Username == "" {
			it.Username = u.GetUsername()
		}
		if it.ProfilePicture == "" {
			it.ProfilePicture = u.GetProfilePicture()
		}
		// NOTE: primary_account_id is deliberately NOT carried by
		// UserDisplayInfo — it is a money identifier, and that message exists
		// to draw a person. The saved-recipient row already carries the
		// account it was saved against, which is the one the payer chose.
	}
}

// outgoingCtx builds a downstream gRPC context carrying the caller's auth.
func (p *UnifiedSearchProxy) outgoingCtx(c *gin.Context) context.Context {
	md := metadata.New(map[string]string{})
	if auth := c.GetHeader("Authorization"); auth != "" {
		md.Set("authorization", auth)
	}
	// CRITICAL: downstream services (auth-service.SearchUsers,
	// accounts-service.ListRecipients) authenticate via the x-user-id METADATA,
	// not by parsing the JWT. This BFF calls them directly over gRPC, bypassing
	// grpc-gateway's incoming-header→metadata mapping that normally injects
	// x-user-id — so we must set it explicitly from the JWT-verified caller
	// (JWTAuthMiddleware put it in the gin context). Without this,
	// extractUserIDFromContext fails, SearchUsers returns "Authentication
	// required" with an empty list, and the WHOLE unified search silently
	// returns nothing.
	if uid := strings.TrimSpace(c.GetString("user_id")); uid != "" {
		md.Set("x-user-id", uid)
	}
	if rid := c.GetHeader("X-Request-Id"); rid != "" {
		md.Set("x-request-id", rid)
	}
	return metadata.NewOutgoingContext(c.Request.Context(), md)
}

// matchRecipient returns the first field the query matches ("" = no match).
// Order encodes priority: alias > name > email > phone > account.
func matchRecipient(r *accountspb.Recipient, q, digits string) string {
	if a := strings.ToLower(strings.TrimSpace(r.GetAlias())); a != "" && strings.Contains(a, q) {
		return "alias"
	}
	if strings.Contains(strings.ToLower(r.GetName()), q) {
		return "name"
	}
	if e := strings.ToLower(r.GetEmail()); e != "" && strings.Contains(e, q) {
		return "email"
	}
	if digits != "" {
		if pn := digitsOnly(r.GetPhoneNumber()); pn != "" && strings.Contains(pn, digits) {
			return "phone"
		}
		if an := digitsOnly(r.GetAccountNumber()); an != "" && strings.Contains(an, digits) {
			return "account"
		}
	}
	return ""
}

func recipientToItem(r *accountspb.Recipient, field string) unifiedResultItem {
	display := r.GetName()
	if a := strings.TrimSpace(r.GetAlias()); a != "" {
		display = a
	}
	return unifiedResultItem{
		Source:        "saved",
		UserID:        r.GetInternalUserId(),
		RecipientID:   strconv.FormatUint(r.GetId(), 10),
		DisplayName:   display,
		Name:          r.GetName(),
		Alias:         r.GetAlias(),
		Email:         r.GetEmail(),
		PhoneNumber:   r.GetPhoneNumber(),
		AccountNumber: r.GetAccountNumber(),
		BankName:      r.GetBankName(),
		// Carried through so a payee picked from search keeps the identity the
		// recipients service resolved, rather than being re-derived from an
		// account number that belongs to whichever provider was active when it
		// was captured.
		InternalAccountID: r.GetInternalAccountUuid(),
		AccountHolderName: r.GetAccountHolderName(),
		IsLazervault:      r.GetType() == "internal",
		IsSaved:           true,
		IsFavorite:        r.GetIsFavorite(),
		MatchedField:      field,
		Type:              r.GetType(),
	}
}

func userToItem(u *pb.UserLookupResult) unifiedResultItem {
	name := strings.TrimSpace(u.GetFirstName() + " " + u.GetLastName())
	display := name
	if display == "" {
		display = u.GetUsername()
	}
	return unifiedResultItem{
		Source:           "global",
		UserID:           u.GetUserId(),
		DisplayName:      display,
		Name:             name,
		Username:         u.GetUsername(),
		Email:            u.GetEmail(),
		PhoneNumber:      u.GetPhoneNumber(),
		ProfilePicture:   u.GetProfilePicture(),
		PrimaryAccountID: u.GetPrimaryAccountId(),
		IsLazervault:     u.GetIsLazervaultUser(),
		Type:             "internal",
	}
}

// groupMemberToItem maps a group-accounts-service member into the unified result
// shape (org users are internal Lazervault users found via their org membership).
func groupMemberToItem(m *groupaccountspb.GroupMemberMessage) unifiedResultItem {
	name := strings.TrimSpace(m.GetUserName())
	display := name
	if display == "" {
		display = m.GetUserUsername()
	}
	return unifiedResultItem{
		Source:         "global",
		UserID:         m.GetUserId(),
		DisplayName:    display,
		Name:           name,
		Username:       m.GetUserUsername(),
		Email:          m.GetEmail(),
		PhoneNumber:    m.GetPhoneNumber(),
		ProfilePicture: m.GetProfileImage(),
		IsLazervault:   true,
		Type:           "internal",
	}
}

func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	if v, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
		return v
	}
	return def
}

// digitsOnly strips every non-digit rune (for phone/account substring match).
func digitsOnly(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteByte(byte(r))
		}
	}
	return b.String()
}
