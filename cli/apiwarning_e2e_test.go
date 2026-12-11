package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeAPI answers like the controlplane for the calls these tests make and
// adds the given Warning header lines to every response.
func fakeAPI(t *testing.T, warnings ...string) *httptest.Server {
	return fakeAPIWarningOn(t, "", warnings...)
}

// fakeAPIWarningOn adds the Warning lines only to responses for path, or to
// every response when path is empty.
func fakeAPIWarningOn(t *testing.T, path string, warnings ...string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, warning := range warnings {
			if path == "" || r.URL.Path == path {
				w.Header().Add("Warning", warning)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v0/oauth/token":
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"rt-1","expires_in":3600,"token_type":"Bearer"}`,
				warningTestJWT(time.Now(), time.Now().Add(time.Hour)))
		case "/v0/workspaces/main":
			_, _ = fmt.Fprint(w, `{"name":"main","displayName":"Main"}`)
		case "/v0/agents":
			_, _ = fmt.Fprint(w, `{"data":[{"metadata":{"name":"agent-1","workspace":"main"},"spec":{},"status":"DEPLOYED"}],"meta":{}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func warningTestJWT(issued, expires time.Time) string {
	payload, _ := json.Marshal(map[string]int64{"iat": issued.Unix(), "exp": expires.Unix()})
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func buildBL(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds the bl binary")
	}
	binary := filepath.Join(t.TempDir(), "bl")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.Command("go", "build", "-o", binary, ".")
	build.Dir = ".."
	output, err := build.CombinedOutput()
	require.NoError(t, err, string(output))
	return binary
}

// runBL runs bl in a home holding the given workspace credentials, against api.
func runBL(t *testing.T, binary, api, credentials string, args ...string) (stdout, stderr string) {
	t.Helper()
	home := t.TempDir()
	config := "context:\n  workspace: main\nworkspaces:\n- name: main\n  credentials:\n" + credentials + "tracking: false\n"
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".blaxel"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".blaxel", "config.yaml"), []byte(config), 0o600))
	cmd := exec.Command(binary, append([]string{"--skip-version-warning"}, args...)...)
	cmd.Dir = home
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "USERPROFILE=" + home, "SYSTEMROOT=" + os.Getenv("SYSTEMROOT"),
		"BL_API_URL=" + api + "/v0", "BL_INSTALL_SKILLS=false", "DO_NOT_TRACK=1",
	}
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	require.NoError(t, cmd.Run(), "stdout:\n%s\nstderr:\n%s", out.String(), errOut.String())
	return out.String(), errOut.String()
}

const apiKeyLogin = "    apiKey: bl_test_key\n"

func TestAPIWarningIsShownOnceOnStderrAndLeavesStdoutUnchanged(t *testing.T) {
	binary := buildBL(t)
	quiet := fakeAPI(t)
	warned := fakeAPI(t,
		`299 - "This version of bl stops refreshing logins on 2027-01-15; run bl upgrade"`,
		`299 - "This version of bl stops refreshing logins on 2027-01-15; run bl upgrade"`,
	)

	wantStdout, _ := runBL(t, binary, quiet.URL, apiKeyLogin, "get", "agents", "-o", "json")
	stdout, stderr := runBL(t, binary, warned.URL, apiKeyLogin, "get", "agents", "-o", "json")

	assert.Equal(t, wantStdout, stdout)
	assert.Contains(t, stdout, "agent-1")
	assert.Equal(t, 1, strings.Count(stderr, "Warning: This version of bl stops refreshing logins on 2027-01-15; run bl upgrade\n"), stderr)
}

func TestEachDistinctAPIWarningIsShown(t *testing.T) {
	binary := buildBL(t)
	api := fakeAPI(t, `299 blaxel "first notice", 299 blaxel "second \"quoted\" notice" "Wed, 21 Oct 2026 07:28:00 GMT"`)

	_, stderr := runBL(t, binary, api.URL, apiKeyLogin, "get", "agents", "-o", "json")

	assert.Equal(t, 1, strings.Count(stderr, "Warning: first notice\n"), stderr)
	assert.Equal(t, 1, strings.Count(stderr, `Warning: second "quoted" notice`+"\n"), stderr)
}

func TestOtherWarningCodesAndMalformedHeadersAreIgnored(t *testing.T) {
	binary := buildBL(t)
	api := fakeAPI(t,
		`199 - "miscellaneous warning"`,
		`110 - "response is stale"`,
		`299 "missing agent"`,
		`299 - unquoted text`,
		`299 - "unterminated`,
		`29 - "short code"`,
	)

	_, stderr := runBL(t, binary, api.URL, apiKeyLogin, "get", "agents", "-o", "json")

	assert.NotContains(t, stderr, "Warning:")
}

// The token endpoint is where a deprecation notice for old clients lands. bl
// token refreshes an expired device login through sdk-go and prints only the
// token on stdout.
func TestAPIWarningOnTokenRefreshIsShownOnStderr(t *testing.T) {
	binary := buildBL(t)
	api := fakeAPIWarningOn(t, "/v0/oauth/token", `299 - "This version of bl stops refreshing logins on 2027-01-15"`)
	expiredLogin := "    access_token: " + warningTestJWT(time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)) + "\n" +
		"    refresh_token: rt-0\n    expires_in: 3600\n    device_code: device-1\n"

	stdout, stderr := runBL(t, binary, api.URL, expiredLogin, "token", "main")

	assert.Equal(t, 1, strings.Count(stderr, "Warning: This version of bl stops refreshing logins on 2027-01-15\n"), stderr)
	assert.Equal(t, 1, strings.Count(stdout, "\n"), stdout)
	assert.True(t, strings.HasPrefix(stdout, "e30."), stdout)
}
