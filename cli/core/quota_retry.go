package core

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	blaxel "github.com/blaxel-ai/sdk-go"
	"github.com/blaxel-ai/sdk-go/option"
)

const maxErrorBodyPeek = 64 << 10

type errorDetails struct {
	code, message, action, docs string
	retryable                   *bool
}

// Read the flat v0 body, gateway envelope and v1 details once. A registered
// error_code is more specific than a generic code (the HTTP status on v0).
func readError(body []byte, h http.Header) errorDetails {
	var root map[string]any
	_ = json.Unmarshal(body, &root)
	nested, _ := root["error"].(map[string]any)
	details, _ := root["details"].(map[string]any)
	sources := []map[string]any{root, nested, details}
	field := func(key string) string {
		for _, src := range sources {
			if s, ok := src[key].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
	e := errorDetails{
		code:    cmp.Or(field("error_code"), h.Get("X-Blaxel-Error-Code"), field("code")),
		message: cmp.Or(field("message"), field("error")),
		action:  field("action"),
		docs:    field("docs_url"),
	}
	// Match the SDK's explicit header override before consulting the body.
	if v := h.Get("X-Should-Retry"); v == "true" || v == "false" {
		retry := v == "true"
		e.retryable = &retry
		return e
	}
	for _, src := range sources {
		if retry, ok := src["retryable"].(bool); ok {
			e.retryable = &retry
			return e
		}
	}
	if e.code == "QUOTA_EXCEEDED" {
		retry := false
		e.retryable = &retry
	}
	return e
}

// sdkRetriesStatus mirrors the statuses sdk-go retries by default.
func sdkRetriesStatus(status int) bool {
	return status == http.StatusRequestTimeout || status == http.StatusConflict ||
		status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// RespectRetrySignals lets the SDK keep its normal backoff unless the service
// explicitly refuses retries or the registered code is a hard quota. It covers
// every status the SDK retries, so the printed advice and the behavior agree.
// An unclassified error (including older queue errors) is never classified by prose.
func RespectRetrySignals(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	res, err := next(req)
	if err != nil || res == nil || !sdkRetriesStatus(res.StatusCode) {
		return res, err
	}
	if res.Header.Get("X-Should-Retry") != "" {
		return res, nil
	}

	if retry := readError(peekBody(res), res.Header).retryable; retry != nil && !*retry {
		refuseRetry(res)
	}
	return res, nil
}

// peekBody reads the start of the error body and puts it back for the SDK.
func peekBody(res *http.Response) []byte {
	if res.Body == nil {
		return nil
	}
	rest := res.Body
	body, err := io.ReadAll(io.LimitReader(rest, maxErrorBodyPeek))
	res.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), rest), rest}
	if err != nil {
		return nil
	}
	return body
}

func refuseRetry(res *http.Response) {
	if res.Header == nil {
		res.Header = make(http.Header)
	}
	res.Header.Set("X-Should-Retry", "false")
}

// NoRetryOnConflict stops the SDK from retrying a 409 for callers that handle
// the conflict themselves, such as a create that falls back to an update.
// A 409 the server marks retryable (X-Should-Retry or body retryable: true,
// e.g. a create or delete still in flight) keeps the SDK's retries.
var NoRetryOnConflict = option.WithMiddleware(func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	res, err := next(req)
	if err == nil && res != nil && res.StatusCode == http.StatusConflict &&
		readError(peekBody(res), res.Header).retryable == nil {
		refuseRetry(res)
	}
	return res, err
})

// APIErrorMessage uses the same retry decision as the middleware. Prefer the
// service's next step and link, with short fallbacks for older responses.
func APIErrorMessage(apiErr *blaxel.Error) string {
	var h http.Header
	if apiErr.Response != nil {
		h = apiErr.Response.Header
	}
	e := readError([]byte(apiErr.RawJSON()), h)
	status := apiErr.StatusCode
	if e.message == "" {
		if status == http.StatusForbidden && e.code == "" {
			return "HTTP 403 without a JSON error body: check for a firewall or rate limit."
		}
		e.message = cmp.Or(http.StatusText(status), "Request failed")
	}
	if e.code == "" && e.retryable == nil && status != http.StatusTooManyRequests {
		return e.message
	}
	label := strconv.Itoa(status)
	if e.code != "" {
		label += " " + e.code
	}
	out := fmt.Sprintf("%s (HTTP %s)", e.message, label)
	if e.retryable != nil && !*e.retryable {
		out += ": not retryable"
		if e.code == "QUOTA_EXCEEDED" && e.action == "" {
			e.action = "make a smaller request, reduce usage or request a higher quota"
			if status == http.StatusBadRequest {
				e.action = "request a smaller volume or raise the per-volume limit"
			}
		}
	} else if status == http.StatusTooManyRequests || e.code == "AUTHENTICATION_UNAVAILABLE" || e.retryable != nil {
		if after := strings.TrimSpace(h.Get("Retry-After")); after != "" {
			if seconds, err := strconv.Atoi(after); err == nil && seconds >= 0 {
				out += fmt.Sprintf(": retry in %ds", seconds)
			} else {
				out += ": retry after " + after
			}
		} else if e.action == "" {
			out += ": retry in a few seconds"
		}
	}
	if e.code == "REQUEST_BLOCKED" && e.action == "" {
		e.action = "send a User-Agent header and slow down"
	}
	if e.action != "" {
		out += ": " + e.action
	}
	if e.docs != "" && !strings.Contains(out, e.docs) {
		out += " " + e.docs
	}
	return out
}
