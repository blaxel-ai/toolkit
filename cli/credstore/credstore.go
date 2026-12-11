// Package credstore refreshes device-mode logins stored in ~/.blaxel/config.yaml.
//
// The CLI, the MCP bridge and the SDKs share one refresh token per workspace.
// When the server rotates refresh tokens, each redemption returns a new token
// and burns the old one, so every process must redeem under one cross-process
// lock, re-read the file first, and save the rotated token before unlocking.
package credstore

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	blaxel "github.com/blaxel-ai/sdk-go"
	"gopkg.in/yaml.v3"
)

var (
	// ErrInvalidGrant means the server refused the refresh token: the login is gone.
	ErrInvalidGrant = errors.New("the refresh token was refused")
	// ErrLockTimeout is internal: after the wait, callers go ahead unlocked.
	ErrLockTimeout = errors.New("timed out waiting for another process to refresh the login")
)

// StatusError is a token endpoint answer other than success or a refused grant.
type StatusError struct{ Status int }

func (e *StatusError) Error() string { return fmt.Sprintf("token endpoint answered HTTP %d", e.Status) }

// Doer sends HTTP requests; *http.Client satisfies it.
type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

// Store is the shared config file and how to reach its token endpoint.
type Store struct {
	// Path is the config file; the lock is the sibling Path+".lock".
	Path   string
	Client Doer
	// LockTimeout is how long to wait for the lock before going ahead without
	// it; 10s when zero.
	LockTimeout time.Duration
	Now         func() time.Time
}

// Default is the store at ~/.blaxel/config.yaml.
func Default() (*Store, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return &Store{Path: filepath.Join(home, ".blaxel", "config.yaml")}, nil
}

// Request says which login to refresh and what the caller already holds.
type Request struct {
	Workspace string
	TokenURL  string
	// Held is the login the caller read earlier: its refresh token is the one it
	// would redeem, and its access token is the one it considers stale.
	Held blaxel.Credentials
	// Force refreshes even when the stored access token looks fresh, because the
	// server rejected it; a different fresh token saved by another process is
	// still used instead.
	Force bool
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Refresh returns a usable login for r.Workspace. Under the lock file it
// re-reads the config, reuses a token another process already saved, and
// otherwise redeems the stored refresh token once and saves a rotated one.
// The returned credentials always carry the access token to use.
func (s *Store) Refresh(ctx context.Context, r Request) (blaxel.Credentials, error) {
	unlock, err := s.lock(ctx)
	if err != nil {
		return blaxel.Credentials{}, err
	}
	defer unlock()

	stored, found, err := s.read(r.Workspace)
	if err != nil {
		return blaxel.Credentials{}, err
	}
	// Take the file's refresh token only if it changed since this process last
	// saw it: after a failed save the file still holds a spent token, and
	// redeeming it again would make the server revoke its successor.
	key := s.Path + "\x00" + r.Workspace
	creds, fileToken := r.Held, ""
	if found {
		fileToken = stored.RefreshToken
		known.add(key, fileToken)
	}
	if kept, ok := unsaved.get(key); ok && kept.fileToken == fileToken {
		creds = kept.creds
		if Fresh(creds.AccessToken, s.now()) && (!r.Force || creds.AccessToken != r.Held.AccessToken) {
			return creds, nil
		}
	} else {
		unsaved.forget(key)
		if found && stored.RefreshToken != "" {
			creds = stored
			if Fresh(stored.AccessToken, s.now()) && (!r.Force || stored.AccessToken != r.Held.AccessToken) {
				return stored, nil
			}
		}
	}
	if creds.RefreshToken == "" {
		return blaxel.Credentials{}, ErrInvalidGrant
	}
	answer, err := s.redeem(ctx, r.TokenURL, creds)
	if err != nil {
		return blaxel.Credentials{}, err
	}
	sent := creds.RefreshToken
	creds.AccessToken = answer.AccessToken
	if answer.ExpiresIn > 0 {
		creds.ExpiresIn = answer.ExpiresIn
	}
	// A server that does not rotate leaves the file untouched, as before.
	if answer.RefreshToken == "" || answer.RefreshToken == sent {
		return creds, nil
	}
	creds.RefreshToken = answer.RefreshToken
	known.add(key, creds.RefreshToken)
	if !found {
		unsaved.keep(key, fileToken, creds)
		return creds, nil
	}
	if err := s.save(r.Workspace, fileToken, creds); err != nil {
		// The old token is spent: keep the new one in memory so this process still works.
		unsaved.keep(key, fileToken, creds)
		return creds, fmt.Errorf("refreshed the login but could not save it: %w", err)
	}
	unsaved.forget(key)
	return creds, nil
}

// known holds, per config file and workspace, every refresh token this
// process has read from the file or received from the server.
var known = &knownTokens{tokens: map[string]map[string]bool{}}

type knownTokens struct {
	mu     sync.Mutex
	tokens map[string]map[string]bool
}

func (k *knownTokens) add(key, token string) {
	if token == "" {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.tokens[key] == nil {
		k.tokens[key] = map[string]bool{}
	}
	k.tokens[key][token] = true
}

func (k *knownTokens) has(key, token string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.tokens[key][token]
}

// owns reports whether refreshToken belongs to the workspace's login in this
// file, as read or rotated by this process.
func (s *Store) owns(workspace, refreshToken string) bool {
	return known.has(s.Path+"\x00"+workspace, refreshToken)
}

// remember records the workspace's current refresh token in the file.
func (s *Store) remember(workspace string) {
	if stored, found, err := s.read(workspace); err == nil && found {
		known.add(s.Path+"\x00"+workspace, stored.RefreshToken)
	}
}

// unsaved holds, per config file and workspace, a rotated login this process
// could not save, with the refresh token the file held at that time.
var unsaved = &unsavedLogins{entries: map[string]unsavedLogin{}}

type unsavedLogin struct {
	fileToken string
	creds     blaxel.Credentials
}

type unsavedLogins struct {
	mu      sync.Mutex
	entries map[string]unsavedLogin
}

func (u *unsavedLogins) get(key string) (unsavedLogin, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	login, ok := u.entries[key]
	return login, ok
}

func (u *unsavedLogins) keep(key, fileToken string, creds blaxel.Credentials) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.entries[key] = unsavedLogin{fileToken: fileToken, creds: creds}
}

func (u *unsavedLogins) forget(key string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.entries, key)
}

// redeemTimeout caps a token request. It is a variable so a test can shorten it.
var redeemTimeout = 15 * time.Second

type tokenAnswer struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	Error        string `json:"error"`
}

func (s *Store) redeem(ctx context.Context, tokenURL string, c blaxel.Credentials) (tokenAnswer, error) {
	grant := map[string]string{"grant_type": "refresh_token", "refresh_token": c.RefreshToken, "client_id": "blaxel"}
	if c.DeviceCode != "" {
		grant["device_code"] = c.DeviceCode
	}
	body, _ := json.Marshal(grant)
	// The lock is held during this request; keep it well under staleLock.
	ctx, cancel := context.WithTimeout(ctx, redeemTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, bytes.NewReader(body))
	if err != nil {
		return tokenAnswer{}, errors.New("invalid token endpoint")
	}
	request.Header.Set("Content-Type", "application/json")
	client := s.Client
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return tokenAnswer{}, fmt.Errorf("token request failed: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return tokenAnswer{}, errors.New("invalid token endpoint response")
	}
	var answer tokenAnswer
	_ = json.Unmarshal(data, &answer)
	if response.StatusCode == http.StatusBadRequest || response.StatusCode == http.StatusUnauthorized || answer.Error == "invalid_grant" {
		return tokenAnswer{}, ErrInvalidGrant
	}
	if response.StatusCode != http.StatusOK {
		return tokenAnswer{}, &StatusError{Status: response.StatusCode}
	}
	if answer.AccessToken == "" {
		return tokenAnswer{}, errors.New("token endpoint returned no access token")
	}
	return answer, nil
}

// read returns the stored login of a workspace. Writers that do not take the
// lock (older CLIs, the SDK) write in place, so a torn file is read again. A
// file that stays unreadable is an error: redeeming an older token instead
// could make the server revoke the login.
func (s *Store) read(workspace string) (blaxel.Credentials, bool, error) {
	for attempt := 0; ; attempt++ {
		data, err := os.ReadFile(s.Path)
		if errors.Is(err, os.ErrNotExist) {
			return blaxel.Credentials{}, false, nil
		}
		var config blaxel.Config
		if err == nil && len(bytes.TrimSpace(data)) > 0 && yaml.Unmarshal(data, &config) == nil {
			for _, entry := range config.Workspaces {
				if entry.Name == workspace {
					return entry.Credentials, true, nil
				}
			}
			return blaxel.Credentials{}, false, nil
		}
		if attempt == 10 {
			return blaxel.Credentials{}, false, errors.New("cannot read the config file")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// save rewrites only this workspace's tokens, keeping every other field and
// comment, and replaces the file atomically.
func (s *Store) save(workspace, fileToken string, c blaxel.Credentials) error {
	data, err := os.ReadFile(s.Path)
	if err != nil {
		return err
	}
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil || len(root.Content) == 0 {
		return errors.New("cannot parse the config file")
	}
	credentials := findCredentials(root.Content[0], workspace)
	if credentials == nil {
		return errors.New("the workspace is no longer in the config file")
	}
	// Another login may have replaced this one while we redeemed; never overwrite it.
	if current := mappingValue(credentials, "refresh_token"); current != nil && current.Value != fileToken {
		return errors.New("the login changed while refreshing")
	}
	setScalar(credentials, "access_token", c.AccessToken, "!!str")
	setScalar(credentials, "refresh_token", c.RefreshToken, "!!str")
	if c.ExpiresIn > 0 {
		setScalar(credentials, "expires_in", fmt.Sprint(c.ExpiresIn), "!!int")
	}
	var out bytes.Buffer
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	if err := encoder.Encode(&root); err != nil {
		return err
	}
	_ = encoder.Close()
	return writeAtomic(s.Path, out.Bytes())
}

func findCredentials(doc *yaml.Node, workspace string) *yaml.Node {
	workspaces := mappingValue(doc, "workspaces")
	if workspaces == nil || workspaces.Kind != yaml.SequenceNode {
		return nil
	}
	for _, entry := range workspaces.Content {
		if name := mappingValue(entry, "name"); name != nil && name.Value == workspace {
			credentials := mappingValue(entry, "credentials")
			if credentials != nil && credentials.Kind == yaml.MappingNode {
				return credentials
			}
		}
	}
	return nil
}

func mappingValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

func setScalar(node *yaml.Node, key, value, tag string) {
	if existing := mappingValue(node, key); existing != nil {
		existing.Kind, existing.Tag, existing.Value, existing.Style = yaml.ScalarNode, tag, value, 0
		return
	}
	node.Content = append(node.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value})
}

func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config.yaml.*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// Fresh reports whether an access token has more than a fifth of its lifetime
// (and at least a minute) left. The SDK refreshes at a fifth, so a token this
// package calls fresh is never one the SDK would refresh.
func Fresh(token string, now time.Time) bool {
	issued, expires, ok := jwtLifetime(token)
	if !ok {
		return false
	}
	return now.Add(max(expires.Sub(issued)/5, time.Minute)).Before(expires)
}

func jwtLifetime(token string) (issued, expires time.Time, ok bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return
	}
	var claims struct {
		IssuedAt  float64 `json:"iat"`
		ExpiresAt float64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.ExpiresAt == 0 {
		return
	}
	expires = time.Unix(int64(claims.ExpiresAt), 0)
	issued = expires.Add(-time.Hour)
	if claims.IssuedAt > 0 {
		issued = time.Unix(int64(claims.IssuedAt), 0)
	}
	return issued, expires, true
}

// Locked runs fn while holding the login lock, for writers such as bl login
// that replace a login a concurrent refresh could otherwise overwrite.
func (s *Store) Locked(ctx context.Context, fn func() error) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}
