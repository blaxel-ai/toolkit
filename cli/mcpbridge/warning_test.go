package mcpbridge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	blaxel "github.com/blaxel-ai/sdk-go"
	"github.com/blaxel-ai/toolkit/cli/apiwarning"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// API notices on the token endpoint and on MCP calls go to the bridge log,
// once each, and never into the JSON-RPC stream.
func TestBridgeLogsAPIWarningsOnceAndKeepsThemOutOfTheProtocol(t *testing.T) {
	var log bytes.Buffer
	previous := bridgeWarnings
	bridgeWarnings = apiwarning.NewReporter(&log, "bl mcp: Warning: ")
	t.Cleanup(func() { bridgeWarnings = previous })

	now := time.Now()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v0/oauth/token" {
			w.Header().Add("Warning", `299 - "logins from this version stop refreshing on 2027-01-15"`)
			_, _ = fmt.Fprintf(w, `{"access_token":%q}`, bridgeJWT(now, now.Add(2*time.Hour)))
			return
		}
		var m rpcEnvelope
		_ = json.NewDecoder(r.Body).Decode(&m)
		w.Header().Add("Warning", `299 - "the list_sandboxes tool is deprecated"`)
		w.Header().Add("Warning", `199 - "not for users"`)
		if m.Method == "initialize" {
			jsonResult(w, m.ID, `{"protocolVersion":"2025-03-26","capabilities":{"tools":{}},"serverInfo":{"name":"blaxel-mcp-server","version":"1"}}`)
			return
		}
		jsonResult(w, m.ID, `{"tools":[{"name":"list_sandboxes"}]}`)
	}))
	t.Cleanup(server.Close)
	expiredLogin := blaxel.Credentials{
		AccessToken: bridgeJWT(now.Add(-2*time.Hour), now.Add(-time.Minute)), RefreshToken: "refresh-1", DeviceCode: "device-1",
	}
	b := newMCPBridge(bridgeTestAuth(t, server, expiredLogin))
	b.version, b.userAgent, b.client = "9.9.9", "blaxel-cli/test (bl mcp)", server.Client()

	answers := runBridge(t, b, initializeMessage,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)

	require.Len(t, answers, 3)
	assert.Equal(t, "bl mcp: Warning: logins from this version stop refreshing on 2027-01-15\n"+
		"bl mcp: Warning: the list_sandboxes tool is deprecated\n", log.String())
	for _, answer := range answers {
		assert.NotContains(t, fmt.Sprint(answer), "Warning")
	}
}
