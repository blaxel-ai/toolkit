package core

import (
	"context"
	"time"

	blaxel "github.com/blaxel-ai/sdk-go"
	"github.com/blaxel-ai/sdk-go/option"
	"github.com/blaxel-ai/toolkit/cli/credstore"
)

// rotationSafeClientOptions refreshes a near-expiry device login under the
// shared config lock, then routes the SDK's own later refreshes through it.
// Without this, two bl processes could redeem the same rotating refresh token.
func rotationSafeClientOptions(workspace string) []option.RequestOption {
	return RotationSafeClientOptions(context.Background(), workspace)
}

// RotationSafeClientOptions is for commands that build their own SDK client
// from the config file. Call it after blaxel.InitializeEnvironment.
func RotationSafeClientOptions(ctx context.Context, workspace string) []option.RequestOption {
	store, err := credstore.Default()
	if err != nil || workspace == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_ = credstore.EnsureFresh(ctx, store, workspace, blaxel.BuildOAuthTokenURL())
	return []option.RequestOption{option.WithHTTPClient(credstore.NewSDKClient(store, workspace))}
}
