package opendesign

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/berry-shake/cpa-provider-core/credential"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const testSessionCookie = "__Secure-better-auth.session_token=test-session-token-value"

// fakeConsole is the account API as the browser console session sees it: the
// cookie replaces the bearer key, the session endpoint names the user, and
// the workspace endpoints pick the workspace themselves.
type fakeConsole struct {
	mu       sync.Mutex
	requests []consoleRequest
	// reject makes every workspace endpoint answer 401 like an expired cookie.
	reject bool
	// nullSession makes the session endpoint answer null (unknown cookie).
	nullSession bool
}

type consoleRequest struct {
	method, path, cookie, auth, workspace string
}

func (c *fakeConsole) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		c.mu.Lock()
		c.requests = append(c.requests, consoleRequest{
			method: r.Method, path: r.URL.Path,
			cookie: r.Header.Get("Cookie"), auth: r.Header.Get("Authorization"), workspace: r.Header.Get("X-Vela-Workspace-Id"),
		})
		reject, nullSession := c.reject, c.nullSession
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Cookie") != testSessionCookie {
			if r.URL.Path == "/api/auth/get-session" {
				_, _ = io.WriteString(w, `null`)
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"unauthenticated"}`)
			return
		}
		if r.URL.Path == "/api/auth/get-session" {
			if nullSession {
				_, _ = io.WriteString(w, `null`)
				return
			}
			_, _ = io.WriteString(w, `{"session":{"expiresAt":"2027-01-01T00:00:00Z","token":"tok"},"user":{"id":"user-9","email":"me@example.com","name":"Me"}}`)
			return
		}
		if reject {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"unauthenticated"}`)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/workspaces":
			_, _ = io.WriteString(w, `{"items":[{"workspaceId":"ws-me","workspaceName":"Personal","workspaceType":"personal","workspaceMemberId":"m2","role":"owner","memberStatus":"active","lifecycleState":"active","isDefault":true}]}`)
		case "GET /api/v1/workspaces/ws-me/billing/funding-check":
			_, _ = io.WriteString(w, `{"schemaVersion":1,"workspaceId":"ws-me","workspaceMemberId":"m2","generatedAt":"2026-01-02T03:04:05Z","balanceUsd":"0.50","codingPlan":{"workspaceId":"ws-me","generatedAt":"2026-01-02T03:04:05Z","eligible":true,"tier":"go","windows":[{"policyId":"p5","durationSeconds":18000,"resetMode":"anchored_recurring","usedCredits":"1000","limitCredits":"50000","remainingCredits":"49000","resetsAt":"2026-01-02T08:00:00Z"},{"policyId":"p7","durationSeconds":604800,"resetMode":"anchored_recurring","usedCredits":"1","limitCredits":"150000","remainingCredits":"149999"}]},"funding":"coding_plan","fundingCheck":"available","taskCheck":"ready","apiWalletEnabled":true}`)
		case "GET /api/v1/workspaces/ws-me/billing/snapshot":
			_, _ = io.WriteString(w, `{"schemaVersion":1,"workspaceId":"ws-me","workspaceMemberId":"m2","apiWallet":{"enabled":true,"balanceUsd":"0.0000","keyFundingStatus":"available"},"plan":{"tier":"go","interval":"month","currentPeriodStart":"2025-12-13T16:06:05Z","currentPeriodEnd":"2026-01-13T16:06:05Z","cancelAtPeriodEnd":false,"status":"active"},"designPlanWindows":[]}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func consoleRequests(c *fakeConsole) []consoleRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]consoleRequest(nil), c.requests...)
}

// cookieService is a test service whose card idx-1 stores sessionCookie.
func cookieService(t *testing.T, console *fakeConsole, sessionCookie string) (*testService, *fakeHost) {
	t.Helper()
	srv := httptest.NewServer(console.handler(t))
	t.Cleanup(srv.Close)
	host := &fakeHost{
		files: map[string]map[string]any{"idx-1": {
			"type": ProviderID, "api_key": "sk-amr-test", "proxy_url": "direct",
			"account_session_cookie": sessionCookie, "account_session_saved_at": "2026-01-01T00:00:00Z",
		}},
		names: map[string]string{"idx-1": "opendesign-test.json"},
	}
	svc := newTestService(t, host)
	t.Cleanup(svc.Close)
	svc.velaAPIURL = srv.URL
	return svc, host
}

func TestValidSessionCookie(t *testing.T) {
	for value, want := range map[string]bool{
		"__Secure-better-auth.session_token=abc.def": true,
		"abc.def-ghi_jkl012345":                      true,
		"token with spaces":                          false,
		"a=b; c=d":                                   false,
		"a=b\r\nX-Injected: 1":                       false,
		"short":                                      false,
		"":                                           false,
	} {
		if got := ValidSessionCookie(value); got != want {
			t.Errorf("ValidSessionCookie(%q) = %v, want %v", value, got, want)
		}
	}
	if got := MaskSessionCookie("__Secure-better-auth.session_token=abcdefgh1234"); got != "__Secure-better-auth.session_token=…1234" {
		t.Errorf("mask = %q", got)
	}
	if got := MaskSessionCookie("abcdefgh1234"); got != "…1234" {
		t.Errorf("mask bare = %q", got)
	}
}

func TestConcurrencyLimitForTier(t *testing.T) {
	for tier, want := range map[string]int{"go": 10, "Go": 10, "plus": 20, "pro": 30, "max": 50, "": 0, "free": 0} {
		if got := ConcurrencyLimitForTier(tier); got != want {
			t.Errorf("ConcurrencyLimitForTier(%q) = %d, want %d", tier, got, want)
		}
	}
}

// A session cookie on the card reads the plan windows, task check and API
// wallet with the cookie (no bearer key), and the cookie never reaches the
// page.
func TestSessionCookieReadsPlanLimits(t *testing.T) {
	console := &fakeConsole{}
	svc, _ := cookieService(t, console, testSessionCookie)

	quota := svc.credentialQuota("idx-1", true)
	if quota.StatusCode != http.StatusOK {
		t.Fatalf("quota = %d %s", quota.StatusCode, quota.Body)
	}
	var usage usageView
	_ = json.Unmarshal(quota.Body, &usage)
	a := usage.Account
	if a == nil || a.Error != "" || a.Expired {
		t.Fatalf("account = %s", quota.Body)
	}
	if !a.Session || a.Tier != "go" || a.Email != "me@example.com" || a.WorkspaceName != "Personal" {
		t.Fatalf("account = %+v", a)
	}
	if a.TaskCheck != "ready" || a.ConcurrencyLimit != 10 {
		t.Fatalf("task check = %q limit = %d", a.TaskCheck, a.ConcurrencyLimit)
	}
	if a.APIWallet == nil || a.APIWallet.Status != "available" || a.APIWallet.BalanceUSD != "0.0000" {
		t.Fatalf("api wallet = %+v", a.APIWallet)
	}
	if len(a.Windows) != 2 || a.Windows[0].Kind != "5h" || a.Windows[0].Remaining != 49000 || a.Windows[1].Kind != "7d" {
		t.Fatalf("windows = %+v", a.Windows)
	}
	if strings.Contains(string(quota.Body), "test-session-token-value") {
		t.Fatal("the session cookie must not reach the page")
	}

	// Every account call carried the cookie and no bearer key; the billing
	// calls name the workspace picked for the session.
	for _, r := range consoleRequests(console) {
		wantWorkspace := ""
		if strings.Contains(r.path, "/billing/") {
			wantWorkspace = "ws-me"
		}
		if r.cookie != testSessionCookie || r.auth != "" || r.workspace != wantWorkspace {
			t.Fatalf("request %s %s: cookie=%q auth=%q workspace=%q", r.method, r.path, r.cookie, r.auth, r.workspace)
		}
	}

	// The status view: the cookie login is flagged unsafe and only the masked
	// cookie shows.
	status := svc.status()
	if strings.Contains(string(status), "test-session-token-value") {
		t.Fatalf("status leaks the cookie: %s", status)
	}
	if !strings.Contains(string(status), `"unsafe":true`) || !strings.Contains(string(status), `"session_cookie_masked":"__Secure-better-auth.session_token=…alue"`) {
		t.Fatalf("status = %s", status)
	}

	// CPA's quota panel sees the concurrency limit and the API wallet.
	raw := svc.Call(pluginabi.MethodQuotaFetch, []byte(`{"auth_index":"idx-1","provider":"opendesign"}`))
	var env pluginabi.Envelope
	_ = json.Unmarshal(raw, &env)
	if !env.OK {
		t.Fatalf("quota fetch = %s", raw)
	}
	var fetched pluginapi.QuotaFetchResponse
	_ = json.Unmarshal(env.Result, &fetched)
	metrics := map[string]float64{}
	for _, m := range fetched.Summary {
		metrics[m.Key] = m.Value
	}
	if metrics["concurrency_limit"] != 10 || metrics["balance"] != 0.5 || metrics["api_wallet"] != 0 {
		t.Fatalf("summary = %s", env.Result)
	}
	if fetched.Subscription == nil || fetched.Subscription.TierID != "go" {
		t.Fatalf("subscription = %s", env.Result)
	}
}

// The console answering null on the session endpoint (unknown cookie)
// reports the cookie as expired.
func TestSessionCookieRejectedIsExpired(t *testing.T) {
	console := &fakeConsole{nullSession: true}
	svc, _ := cookieService(t, console, testSessionCookie)
	var usage usageView
	_ = json.Unmarshal(svc.credentialQuota("idx-1", true).Body, &usage)
	if usage.Account == nil || !usage.Account.Expired || usage.Account.Error == "" {
		t.Fatalf("account = %+v", usage.Account)
	}
	if !strings.Contains(usage.Account.Error, "rejected the session cookie") {
		t.Fatalf("error = %q", usage.Account.Error)
	}

	var env pluginabi.Envelope
	_ = json.Unmarshal(svc.Call(pluginabi.MethodQuotaFetch, []byte(`{"auth_index":"idx-1","provider":"opendesign"}`)), &env)
	if env.OK || env.Error == nil || env.Error.Code != "session_cookie_expired" || env.Error.HTTPStatus != http.StatusUnauthorized {
		t.Fatalf("quota fetch error = %+v", env.Error)
	}
}

// A cookie the console rejects with 401 on the billing paths is expired too.
func TestSessionCookieUnauthorizedIsExpired(t *testing.T) {
	// The session endpoint answers the user, then the billing paths 401: the
	// console fake rejects everything when reject is set, session included,
	// which shows up as an Unauthorized control-key style error.
	console := &fakeConsole{reject: true}
	svc, _ := cookieService(t, console, testSessionCookie)
	var usage usageView
	_ = json.Unmarshal(svc.credentialQuota("idx-1", true).Body, &usage)
	if usage.Account == nil || !usage.Account.Expired {
		t.Fatalf("account = %+v", usage.Account)
	}
}

// The credential routes: session_cookie is stored as given, masked on view,
// validated, refused beside an account sign-in and removed with "".
func TestSessionCookieCredentialInput(t *testing.T) {
	a := New()
	decoded, errDecode := a.DecodeCredentialInput([]byte(`{"api_key":"sk-amr-x","session_cookie":"` + testSessionCookie + `"}`))
	if errDecode != nil {
		t.Fatal(errDecode)
	}
	fields := map[string]any{"type": ProviderID, "api_key": "sk-amr-x"}
	if perr := a.ApplyCredentialInput(fields, decoded); perr != nil {
		t.Fatalf("apply = %+v", perr)
	}
	if fields[KeySessionCookie] != testSessionCookie {
		t.Fatalf("fields = %v", fields)
	}

	cred := credential.FromMap(fields)
	members := a.CredentialView(cred)
	found := ""
	for _, m := range members {
		if m.Name == "session_cookie_masked" {
			found, _ = m.Value.(string)
		}
		if m.Name == "account" {
			link, ok := m.Value.(*accountLink)
			if !ok || !link.Unsafe || link.Email != "" {
				t.Fatalf("account link for a cookie-only login = %#v", m.Value)
			}
		}
	}
	if found == "" || strings.Contains(found, "test-session-token-value") {
		t.Fatalf("masked member = %q", found)
	}

	// Invalid values are refused.
	for _, bad := range []string{"has space", "a=b; c=d", "short"} {
		body, _ := json.Marshal(map[string]any{"session_cookie": bad})
		decoded, _ := a.DecodeCredentialInput(body)
		if perr := a.ApplyCredentialInput(map[string]any{}, decoded); perr == nil || perr.Code != "invalid_session_cookie" {
			t.Errorf("session_cookie %q accepted: %+v", bad, perr)
		}
	}

	// Beside an account sign-in the cookie is refused.
	signedInFields := map[string]any{KeyAccountControlKey: "ck", KeySessionCookie: testSessionCookie}
	if perr := a.ApplyCredentialInput(signedInFields, decoded); perr == nil || perr.Code != "account_signed_in" {
		t.Fatalf("beside sign-in: %+v", perr)
	}

	// "" removes the cookie login.
	clearBody, _ := json.Marshal(map[string]any{"session_cookie": ""})
	decodedClear, _ := a.DecodeCredentialInput(clearBody)
	if perr := a.ApplyCredentialInput(fields, decodedClear); perr != nil {
		t.Fatalf("clear = %+v", perr)
	}
	if _, still := fields[KeySessionCookie]; still {
		t.Fatalf("fields after clear = %v", fields)
	}
	// Absent leaves it as it is.
	decodedNone, _ := a.DecodeCredentialInput([]byte(`{"label":"x"}`))
	fields[KeySessionCookie] = testSessionCookie
	if perr := a.ApplyCredentialInput(fields, decodedNone); perr != nil || fields[KeySessionCookie] != testSessionCookie {
		t.Fatalf("absent changed fields: %v %+v", fields, perr)
	}
}

// Signing a cookie login out removes the cookie from the auth file and
// reports a session, not a revocation.
func TestLogoutRemovesSessionCookie(t *testing.T) {
	svc, host := cookieService(t, &fakeConsole{}, testSessionCookie)
	resp := svc.logoutAccount("idx-1")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(resp.Body), `"session":true`) || !strings.Contains(string(resp.Body), `"revoked":false`) {
		t.Fatalf("logout = %d %s", resp.StatusCode, resp.Body)
	}
	fields := host.fields("idx-1")
	if _, still := fields[KeySessionCookie]; still || fields["api_key"] != "sk-amr-test" {
		t.Fatalf("fields after logout = %v", fields)
	}
}

// A credential with neither a sign-in nor a cookie still reports the plain
// not-signed-in conflict on logout.
func TestLogoutWithoutLoginConflicts(t *testing.T) {
	host := &fakeHost{
		files: map[string]map[string]any{"idx-1": {"type": ProviderID, "api_key": "sk-amr-test"}},
		names: map[string]string{"idx-1": "opendesign-test.json"},
	}
	svc := newTestService(t, host)
	defer svc.Close()
	if resp := svc.logoutAccount("idx-1"); resp.StatusCode != http.StatusConflict || !strings.Contains(string(resp.Body), "not_signed_in") {
		t.Fatalf("logout = %d %s", resp.StatusCode, resp.Body)
	}
}
