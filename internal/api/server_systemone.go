package api

import (
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	opencodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/opencode"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

func (s *Server) systemOne(c *gin.Context) {
	writeError := func(status int, message string) {
		c.Data(status, "application/json", handlers.BuildErrorResponseBody(status, message))
	}
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 16<<20))
	if err != nil {
		writeError(clienterror.HTTPStatusFromErrorOr(err, http.StatusBadRequest), "Failed to read System One request")
		return
	}
	model := systemOneModel(body)
	if !strings.HasPrefix(model, "jev-") {
		writeError(http.StatusBadRequest, "System One requires a single Jev model ID starting with jev-")
		return
	}
	cfg := s.getConfig()
	if auth.NamedCompatModelExcluded(model, cfg.OAuthExcludedModels[opencodeauth.Provider]) {
		writeError(http.StatusNotFound, "Model "+model+" is not available")
		return
	}
	manager := s.handlers.AuthManager
	if manager == nil {
		writeError(http.StatusServiceUnavailable, "No OpenCode Go account available; sign in with --opencode-login")
		return
	}
	ctx, cancel := s.handlers.GetContextWithCancel(nil, c, c.Request.Context())
	defer cancel()
	// Select by provider rather than catalog membership so new Jev IDs can work
	// before discovery sees them. Decision requests don't use a chat session.
	ctx = util.WithSessionID(ctx, "")
	selection := coreexecutor.Options{Headers: c.Request.Header}
	account, err := manager.SelectAuthByKind(ctx, opencodeauth.Provider, "", auth.AuthKindOAuth, selection)
	if err != nil || !opencodeauth.IsConsoleAuth(account) {
		writeError(http.StatusServiceUnavailable, "No OpenCode Go account available; sign in with --opencode-login")
		return
	}
	if auth.NamedCompatModelExcluded(model, auth.NamedCompatExcludedModels(cfg, account)) {
		writeError(http.StatusNotFound, "Model "+model+" is not available")
		return
	}
	logging.SetGinCPATraceID(c, account.EnsureIndex())

	status, headers, answer, err := s.forwardSystemOne(ctx, account, model, body)
	if status == http.StatusUnauthorized && err == nil {
		failure := &auth.Error{HTTPStatus: status, Message: string(answer)}
		if refreshed, ok := manager.RefreshAuthAfterUnauthorized(ctx, account, failure); ok {
			status, headers, answer, err = s.forwardSystemOne(ctx, refreshed, model, body)
		}
	}
	if err != nil {
		writeError(clienterror.HTTPStatusFromErrorOr(err, http.StatusBadGateway), "OpenCode Go System One request failed")
		return
	}
	for _, value := range headers.Values("Retry-After") {
		c.Writer.Header().Add("Retry-After", value)
	}
	c.Data(status, headers.Get("Content-Type"), answer)
}

// Validate the routing field without rewriting the body. Reject duplicate
// model keys so the proxy and upstream cannot select different models.
func systemOneModel(body []byte) string {
	if !ojson.ValidBytes(body) {
		return ""
	}
	var model string
	ojson.ParseBytes(body).ForEach(func(key, value ojson.Result) bool {
		if key.String() != "model" {
			return true
		}
		if model != "" || value.Type != ojson.String || value.String() == "" {
			model = ""
			return false
		}
		model = value.String()
		return true
	})
	return model
}

func (s *Server) forwardSystemOne(ctx context.Context, account *auth.Auth, model string, body []byte) (status int, headers http.Header, answer []byte, err error) {
	manager := s.handlers.AuthManager
	cfg := s.getConfig()
	reporter := helps.NewUsageReporter(ctx, opencodeauth.Provider, model, account)
	defer reporter.TrackFailure(ctx, &err)
	req, err := manager.NewHttpRequest(ctx, account, http.MethodPost, opencodeauth.SystemOneURL, body, http.Header{"Content-Type": {"application/json"}})
	if err != nil {
		return 0, nil, nil, err
	}
	authType, authValue := account.AccountInfo()
	helps.RecordAPIRequest(ctx, cfg, helps.UpstreamRequestLog{
		URL: req.URL.String(), Method: req.Method, Headers: req.Header.Clone(), Body: body,
		Provider: opencodeauth.Provider, AuthID: account.ID, AuthLabel: account.Label, AuthType: authType, AuthValue: authValue,
	})
	resp, err := manager.HttpRequest(ctx, account, req)
	if err != nil {
		helps.RecordAPIResponseError(ctx, cfg, err)
		return 0, nil, nil, err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.WithError(errClose).Debug("System One: close response body")
		}
	}()
	helps.RecordAPIResponseMetadata(ctx, cfg, resp.StatusCode, resp.Header)
	answer, err = io.ReadAll(resp.Body)
	helps.AppendAPIResponseChunk(ctx, cfg, answer)
	if err != nil {
		helps.RecordAPIResponseError(ctx, cfg, err)
		return 0, nil, nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		reporter.ObserveResponseModel(answer)
		reporter.Publish(ctx, helps.ParseOpenAIUsage(answer))
	} else {
		reporter.PublishFailure(ctx, &auth.Error{HTTPStatus: resp.StatusCode, Message: string(answer)})
	}
	return resp.StatusCode, resp.Header, answer, nil
}
