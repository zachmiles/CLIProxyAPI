package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	opencodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/opencode"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
)

type systemOneTestTransport func(*http.Request) (*http.Response, error)

func (f systemOneTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSystemOne(t *testing.T) {
	const jev = `{
  "model" : "jev-future", "state":"The build is blocked.",
  "questions":{"urgent":{"type":"noul","instructions":"Does this need urgent attention?"}}
}`
	const answer = "{\"answers\":{\"urgent\":true}}\n"
	const failure = " {\"type\":\"error\",\"error\":{\"message\":\"Go rejected the request\"}}\n"
	for _, tc := range []struct {
		name, payload, excluded string
		console, refresh        bool
		upstream, want, calls   int
		wantBody                string
	}{
		{name: "forwards unregistered Jev version unchanged", payload: jev, console: true, upstream: 200, want: 200, calls: 1, wantBody: answer},
		{name: "refreshes Console auth and retries once", payload: jev, console: true, refresh: true, upstream: 401, want: 200, calls: 2, wantBody: answer},
		{name: "preserves 401 when refresh fails", payload: jev, console: true, upstream: 401, want: 401, calls: 1, wantBody: failure},
		{name: "preserves 403", payload: jev, console: true, upstream: 403, want: 403, calls: 1, wantBody: failure},
		{name: "preserves 429", payload: jev, console: true, upstream: 429, want: 429, calls: 1, wantBody: failure},
		{name: "rejects other decision models", payload: `{"model":"gemini-decision-1"}`, console: true, want: 400, wantBody: "Jev"},
		{name: "rejects ambiguous model", payload: `{"model":"jev-1.14","mo\u0064el":"gemini-decision-1"}`, console: true, want: 400, wantBody: "model"},
		{name: "rejects excluded Jev", payload: jev, excluded: " JEV-* ", console: true, want: 404, wantBody: "not available"},
		{name: "requires Console sign-in, not a configured API key", payload: jev, want: 503, wantBody: "--opencode-login"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var refreshCalls atomic.Int32
			console := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				refreshCalls.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != "/auth/device/token" || r.FormValue("refresh_token") != "old-refresh" {
					t.Errorf("unexpected Console refresh: %s %s", r.Method, r.URL.Path)
				}
				if !tc.refresh {
					http.Error(w, `{"error":"invalid_grant"}`, http.StatusUnauthorized)
					return
				}
				// A refresh that omits the workspace must retain the original one.
				_, _ = io.WriteString(w, `{"access_token":"fresh-access","refresh_token":"fresh-refresh"}`)
			}))
			t.Cleanup(console.Close)
			originalConsoleURL := opencodeauth.ConsoleURL
			opencodeauth.ConsoleURL = console.URL
			t.Cleanup(func() { opencodeauth.ConsoleURL = originalConsoleURL })

			cfg := &config.Config{}
			if tc.excluded != "" {
				cfg.OAuthExcludedModels = map[string][]string{"opencode-go": {tc.excluded}}
			}
			server := newTestServerWithConfig(t, cfg)
			manager := server.handlers.AuthManager
			manager.SetConfig(cfg)
			manager.RegisterExecutor(executor.NewOpenAICompatExecutor(opencodeauth.Provider, cfg))
			req := httptest.NewRequest(http.MethodPost, "/systemone/v1/systemone", strings.NewReader(tc.payload))
			req.Header.Set("Authorization", "Bearer client-placeholder")
			req.Header.Set("X-Opencode-Org-Id", "untrusted-client-org")
			if tc.console {
				account := &auth.Auth{
					ID: "go-console", Provider: opencodeauth.Provider,
					Metadata: opencodeauth.ApplyTokens(nil, &opencodeauth.Tokens{
						AccessToken: "old-access", RefreshToken: "old-refresh", OrgID: "fixture-org",
					}, time.Now()),
				}
				auth.ApplyCustomHeadersFromMetadata(account)
				if _, err := manager.Register(req.Context(), account); err != nil {
					t.Fatal(err)
				}
			} else if _, err := manager.Register(req.Context(), &auth.Auth{
				ID: "go-key", Provider: opencodeauth.Provider, Attributes: map[string]string{auth.AttributeAPIKey: "not-a-console-sign-in"},
			}); err != nil {
				t.Fatal(err)
			}

			var calls int
			req = req.WithContext(httptransport.WithDecorator(req.Context(), func(http.RoundTripper) http.RoundTripper {
				return systemOneTestTransport(func(upstream *http.Request) (*http.Response, error) {
					calls++
					if got := upstream.URL.String(); got != "https://opencode.ai/inference/go/systemone/v1/systemone" || upstream.Method != http.MethodPost {
						t.Errorf("upstream request = %s %s", upstream.Method, got)
					}
					token := "Bearer old-access"
					if calls == 2 {
						token = "Bearer fresh-access"
					}
					for name, want := range map[string]string{
						"Authorization": token, "X-Opencode-Org-Id": "fixture-org",
						"Content-Type": "application/json", "X-Opencode-Session": "",
					} {
						if got := upstream.Header.Get(name); got != want {
							t.Errorf("upstream %s = %q; want %q", name, got, want)
						}
					}
					body, err := io.ReadAll(upstream.Body)
					if err != nil || string(body) != tc.payload {
						t.Errorf("upstream body = %q, read error %v; want %q", body, err, tc.payload)
					}
					_ = upstream.Body.Close()
					status, responseBody := tc.upstream, failure
					if status == http.StatusOK || calls == 2 && tc.refresh {
						status, responseBody = http.StatusOK, answer
					}
					response := &http.Response{
						StatusCode: status,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(responseBody)),
					}
					if status == http.StatusTooManyRequests {
						response.Header.Set("Retry-After", "17")
					}
					return response, nil
				})
			}))

			w := httptest.NewRecorder()
			server.engine.ServeHTTP(w, req)
			gotBody := w.Body.String()
			if w.Code != tc.want || tc.calls > 0 && gotBody != tc.wantBody || tc.calls == 0 && !strings.Contains(gotBody, tc.wantBody) {
				t.Errorf("response = %d %q; want %d %q", w.Code, gotBody, tc.want, tc.wantBody)
			}
			if calls != tc.calls {
				t.Errorf("upstream calls = %d; want %d", calls, tc.calls)
			}
			var wantRefresh int32
			if tc.upstream == http.StatusUnauthorized {
				wantRefresh = 1
			}
			if got := refreshCalls.Load(); got != wantRefresh {
				t.Errorf("Console refresh calls = %d; want %d", got, wantRefresh)
			}
			if tc.want == http.StatusTooManyRequests && w.Header().Get("Retry-After") != "17" {
				t.Errorf("missing upstream Retry-After: %v", w.Header())
			}
		})
	}
}
