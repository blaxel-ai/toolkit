package credstore_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	blaxel "github.com/blaxel-ai/sdk-go"
	"github.com/blaxel-ai/sdk-go/option"
	"github.com/blaxel-ai/toolkit/cli/credstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func jwt(issued, expires time.Time) string { return jwtWithID(issued, expires, 0) }

func jwtWithID(issued, expires time.Time, id int) string {
	payload, _ := json.Marshal(map[string]int64{"iat": issued.Unix(), "exp": expires.Unix(), "jti": int64(id)})
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

// tokenServer behaves like the controlplane with rotation on and no grace
// window: each refresh token works once, and a reuse answers invalid_grant.
type tokenServer struct {
	*httptest.Server
	rotate   bool
	mu       sync.Mutex
	used     map[string]bool
	redeemed []string
	next     int
}

func newTokenServer(t *testing.T, rotate bool) *tokenServer {
	s := &tokenServer{rotate: rotate, used: map[string]bool{}, next: 2}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v0/workspaces/main" {
			_, _ = fmt.Fprint(w, `{"id":"ws-1","name":"main"}`)
			return
		}
		if r.URL.Path != "/v0/oauth/token" {
			http.NotFound(w, r)
			return
		}
		var grant map[string]string
		_ = json.NewDecoder(r.Body).Decode(&grant)
		// Widen the window in which two clients would both redeem the same token.
		time.Sleep(100 * time.Millisecond)
		s.mu.Lock()
		defer s.mu.Unlock()
		token := grant["refresh_token"]
		s.redeemed = append(s.redeemed, token)
		if s.used[token] {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":"invalid_grant"}`)
			return
		}
		answer := map[string]any{"access_token": jwtWithID(time.Now(), time.Now().Add(time.Hour), len(s.redeemed)), "expires_in": 3600}
		if s.rotate {
			s.used[token] = true
			answer["refresh_token"] = fmt.Sprintf("rt-%d", s.next)
			s.next++
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *tokenServer) redemptions() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.redeemed...)
}

// writeLogin writes a config in the layout bl login produces, with an
// expired access token for workspace main.
func writeLogin(t *testing.T, home, refreshToken, accessToken string) string {
	t.Helper()
	path := filepath.Join(home, ".blaxel", "config.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	config := "context:\n  workspace: main\nworkspaces:\n" +
		"- name: main\n  id: ws-1\n  credentials:\n    access_token: " + accessToken + "\n    refresh_token: " + refreshToken + "\n    expires_in: 3600\n    device_code: device-1\n" +
		"- name: other\n  credentials:\n    apiKey: \"bl_other\"\n  env: \"dev\"\n" +
		"tracking: true\n"
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	return path
}

func expired() string { return jwt(time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)) }

func storedLogin(t *testing.T, home string) blaxel.Credentials {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	config, err := blaxel.LoadConfig()
	require.NoError(t, err)
	for _, ws := range config.Workspaces {
		if ws.Name == "main" {
			return ws.Credentials
		}
	}
	t.Fatal("workspace main is missing")
	return blaxel.Credentials{}
}

// TestHelperProcess is a separate bl-like process for the cross-process tests.
func TestHelperProcess(t *testing.T) {
	mode := os.Getenv("CREDSTORE_HELPER")
	if mode == "" {
		t.Skip("only runs as a helper process")
	}
	store, err := credstore.Default()
	require.NoError(t, err)
	switch mode {
	case "store":
		held, err := blaxel.LoadCredentials("main")
		require.NoError(t, err)
		creds, err := store.Refresh(context.Background(), credstore.Request{Workspace: "main", TokenURL: os.Getenv("BL_API_URL") + "/oauth/token", Held: held})
		require.NoError(t, err)
		fmt.Print(creds.AccessToken)
	case "sdk":
		client, err := blaxel.NewClientFromConfig("main", option.WithHTTPClient(credstore.NewSDKClient(store, "main")))
		require.NoError(t, err)
		_, err = client.Workspaces.Get(context.Background(), "main", blaxel.WorkspaceGetParams{})
		require.NoError(t, err)
	}
}

func runHelpers(t *testing.T, mode, home, apiURL string, count int) []string {
	t.Helper()
	outputs := make([]string, count)
	errs := make([]error, count)
	var wg sync.WaitGroup
	for i := range count {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "-test.count=1")
			cmd.Env = []string{"CREDSTORE_HELPER=" + mode, "HOME=" + home, "USERPROFILE=" + home, "BL_API_URL=" + apiURL}
			for _, kv := range os.Environ() {
				if !strings.HasPrefix(kv, "BL_") && !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "USERPROFILE=") {
					cmd.Env = append(cmd.Env, kv)
				}
			}
			out, err := cmd.CombinedOutput()
			outputs[i], errs[i] = string(out), err
		}()
	}
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, outputs[i])
	}
	return outputs
}

func TestTwoProcessesRefreshingTogetherRedeemTheRefreshTokenOnce(t *testing.T) {
	server := newTokenServer(t, true)
	home := t.TempDir()
	writeLogin(t, home, "rt-1", expired())

	outputs := runHelpers(t, "store", home, server.URL+"/v0", 2)

	assert.Equal(t, []string{"rt-1"}, server.redemptions())
	assert.Equal(t, "rt-2", storedLogin(t, home).RefreshToken)
	first := strings.SplitN(outputs[0], "\n", 2)[0]
	second := strings.SplitN(outputs[1], "\n", 2)[0]
	assert.Equal(t, first, second, "the second process uses the token the first one saved")
}

func TestTwoSDKClientsInSeparateProcessesRedeemTheRefreshTokenOnce(t *testing.T) {
	server := newTokenServer(t, true)
	home := t.TempDir()
	writeLogin(t, home, "rt-1", expired())

	runHelpers(t, "sdk", home, server.URL+"/v0", 2)

	assert.Equal(t, []string{"rt-1"}, server.redemptions())
	assert.Equal(t, "rt-2", storedLogin(t, home).RefreshToken)
}

func TestConcurrentRefreshesInOneProcessRedeemTheRefreshTokenOnce(t *testing.T) {
	server := newTokenServer(t, true)
	home := t.TempDir()
	path := writeLogin(t, home, "rt-1", expired())
	store := &credstore.Store{Path: path}
	held := blaxel.Credentials{AccessToken: expired(), RefreshToken: "rt-1", DeviceCode: "device-1"}

	tokens := make([]string, 8)
	var wg sync.WaitGroup
	for i := range tokens {
		wg.Add(1)
		go func() {
			defer wg.Done()
			creds, err := store.Refresh(context.Background(), credstore.Request{Workspace: "main", TokenURL: server.URL + "/v0/oauth/token", Held: held})
			assert.NoError(t, err)
			tokens[i] = creds.AccessToken
		}()
	}
	wg.Wait()

	assert.Equal(t, []string{"rt-1"}, server.redemptions())
	assert.Equal(t, "rt-2", storedLogin(t, home).RefreshToken)
	for _, token := range tokens {
		assert.Equal(t, tokens[0], token)
	}
}

func TestRotationSavesOnlyTheRefreshedLogin(t *testing.T) {
	server := newTokenServer(t, true)
	home := t.TempDir()
	path := writeLogin(t, home, "rt-1", expired())
	store := &credstore.Store{Path: path}

	creds, err := store.Refresh(context.Background(), credstore.Request{Workspace: "main", TokenURL: server.URL + "/v0/oauth/token", Held: blaxel.Credentials{RefreshToken: "rt-1"}})
	require.NoError(t, err)

	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	config, err := blaxel.LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, "main", config.Context.Workspace)
	assert.True(t, config.Tracking)
	require.Len(t, config.Workspaces, 2)
	assert.Equal(t, blaxel.WorkspaceConfig{Name: "main", ID: "ws-1", Credentials: blaxel.Credentials{
		AccessToken: creds.AccessToken, RefreshToken: "rt-2", ExpiresIn: 3600, DeviceCode: "device-1",
	}}, config.Workspaces[0])
	assert.Equal(t, blaxel.WorkspaceConfig{Name: "other", Credentials: blaxel.Credentials{APIKey: "bl_other"}, Env: "dev"}, config.Workspaces[1])
	if info, err := os.Stat(path); assert.NoError(t, err) && os.PathSeparator == '/' {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func TestServerThatDoesNotRotateLeavesTheConfigUntouched(t *testing.T) {
	server := newTokenServer(t, false)
	home := t.TempDir()
	path := writeLogin(t, home, "rt-1", expired())
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	store := &credstore.Store{Path: path}

	creds, err := store.Refresh(context.Background(), credstore.Request{Workspace: "main", TokenURL: server.URL + "/v0/oauth/token", Held: blaxel.Credentials{RefreshToken: "rt-1"}})

	require.NoError(t, err)
	assert.True(t, credstore.Fresh(creds.AccessToken, time.Now()))
	assert.Equal(t, "rt-1", creds.RefreshToken)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
}

func TestRefusedRefreshTokenIsALogoutAndIsNotRetried(t *testing.T) {
	server := newTokenServer(t, true)
	server.used["rt-1"] = true
	home := t.TempDir()
	path := writeLogin(t, home, "rt-1", expired())
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	store := &credstore.Store{Path: path}

	_, err = store.Refresh(context.Background(), credstore.Request{Workspace: "main", TokenURL: server.URL + "/v0/oauth/token", Held: blaxel.Credentials{RefreshToken: "rt-1"}})

	assert.ErrorIs(t, err, credstore.ErrInvalidGrant)
	assert.Equal(t, []string{"rt-1"}, server.redemptions())
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after))
}

func TestTokenSavedByAnotherProcessIsUsedWithoutRefreshing(t *testing.T) {
	server := newTokenServer(t, true)
	home := t.TempDir()
	saved := jwt(time.Now(), time.Now().Add(time.Hour))
	path := writeLogin(t, home, "rt-5", saved)
	store := &credstore.Store{Path: path}

	creds, err := store.Refresh(context.Background(), credstore.Request{Workspace: "main", TokenURL: server.URL + "/v0/oauth/token", Held: blaxel.Credentials{AccessToken: expired(), RefreshToken: "rt-4"}})

	require.NoError(t, err)
	assert.Equal(t, saved, creds.AccessToken)
	assert.Equal(t, "rt-5", creds.RefreshToken)
	assert.Empty(t, server.redemptions())
}

func TestRejectedTokenIsRefreshedEvenWhenItLooksFresh(t *testing.T) {
	server := newTokenServer(t, true)
	home := t.TempDir()
	rejected := jwt(time.Now(), time.Now().Add(time.Hour))
	path := writeLogin(t, home, "rt-1", rejected)
	store := &credstore.Store{Path: path}

	creds, err := store.Refresh(context.Background(), credstore.Request{Workspace: "main", TokenURL: server.URL + "/v0/oauth/token", Held: blaxel.Credentials{AccessToken: rejected, RefreshToken: "rt-1"}, Force: true})

	require.NoError(t, err)
	assert.NotEqual(t, rejected, creds.AccessToken)
	assert.Equal(t, []string{"rt-1"}, server.redemptions())
	assert.Equal(t, "rt-2", storedLogin(t, home).RefreshToken)
}

func TestRefreshGoesAheadWithoutTheLockAfterTheWait(t *testing.T) {
	server := newTokenServer(t, true)
	home := t.TempDir()
	path := writeLogin(t, home, "rt-1", expired())
	holder := &credstore.Store{Path: path}
	locked, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_ = holder.Locked(context.Background(), func() error { close(locked); <-release; return nil })
	}()
	<-locked
	store := &credstore.Store{Path: path, LockTimeout: 200 * time.Millisecond}

	creds, err := store.Refresh(context.Background(), credstore.Request{Workspace: "main", TokenURL: server.URL + "/v0/oauth/token", Held: blaxel.Credentials{RefreshToken: "rt-1"}})

	require.NoError(t, err)
	assert.Equal(t, "rt-2", creds.RefreshToken)
	assert.Equal(t, []string{"rt-1"}, server.redemptions())
	assert.FileExists(t, path+".lock", "the holder's lock is not removed by the waiter")
	close(release)
	<-done
	assert.NoFileExists(t, path+".lock")
}

func TestLockFileHoldsThePidAndIsRemovedOnRelease(t *testing.T) {
	path := writeLogin(t, t.TempDir(), "rt-1", expired())
	store := &credstore.Store{Path: path}
	var content string

	err := store.Locked(context.Background(), func() error {
		data, err := os.ReadFile(path + ".lock")
		content = string(data)
		return err
	})

	require.NoError(t, err)
	assert.Regexp(t, fmt.Sprintf(`^%d \d{13} [0-9a-f]{16}\n$`, os.Getpid()), content)
	assert.NoFileExists(t, path+".lock")
}

// After a holder's lock goes stale and another client takes the lock, the old
// holder's release must not delete the new holder's lock.
func TestReleaseLeavesALockThatAnotherClientTookOver(t *testing.T) {
	path := writeLogin(t, t.TempDir(), "rt-1", expired())
	store := &credstore.Store{Path: path}

	err := store.Locked(context.Background(), func() error {
		return os.WriteFile(path+".lock", []byte("4242 1700000000000 0123456789abcdef\n"), 0o600)
	})

	require.NoError(t, err)
	content, err := os.ReadFile(path + ".lock")
	require.NoError(t, err)
	assert.Equal(t, "4242 1700000000000 0123456789abcdef\n", string(content))
}

// A token endpoint that never answers must not hold the lock until it goes
// stale: the request is cut off and the lock is released.
func TestUnansweredTokenRequestIsCutOffAndReleasesTheLock(t *testing.T) {
	credstore.SetRedeemTimeout(t, 300*time.Millisecond)
	hung := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(hung.Close)
	path := writeLogin(t, t.TempDir(), "rt-1", expired())
	store := &credstore.Store{Path: path}
	started := time.Now()

	_, err := store.Refresh(context.Background(), credstore.Request{Workspace: "main", TokenURL: hung.URL + "/v0/oauth/token", Held: blaxel.Credentials{RefreshToken: "rt-1"}})

	require.Error(t, err)
	assert.Less(t, time.Since(started), 5*time.Second)
	assert.NoFileExists(t, path+".lock")
}

// A refresh the SDK sends for a login that is not the workspace's file login
// (in-memory credentials, another workspace) goes to the server unchanged.
func TestSDKRefreshOfAnotherLoginIsNotAnsweredFromTheConfig(t *testing.T) {
	server := newTokenServer(t, true)
	home := t.TempDir()
	path := writeLogin(t, home, "rt-1", expired())
	client := credstore.NewSDKClient(&credstore.Store{Path: path}, "main")
	request, err := http.NewRequest(http.MethodPost, server.URL+"/v0/oauth/token",
		strings.NewReader(`{"grant_type":"refresh_token","refresh_token":"rt-memory","client_id":"blaxel"}`))
	require.NoError(t, err)

	response, err := client.Do(request)

	require.NoError(t, err)
	_ = response.Body.Close()
	assert.Equal(t, http.StatusOK, response.StatusCode)
	assert.Equal(t, []string{"rt-memory"}, server.redemptions())
	assert.Equal(t, "rt-1", storedLogin(t, home).RefreshToken)
}

func TestStaleLockFileIsReplaced(t *testing.T) {
	server := newTokenServer(t, true)
	home := t.TempDir()
	path := writeLogin(t, home, "rt-1", expired())
	require.NoError(t, os.WriteFile(path+".lock", []byte("99999 1700000000000 0123456789abcdef\n"), 0o600))
	old := time.Now().Add(-31 * time.Second)
	require.NoError(t, os.Chtimes(path+".lock", old, old))
	store := &credstore.Store{Path: path}
	started := time.Now()

	_, err := store.Refresh(context.Background(), credstore.Request{Workspace: "main", TokenURL: server.URL + "/v0/oauth/token", Held: blaxel.Credentials{RefreshToken: "rt-1"}})

	require.NoError(t, err)
	assert.Less(t, time.Since(started), 5*time.Second, "a stale lock is not waited out")
	assert.Equal(t, "rt-2", storedLogin(t, home).RefreshToken)
	assert.NoFileExists(t, path+".lock")
}

func TestRotatedTokenThatCouldNotBeSavedIsUsedInsteadOfTheSpentOneInTheFile(t *testing.T) {
	if os.PathSeparator != '/' || os.Geteuid() == 0 {
		t.Skip("needs a directory this user cannot write to")
	}
	server := newTokenServer(t, true)
	home := t.TempDir()
	path := writeLogin(t, home, "rt-1", expired())
	dir := filepath.Dir(path)
	store := &credstore.Store{Path: path, LockTimeout: 100 * time.Millisecond}
	request := credstore.Request{Workspace: "main", TokenURL: server.URL + "/v0/oauth/token", Held: blaxel.Credentials{AccessToken: expired(), RefreshToken: "rt-1"}}
	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	first, err := store.Refresh(context.Background(), request)
	require.Error(t, err, "the save fails")
	assert.Equal(t, "rt-2", first.RefreshToken)
	require.NoError(t, os.Chmod(dir, 0o700))
	request.Force = true
	request.Held.AccessToken = first.AccessToken
	second, err := store.Refresh(context.Background(), request)

	require.NoError(t, err)
	assert.Equal(t, []string{"rt-1", "rt-2"}, server.redemptions())
	assert.Equal(t, "rt-3", second.RefreshToken)
	assert.Equal(t, "rt-3", storedLogin(t, home).RefreshToken)
}
