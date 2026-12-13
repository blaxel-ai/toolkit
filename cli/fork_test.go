package cli

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	blaxel "github.com/blaxel-ai/sdk-go"
	"github.com/blaxel-ai/toolkit/cli/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseForkArg(t *testing.T) {
	tests := []struct {
		name         string
		arg          string
		resourceType string
		resourceName string
		wantErr      string
	}{
		{name: "untyped", arg: "source", resourceName: "source"},
		{name: "sandbox", arg: "sbx/source", resourceType: "sandbox", resourceName: "source"},
		{name: "application", arg: "application/target", resourceType: "application", resourceName: "target"},
		{name: "missing name", arg: "sbx/", wantErr: "missing name"},
		{name: "unknown type", arg: "agent/source", wantErr: "unknown resource type"},
		{name: "nested path", arg: "sbx/foo/bar", wantErr: "must not contain '/'"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resourceType, resourceName, err := parseForkArg(test.arg)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				// A malformed type/name argument is user input, not a CLI
				// defect: it must classify as an expected (usage) error so it
				// is not reported to error telemetry.
				assert.True(t, core.IsExpectedCLIError(err),
					"argument errors must be expected, not reported as internal defects")
				return
			}

			require.NoError(t, err)
			assert.Equal(t, test.resourceType, resourceType)
			assert.Equal(t, test.resourceName, resourceName)
		})
	}
}

func TestBuildForkRequestUsesFlatApplicationFields(t *testing.T) {
	traffic := 20
	port := 8080
	request := buildForkRequest("target", "application", &traffic, &port, "")

	payload, err := json.Marshal(request)
	require.NoError(t, err)

	var body map[string]any
	require.NoError(t, json.Unmarshal(payload, &body))
	// The API's SandboxForkRequest is camelCase; snake_case keys never reach
	// its fields, so the server would read an empty target and reject the call.
	assert.Equal(t, "target", body["targetName"])
	assert.Equal(t, "application", body["targetType"])
	assert.Equal(t, float64(20), body["traffic"])
	assert.Equal(t, float64(8080), body["port"])
	assert.NotContains(t, body, "target_name")
	assert.NotContains(t, body, "type")
	assert.NotContains(t, body, "memory")
	assert.NotContains(t, body, "spec")
}

func TestBuildForkRequestOmitsUnsetOptionalFields(t *testing.T) {
	request := buildForkRequest("target", "sandbox", nil, nil, "")

	payload, err := json.Marshal(request)
	require.NoError(t, err)

	var body map[string]any
	require.NoError(t, json.Unmarshal(payload, &body))
	assert.Equal(t, "target", body["targetName"])
	assert.Equal(t, "sandbox", body["targetType"])
	// A direct fork carries no snapshot: the source's live state is copied.
	assert.NotContains(t, body, "snapshotId")
	assert.NotContains(t, body, "traffic")
	assert.NotContains(t, body, "port")
}

func TestBuildForkRequestCarriesSnapshotID(t *testing.T) {
	request := buildForkRequest("target", "sandbox", nil, nil, "snap_abc123")

	payload, err := json.Marshal(request)
	require.NoError(t, err)

	var body map[string]any
	require.NoError(t, json.Unmarshal(payload, &body))
	assert.Equal(t, "snap_abc123", body["snapshotId"])
}

// realJSONParseError returns the concrete *json.SyntaxError the shared SDK
// executor surfaces when a 2xx fork response body is not valid JSON.
func realJSONParseError(t *testing.T) error {
	t.Helper()
	var dst struct {
		Name string `json:"name"`
	}
	err := json.Unmarshal([]byte("{not json"), &dst)
	require.Error(t, err)
	return err
}

func TestClassifyForkResponseErrorMarksUnclassifiedExpected(t *testing.T) {
	// The shared SDK executor returns these bare errors on an off-nominal 2xx
	// fork response (unreadable body, non-JSON content type, unparseable JSON).
	// None is a CLI defect, so each must become an expected operational error
	// while keeping its user-facing message intact.
	cases := map[string]error{
		"reading body":  errors.New("error reading response body: unexpected EOF"),
		"non-json dest": errors.New("expected destination type of 'string' or '[]byte' for responses with content-type 'text/html' that is not 'application/json'"),
		"parsing json":  realJSONParseError(t),
	}
	for name, cause := range cases {
		t.Run(name, func(t *testing.T) {
			require.False(t, core.IsExpectedCLIError(cause),
				"precondition: the bare executor error is unclassified")
			got := classifyForkResponseError(cause)
			assert.True(t, core.IsExpectedCLIError(got),
				"the helper must mark the executor error expected")
			assert.Equal(t, cause.Error(), got.Error(),
				"the user-facing message must be preserved")
		})
	}
}

func TestClassifyForkResponseErrorPreservesTypedClassification(t *testing.T) {
	// A specific HTTP/network/context classification the SDK already produced
	// must survive unchanged — never downgrade a 404/409 or re-wrap it.
	// NOTE: do not render a zero-Request/Response *blaxel.Error (its Error()
	// dereferences nil); compare by identity and read the status via the
	// classifier only.
	cases := map[string]error{
		"not found": &blaxel.Error{StatusCode: 404},
		"conflict":  &blaxel.Error{StatusCode: 409},
		"canceled":  context.Canceled,
	}
	for name, cause := range cases {
		t.Run(name, func(t *testing.T) {
			require.True(t, core.IsExpectedCLIError(cause),
				"precondition: a typed SDK error is already expected")
			got := classifyForkResponseError(cause)
			assert.True(t, got == cause,
				"an already-classified error must be returned unchanged")
			assert.True(t, core.IsExpectedCLIError(got))
		})
	}
}

func TestClassifyForkResponseErrorNilIsPassthrough(t *testing.T) {
	assert.NoError(t, classifyForkResponseError(nil))
}

func TestForkResponseParseErrorReportedWithoutHelper(t *testing.T) {
	// Guard: pins that the bare executor error really is reported as an
	// internal defect without the helper — so the helper is load-bearing.
	bare := errors.New("error parsing response json: unexpected end of JSON input")
	assert.False(t, core.IsExpectedCLIError(bare))
	assert.True(t, core.IsExpectedCLIError(classifyForkResponseError(bare)))
}
