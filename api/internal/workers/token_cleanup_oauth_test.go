package workers

import (
	"context"
	"errors"
	"testing"

	"github.com/rs/zerolog"
)

// The OAuth server's cleanup steps plug into token.cleanup as CleanupFuncs;
// one failing step does not stop the others (the SQL itself is covered by the
// DB-backed repository tests).
func TestTokenCleanupTask_OAuthStores(t *testing.T) {
	var order []string
	step := func(name string, n int64, err error) CleanupFunc {
		return func(context.Context) (int64, error) {
			order = append(order, name)
			return n, err
		}
	}
	task := NewTokenCleanupTask(zerolog.Nop(),
		TokenStore{Name: "oauth_tokens", Repo: step("tokens", 3, nil)},
		TokenStore{Name: "oauth_codes", Repo: step("codes", 0, errors.New("boom"))},
		TokenStore{Name: "oauth_sessions", Repo: step("sessions", 1, nil)},
		TokenStore{Name: "oauth_grants", Repo: step("grants", 1, nil)},
		TokenStore{Name: "oauth_dynamic_clients", Repo: step("clients", 2, nil)},
	)
	err := task.Run(context.Background())
	if err == nil || len(order) != 5 || order[0] != "tokens" || order[4] != "clients" {
		t.Fatalf("err=%v order=%v", err, order)
	}
}
