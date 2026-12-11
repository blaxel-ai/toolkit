package core

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	blaxel "github.com/blaxel-ai/sdk-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// startupWithExpiredLogin writes an expired device login for main, points the
// SDK at a token server, and returns how many token requests it received.
func startupWithExpiredLogin(t *testing.T) *atomic.Int32 {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600}`, credentialsTestJWT(time.Now().Add(time.Hour)))
	}))
	t.Cleanup(server.Close)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("BL_API_URL", server.URL+"/v0")
	t.Setenv("BL_CLIENT_CREDENTIALS", "")
	config := "context:\n  workspace: main\nworkspaces:\n- name: main\n  credentials:\n" +
		"    access_token: " + credentialsTestJWT(time.Now().Add(-time.Hour)) + "\n    refresh_token: rt-1\n    expires_in: 3600\n    device_code: device-1\n"
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".blaxel"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".blaxel", "config.yaml"), []byte(config), 0o600))
	return &requests
}

func credentialsTestJWT(expires time.Time) string {
	payload, _ := json.Marshal(map[string]int64{"iat": expires.Add(-2 * time.Hour).Unix(), "exp": expires.Unix()})
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func TestStartupRefreshesAnExpiredFileLogin(t *testing.T) {
	requests := startupWithExpiredLogin(t)
	t.Setenv("BL_API_KEY", "")
	blaxel.InitializeEnvironment("main")

	options := rotationSafeClientOptions("main")

	assert.Len(t, options, 1)
	assert.Equal(t, int32(1), requests.Load())
}

// BL_API_KEY overrides the file login, so startup must not refresh it.
func TestStartupWithAnAPIKeyDoesNotRefreshTheFileLogin(t *testing.T) {
	requests := startupWithExpiredLogin(t)
	t.Setenv("BL_API_KEY", "bl_env_key")
	blaxel.InitializeEnvironment("main")

	options := rotationSafeClientOptions("main")

	assert.Empty(t, options)
	assert.Equal(t, int32(0), requests.Load())
}
