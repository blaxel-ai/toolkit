package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"

	blaxel "github.com/blaxel-ai/sdk-go"
	"github.com/blaxel-ai/toolkit/cli/core"
)

// realJSONParseError returns the error the SDK executor wraps when a 2xx body
// is not valid JSON, so the test exercises the true "error parsing response
// json" shape rather than a synthetic string.
func realJSONParseError() error {
	var dst map[string]any
	return json.NewDecoder(errReader{}).Decode(&dst)
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestClassifyDeleteResponseErrorMarksTransportFailuresExpected(t *testing.T) {
	cases := map[string]error{
		"reading body": fmt.Errorf("error reading response body: %w", io.ErrUnexpectedEOF),
		"parsing json": fmt.Errorf("error parsing response json: %w", realJSONParseError()),
		"non-json destination": fmt.Errorf(
			"expected destination type of 'string' or '[]byte' for responses with content-type '%s' that is not 'application/json'",
			"text/html",
		),
	}

	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if core.IsExpectedCLIError(raw) {
				t.Fatalf("precondition: %q should be unclassified before the fix", raw)
			}
			classified := classifyDeleteResponseError(raw)
			if !core.IsExpectedCLIError(classified) {
				t.Errorf("expected classified error to be expected, got unexpected: %v", classified)
			}
			if classified.Error() != raw.Error() {
				t.Errorf("user-facing message changed: got %q want %q", classified.Error(), raw.Error())
			}
		})
	}
}

func TestClassifyDeleteResponseErrorPreservesTypedClassification(t *testing.T) {
	// Do not call .Error() on these zero-Request/Response blaxel.Errors — it
	// dereferences a nil Response. classifyCLIError only reads StatusCode via
	// errors.As, and identity (==) comparison is safe.
	notFound := &blaxel.Error{StatusCode: 404}
	unauthorized := &blaxel.Error{StatusCode: 401}

	for name, typed := range map[string]error{
		"http 404":          notFound,
		"http 401":          unauthorized,
		"context cancelled": context.Canceled,
	} {
		t.Run(name, func(t *testing.T) {
			if !core.IsExpectedCLIError(typed) {
				t.Fatalf("precondition: %v should already be classified expected", name)
			}
			if got := classifyDeleteResponseError(typed); got != typed {
				t.Errorf("typed error should be returned unchanged, got %v", got)
			}
		})
	}
}

func TestClassifyDeleteResponseErrorNilIsPassthrough(t *testing.T) {
	if got := classifyDeleteResponseError(nil); got != nil {
		t.Errorf("nil should pass through, got %v", got)
	}
}

// TestDeleteResponseParseErrorUnclassifiedIsReported is the guard: without the
// helper, a bare executor parse error is classified internal and therefore
// reported to Sentry. If this ever starts returning true the helper is no
// longer load-bearing.
func TestDeleteResponseParseErrorUnclassifiedIsReported(t *testing.T) {
	raw := fmt.Errorf("error parsing response json: %w", errors.New("unexpected end of JSON input"))
	if core.IsExpectedCLIError(raw) {
		t.Fatal("bare SDK parse error should be unclassified (reported) without classifyDeleteResponseError")
	}
}
