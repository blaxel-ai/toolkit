package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	blaxel "github.com/blaxel-ai/sdk-go"
	"github.com/blaxel-ai/sdk-go/option"
	"github.com/blaxel-ai/toolkit/cli/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createSandboxAgainst creates a sandbox against a stub API with the CLI's
// client middleware and returns the number of requests made and the error.
func createSandboxAgainst(t *testing.T, maxRetries int, handler http.HandlerFunc) (int32, error) {
	t.Helper()
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		handler(w, r)
	}))
	t.Cleanup(server.Close)

	client := blaxel.NewClient(
		option.WithBaseURL(server.URL),
		option.WithAPIKey("test"),
		option.WithMaxRetries(maxRetries),
		option.WithMiddleware(core.RespectRetrySignals),
	)
	_, err := client.Sandboxes.New(context.Background(), blaxel.SandboxNewParams{
		Sandbox: blaxel.SandboxParam{Metadata: blaxel.MetadataParam{Name: "sbx"}},
	})
	return atomic.LoadInt32(&calls), err
}

func TestApplyRetrySignals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   string
		header string
		calls  int32
		want   []string
		avoid  string
	}{
		{"quota", `{"code":"QUOTA_EXCEEDED","message":"Out of space"}`, "", 1,
			[]string{"Out of space", "HTTP 429 QUOTA_EXCEEDED", "not retryable", "smaller request", "reduce usage"}, "retry in"},
		{"numeric status", `{"error":"Full","code":429,"error_code":"QUOTA_EXCEEDED"}`, "", 1,
			[]string{"Full", "429 QUOTA_EXCEEDED", "not retryable"}, "retry in"},
		{"job queue with legacy quota link", `{"error":"Queue admission limit reached. Upgrade your tier at https://app.blaxel.ai/account/plan-quotas","code":429}`, "", 3,
			[]string{"Queue admission", "retry in 7s"}, "not retryable"},
		{"job queue", `{"error":"Full","code":429,"error_code":"JOB_CAPACITY_EXCEEDED","retryable":true}`, "", 3,
			[]string{"429 JOB_CAPACITY_EXCEEDED", "retry in 7s"}, "not retryable"},
		{"build queue", `{"error":{"code":"BUILD_QUEUE_FULL","message":"Builds waiting"}}`, "", 3,
			[]string{"Builds waiting", "BUILD_QUEUE_FULL", "retry in 7s"}, "quota"},
		{"v1 details", `{"code":"RESOURCE_EXHAUSTED","message":"Limit","details":{"error_code":"QUOTA_EXCEEDED"}}`, "", 1,
			[]string{"QUOTA_EXCEEDED", "not retryable"}, "RESOURCE_EXHAUSTED"},
		{"nonretryable rate limit", `{"code":"WORKSPACE_RATE_LIMIT_EXCEEDED","message":"Wait","retryable":false}`, "", 1,
			[]string{"WORKSPACE_RATE_LIMIT_EXCEEDED", "not retryable"}, "retry in"},
		{"body overrides quota", `{"code":"QUOTA_EXCEEDED","message":"Busy","retryable":true}`, "", 3,
			[]string{"QUOTA_EXCEEDED", "retry in 7s"}, "not retryable"},
		{"header overrides quota and body", `{"code":"QUOTA_EXCEEDED","message":"Busy","retryable":false}`, "true", 3,
			[]string{"Busy", "QUOTA_EXCEEDED", "retry in 7s"}, "not retryable"},
		{"region rate limit", `{"error":"Too many operations are in progress in this region.","code":429,"error_code":"CLUSTER_RATE_LIMIT_EXCEEDED","retryable":true}`, "", 3,
			[]string{"in this region", "429 CLUSTER_RATE_LIMIT_EXCEEDED", "retry in 7s"}, "not retryable"},
		{"region rate limit without a body signal", `{"error":"Too many operations are in progress in this region.","code":429,"error_code":"CLUSTER_RATE_LIMIT_EXCEEDED"}`, "", 3,
			[]string{"429 CLUSTER_RATE_LIMIT_EXCEEDED", "retry in 7s"}, "not retryable"},
		{"header prevents retry", `{"code":"RATE_LIMIT_EXCEEDED","message":"Limit","retryable":true}`, "false", 1,
			[]string{"RATE_LIMIT_EXCEEDED", "not retryable"}, "retry in"},
		{"gateway refuses retry", `{"error":{"code":"RATE_LIMIT_EXCEEDED","message":"Wait","retryable":false}}`, "", 1,
			[]string{"Wait", "not retryable"}, "retry in"},
		{"unknown error", `{"code":429,"error":"Busy"}`, "", 3,
			[]string{"Busy", "HTTP 429", "retry in 7s"}, "quota"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, err := createSandboxAgainst(t, 2, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After-Ms", "1")
				w.Header().Set("Retry-After", "7")
				if tc.header != "" {
					w.Header().Set("X-Should-Retry", tc.header)
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(tc.body))
			})
			require.Error(t, err)
			assert.Equal(t, tc.calls, calls)
			msg := extractErrorMessage(err)
			for _, part := range tc.want {
				assert.Contains(t, msg, part)
			}
			assert.NotContains(t, msg, tc.avoid)
		})
	}
}

func TestApplyErrorAdvice(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		headerCode string
		want       []string
		avoid      string
	}{
		{"per-volume limit", 400, `{"error":"Too large","code":400,"error_code":"QUOTA_EXCEEDED"}`, "",
			[]string{"400 QUOTA_EXCEEDED", "not retryable", "smaller volume"}, "reduce usage"},
		{"quota action", 400, `{"error":"Too large","code":400,"error_code":"QUOTA_EXCEEDED","action":"Use a smaller volume.","docs_url":"https://docs.blaxel.ai/Security/Quotas"}`, "",
			[]string{"Too large", "400 QUOTA_EXCEEDED", "not retryable", "Use a smaller volume.", "https://docs.blaxel.ai/Security/Quotas"}, "reduce usage"},
		{"conflict", 409, `{"code":409,"error_code":"SANDBOX_ALREADY_EXISTS","message":"Already exists","action":"Use another name."}`, "",
			[]string{"409 SANDBOX_ALREADY_EXISTS", "Use another name."}, "retry in"},
		{"gateway", 403, `{"error":{"code":"REQUEST_BLOCKED","message":"Blocked","action":"Check User-Agent."}}`, "",
			[]string{"403 REQUEST_BLOCKED", "Check User-Agent."}, "quota"},
		{"edge header", 403, `<html>Request blocked</html>`, "REQUEST_BLOCKED",
			[]string{"403 REQUEST_BLOCKED", "User-Agent"}, "<html>"},
		{"unknown page", 403, `<html>Request blocked</html>`, "",
			[]string{"HTTP 403", "without a JSON"}, "REQUEST_BLOCKED"},
		{"empty response", 403, "", "", []string{"HTTP 403"}, "quota"},
		{"forbidden", 403, `{"code":"UNAUTHORIZED_WORKSPACE","message":"No write access"}`, "",
			[]string{"No write access", "403 UNAUTHORIZED_WORKSPACE"}, "firewall"},
		{"auth service unavailable", 503, `{"code":"AUTHENTICATION_UNAVAILABLE","message":"Try later"}`, "",
			[]string{"503 AUTHENTICATION_UNAVAILABLE", "retry in a few seconds"}, "bl login"},
		{"uncoded", 400, `{"code":400,"message":"bad spec"}`, "",
			[]string{"bad spec"}, "HTTP"},
		{"missing image", 404, `{"error":"Image not found","code":404,"error_code":"RESOURCE_NOT_FOUND","retryable":false}`, "",
			[]string{"Image not found", "404 RESOURCE_NOT_FOUND"}, "gateway"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := createSandboxAgainst(t, 0, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.headerCode != "" {
					w.Header().Set("X-Blaxel-Error-Code", tc.headerCode)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			require.Error(t, err)
			msg := extractErrorMessage(err)
			for _, part := range tc.want {
				assert.Contains(t, msg, part)
			}
			assert.NotContains(t, msg, tc.avoid)
		})
	}
}
