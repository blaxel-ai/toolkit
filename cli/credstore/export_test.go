package credstore

import (
	"testing"
	"time"
)

// SetRedeemTimeout shortens the token request cap for one test.
func SetRedeemTimeout(t *testing.T, d time.Duration) {
	previous := redeemTimeout
	redeemTimeout = d
	t.Cleanup(func() { redeemTimeout = previous })
}
