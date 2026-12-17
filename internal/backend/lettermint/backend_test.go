package lettermint

import (
	"errors"
	"testing"

	"github.com/wetransform-os/smtp-bridge/internal/bridge"
	"github.com/wetransform-os/smtp-bridge/internal/config"
)

func TestAuthenticate(t *testing.T) {
	b := New(config.LettermintConfig{}, nil)
	if b.Name() != "lettermint" {
		t.Fatalf("name %q", b.Name())
	}
	if l := b.Limits(); l.MaxRecipients != 50 || l.MaxMessageBytes != 41943040 {
		t.Fatalf("limits %+v", l)
	}
	for _, user := range []string{"lettermint", "LetterMint"} {
		cred, err := b.Authenticate(user, "lm_abcDEF123")
		if err != nil {
			t.Fatalf("%s: %v", user, err)
		}
		if cred.Fingerprint() != bridge.Fingerprint("lm_abcDEF123") {
			t.Fatalf("fingerprint %q", cred.Fingerprint())
		}
	}
	bad := [][2]string{
		{"other", "lm_abc"}, {"lettermint", "abc"}, {"lettermint", "lm_"},
		{"lettermint", "lm_team_abc"}, {"lettermint", "lm_abc-def"}, {"lettermint", "lm_a b"},
	}
	for _, c := range bad {
		if _, err := b.Authenticate(c[0], c[1]); !errors.Is(err, bridge.ErrBadCredentials) {
			t.Errorf("%v: err %v", c, err)
		}
	}
}
