package service

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/marcoshack/taskwondo/internal/model"
)

func TestCheckDecisionUser(t *testing.T) {
	info := &model.AuthInfo{UserID: uuid.New()}
	if err := checkDecisionUser(info, " "+info.UserID.String()+" "); err != nil {
		t.Fatalf("matching user: %v", err)
	}
	for _, shown := range []string{"", "  ", "not-a-uuid"} {
		if err := checkDecisionUser(info, shown); !errors.Is(err, model.ErrValidation) {
			t.Fatalf("%q: %v", shown, err)
		}
	}
	err := checkDecisionUser(info, uuid.NewString())
	if key, _ := model.ErrorKey(err); !errors.Is(err, model.ErrConflict) || key != "oauth_account_changed" {
		t.Fatalf("other user: %v (key %q)", err, key)
	}
}
