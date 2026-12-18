package opendesign

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode"

	"github.com/berry-shake/cpa-opendesign-plugin/internal/vela"
	"github.com/berry-shake/cpa-provider-core/credential"
	"github.com/berry-shake/cpa-provider-core/jsonfield"
	"github.com/berry-shake/cpa-provider-core/provider"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// UNSAFE, opt-in: reading the plan limits with a browser session cookie.
//
// OpenDesign API keys report no allowance, and the account sign-in's control
// key does not return the task check; only the console API, called with the
// browser's signed-in session cookie, returns the plan's 5-hour and 7-day
// windows, the API wallet state and the task check (whether the workspace's
// concurrency slots are free). A session cookie is a full console login,
// more privileged than the API key (it can read billing and change the
// account), so the plugin never reaches into a browser for one: the user
// copies it into a credential on purpose, by hand in the key editor or with
// scripts/session-cookie.mjs, and the plugin only uses a cookie that is
// there. The cookie lives in the CPA auth file next to the API key, is sent
// only to the OpenDesign account API through the key's egress, and never
// reaches a management page.

const (
	// KeySessionCookie holds the console auth cookie as name=value (or a
	// bare token, sent under vela.SessionCookieName).
	KeySessionCookie = "account_session_cookie"
	// KeySessionEmail is the console user the cookie signed in as, for the
	// card before the first live read.
	KeySessionEmail = "account_session_email"
	// KeySessionWorkspace is the name of the workspace whose plan is shown.
	KeySessionWorkspace = "account_session_workspace_name"
	// KeySessionSavedAt is when the cookie was put in the auth file.
	KeySessionSavedAt = "account_session_saved_at"
)

// SessionKeys are the auth file fields of a session-cookie login; removing
// the session deletes them all.
var SessionKeys = []string{KeySessionCookie, KeySessionEmail, KeySessionWorkspace, KeySessionSavedAt}

// SessionCookie is the console session cookie stored on a credential, "" when
// there is none. It is marked UNSAFE: it is a browser login kept on disk.
func SessionCookie(cred credential.Credential) string {
	return strings.TrimSpace(jsonfield.String(cred.Fields, KeySessionCookie))
}

// ValidSessionCookie reports whether raw can be stored as a session cookie:
// one cookie value (name=value, or a bare token of 16+ characters), visible
// ASCII without spaces, control characters, line breaks or ";".
func ValidSessionCookie(raw string) bool {
	value := strings.TrimSpace(raw)
	if value == "" || len(value) > 8192 || strings.ContainsAny(value, ";") {
		return false
	}
	for _, r := range value {
		if r < 0x21 || r > 0x7e || unicode.IsSpace(r) {
			return false
		}
	}
	return strings.Contains(value, "=") || len(value) >= 16
}

// MaskSessionCookie hides a stored cookie's value: the cookie name and the
// last four characters of its value, never the whole value.
func MaskSessionCookie(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return ""
	}
	name, secret, named := strings.Cut(value, "=")
	if !named {
		secret = value
	}
	if len(secret) <= 4 {
		return "…"
	}
	if named {
		return name + "=…" + secret[len(secret)-4:]
	}
	return "…" + secret[len(secret)-4:]
}

// sessionLogin is the session cookie login stored on a credential.
type sessionLogin struct {
	Cookie        string
	Email         string
	WorkspaceName string
	SavedAt       string
}

func sessionLoginOf(cred credential.Credential) sessionLogin {
	return sessionLogin{
		Cookie:        SessionCookie(cred),
		Email:         jsonfield.String(cred.Fields, KeySessionEmail),
		WorkspaceName: jsonfield.String(cred.Fields, KeySessionWorkspace),
		SavedAt:       jsonfield.String(cred.Fields, KeySessionSavedAt),
	}
}

// credentialInput is the session cookie part of a credential body.
type credentialInput struct {
	// SessionCookie sets the cookie; "" removes the session and nil leaves it
	// as it is. The field is UNSAFE: it puts a browser console login in the
	// auth file.
	SessionCookie *string `json:"session_cookie"`
}

// DecodeCredentialInput reads session_cookie from a credential body.
func (a *Adapter) DecodeCredentialInput(body []byte) (any, error) {
	var input credentialInput
	if errUnmarshal := json.Unmarshal(body, &input); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	return input, nil
}

// ApplyCredentialInput validates and stores (or removes) the session cookie.
// Setting the field is the user's explicit opt-in to the unsafe browser-login
// login; nothing in the plugin extracts a cookie from a browser.
func (a *Adapter) ApplyCredentialInput(fields map[string]any, decoded any) *provider.InputError {
	input, _ := decoded.(credentialInput)
	if input.SessionCookie == nil {
		return nil
	}
	cookie := strings.TrimSpace(*input.SessionCookie)
	if cookie == "" {
		for _, key := range SessionKeys {
			delete(fields, key)
		}
		return nil
	}
	if !ValidSessionCookie(cookie) {
		return &provider.InputError{Code: "invalid_session_cookie", Message: "session_cookie must be one cookie value (name=value or the token), visible ASCII without spaces, ';' or line breaks"}
	}
	if AccountFromMap(fields).LoggedIn() {
		return &provider.InputError{Code: "account_signed_in", Message: "the OpenDesign account sign-in is in use on this key; sign it out first (the session cookie replaces it)"}
	}
	for _, key := range SessionKeys {
		delete(fields, key)
	}
	fields[KeySessionCookie] = cookie
	if savedAt := a.stampNow(); savedAt != "" {
		fields[KeySessionSavedAt] = savedAt
	}
	return nil
}

// stampNow is the service clock as RFC3339, "" before the host is attached.
func (a *Adapter) stampNow() string {
	if a.host == nil {
		return ""
	}
	return a.now().UTC().Format("2006-01-02T15:04:05Z07:00")
}

// sessionAccountLink is the card's account line for a session-cookie login:
// an account link marked Unsafe so the page names the cookie login.
func sessionAccountLinkOf(cred credential.Credential) *accountLink {
	session := sessionLoginOf(cred)
	if session.Cookie == "" || AccountFromMap(cred.Fields).LoggedIn() {
		return nil
	}
	return &accountLink{
		Email:         session.Email,
		WorkspaceName: session.WorkspaceName,
		LoggedInAt:    session.SavedAt,
		Unsafe:        true,
	}
}

// readSessionAccount reads the plan windows, API wallet and task check of a
// credential whose limits come from a browser session cookie. The cookie is
// a console login: the account API takes it in place of a control key; a
// rejected or expired cookie is reported the same way as an expired sign-in
// (Expired).
func (a *Adapter) readSessionAccount(ctx context.Context, client vela.Client, session sessionLogin, view *accountUsageView) {
	fail := func(err error) {
		view.Error = err.Error()
		view.Expired = vela.Unauthorized(err) || errors.Is(err, vela.ErrSessionRejected)
	}
	view.Session = true
	view.Email = session.Email
	view.WorkspaceName = session.WorkspaceName

	// The session endpoint names the user and rejects an unknown cookie with
	// null (200) instead of 401.
	if live, errSession := client.ReadSession(ctx); errSession != nil {
		if errors.Is(errSession, vela.ErrSessionRejected) {
			fail(vela.ErrSessionRejected)
			return
		}
		// A network error or a Cloudflare block is reported by the billing
		// reads below; the email stays what the auth file knows.
	} else if live.User != nil && strings.TrimSpace(live.User.Email) != "" {
		view.Email = strings.TrimSpace(live.User.Email)
	}

	items, errList := client.Workspaces(ctx, "")
	if errList != nil {
		fail(fmt.Errorf("list workspaces: %w", errList))
		return
	}
	picked, ok := vela.PickWorkspace(items)
	if !ok {
		view.Error = "the OpenDesign account has no active workspace"
		return
	}
	if view.WorkspaceName == "" {
		view.WorkspaceName = strings.TrimSpace(picked.WorkspaceName)
	}

	funding, errFunding := client.FundingCheck(ctx, "", picked.WorkspaceID)
	if errFunding != nil {
		fail(fmt.Errorf("read plan windows: %w", errFunding))
		return
	}
	applyFunding(view, funding)

	// The snapshot adds when the subscription renews and the API wallet
	// state; the windows stand without it, so a failure here is not reported.
	snapshot, errSnapshot := client.Snapshot(ctx, "", picked.WorkspaceID)
	if errSnapshot == nil {
		applySnapshot(view, snapshot)
	}
}

// applyFunding fills the plan windows, balance, task check and concurrency
// limit from a funding-check answer.
func applyFunding(view *accountUsageView, funding vela.FundingCheck) {
	view.Eligible = funding.CodingPlan.Eligible
	view.Funding = funding.Funding
	view.BalanceUSD = funding.BalanceUSD
	if funding.CodingPlan.Tier != nil {
		view.Tier = *funding.CodingPlan.Tier
	}
	view.TaskCheck = strings.TrimSpace(funding.TaskCheck)
	view.Windows = view.Windows[:0]
	for _, w := range funding.CodingPlan.Windows {
		view.Windows = append(view.Windows, planWindowViewOf(w))
	}
	view.ConcurrencyLimit = ConcurrencyLimitForTier(view.Tier)
}

// applySnapshot fills the subscription and API wallet state from a billing
// snapshot answer.
func applySnapshot(view *accountUsageView, snapshot vela.Snapshot) {
	if wallet := snapshot.APIWallet; wallet != nil {
		view.APIWallet = &apiWalletView{
			BalanceUSD: strings.TrimSpace(wallet.BalanceUSD),
			Status:     strings.TrimSpace(wallet.KeyFundingStatus),
			Reason:     strings.TrimSpace(wallet.KeyFundingReason),
		}
	}
	if snapshot.Plan == nil {
		return
	}
	view.SubscriptionStatus = strings.TrimSpace(snapshot.Plan.Status)
	view.Interval = strings.TrimSpace(snapshot.Plan.Interval)
	view.PeriodEnd = strings.TrimSpace(snapshot.Plan.CurrentPeriodEnd)
	view.CancelAtPeriodEnd = snapshot.Plan.CancelAtPeriodEnd
	if view.Tier == "" {
		view.Tier = strings.TrimSpace(snapshot.Plan.Tier)
		view.ConcurrencyLimit = ConcurrencyLimitForTier(view.Tier)
	}
}

// ConcurrencyLimitForTier is the plan's limit of running requests (tasks)
// per workspace, as the OpenDesign billing guide publishes it (Go 10, Go
// Plus 20, Go Pro 30, Go Max 50). 0 for an unknown tier.
func ConcurrencyLimitForTier(tier string) int {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "go":
		return 10
	case "plus":
		return 20
	case "pro":
		return 30
	case "max":
		return 50
	}
	return 0
}

// apiWalletView is the API wallet state of a billing snapshot: what
// OpenDesign API keys spend. Status is "available" when API calls are
// funded; Reason why not when not ("first_recharge_required").
type apiWalletView struct {
	BalanceUSD string `json:"balance_usd,omitempty"`
	Status     string `json:"status,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// logoutSession removes a session cookie login from a credential's auth
// file; there is no key to revoke on the account API for a browser cookie.
func (a *Adapter) logoutSession(authIndex, name string, fields map[string]any) pluginapi.ManagementResponse {
	cookie := jsonfield.String(fields, KeySessionCookie)
	for _, key := range SessionKeys {
		delete(fields, key)
	}
	if errSave := a.host.SaveAuthFile(name, fields); errSave != nil {
		return jsonResponse(http.StatusBadGateway, errorBody{Error: "save_failed", Message: errSave.Error()})
	}
	a.accounts.forget(authIndex)
	a.logf("info", "opendesign: session cookie removed", map[string]any{"auth_index": authIndex, "cookie": MaskSessionCookie(cookie)})
	return jsonResponse(http.StatusOK, logoutResult{OK: true, Session: true})
}
