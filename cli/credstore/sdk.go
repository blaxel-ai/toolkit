package credstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	blaxel "github.com/blaxel-ai/sdk-go"
)

// SDKClient is an HTTP client for SDK clients built from the config file. The
// SDK refreshes a device login on its own, without a lock or a re-read; this
// client answers those refresh requests through Store.Refresh instead and
// sends every other request unchanged.
type SDKClient struct {
	Store     *Store
	Workspace string
	Next      Doer
}

// NewSDKClient wraps a client equivalent to the SDK's default one: a header
// timeout, and redirects returned to the caller rather than followed.
func NewSDKClient(store *Store, workspace string) *SDKClient {
	next := &http.Client{Transport: http.DefaultTransport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		t = t.Clone()
		t.ResponseHeaderTimeout = 10 * time.Minute
		next.Transport = t
	}
	if store != nil {
		store.remember(workspace)
	}
	return &SDKClient{Store: store, Workspace: workspace, Next: next}
}

func (c *SDKClient) next() Doer {
	if c.Next != nil {
		return c.Next
	}
	return http.DefaultClient
}

func (c *SDKClient) Do(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/oauth/token") || r.Body == nil || c.Store == nil {
		return c.next().Do(r)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	_ = r.Body.Close()
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var grant struct {
		GrantType    string `json:"grant_type"`
		RefreshToken string `json:"refresh_token"`
		DeviceCode   string `json:"device_code"`
	}
	// A token this process never saw for the workspace's file login belongs to
	// another login (in-memory credentials, another workspace): leave it alone.
	if json.Unmarshal(body, &grant) != nil || grant.GrantType != "refresh_token" || grant.RefreshToken == "" ||
		!c.Store.owns(c.Workspace, grant.RefreshToken) {
		return c.next().Do(r)
	}
	store := *c.Store
	store.Client = c.next()
	creds, err := store.Refresh(r.Context(), Request{
		Workspace: c.Workspace,
		TokenURL:  r.URL.String(),
		Held:      blaxel.Credentials{RefreshToken: grant.RefreshToken, DeviceCode: grant.DeviceCode},
	})
	switch {
	case errors.Is(err, ErrInvalidGrant):
		return jsonResponse(r, http.StatusBadRequest, map[string]any{"error": "invalid_grant"}), nil
	case err != nil && creds.AccessToken == "":
		return nil, err
	}
	return jsonResponse(r, http.StatusOK, map[string]any{
		"access_token": creds.AccessToken, "refresh_token": creds.RefreshToken,
		"expires_in": creds.ExpiresIn, "token_type": "Bearer",
	}), nil
}

func jsonResponse(r *http.Request, status int, v any) *http.Response {
	data, _ := json.Marshal(v)
	return &http.Response{
		StatusCode: status, Status: http.StatusText(status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(data)),
		ContentLength: int64(len(data)), Request: r,
	}
}

// EnsureFresh refreshes the workspace's device login before a command starts,
// when its access token is close to expiry, so the SDK clients built next do
// not need to refresh. Errors are left for the command's own auth to report.
func EnsureFresh(ctx context.Context, store *Store, workspace, tokenURL string) error {
	if store == nil || workspace == "" {
		return nil
	}
	held, found, err := store.read(workspace)
	if err != nil || !found || held.RefreshToken == "" || held.APIKey != "" || Fresh(held.AccessToken, store.now()) {
		return nil
	}
	_, err = store.Refresh(ctx, Request{Workspace: workspace, TokenURL: tokenURL, Held: held})
	return err
}
