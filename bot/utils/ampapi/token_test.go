package ampapi

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"
)

func makeTestJWT(t *testing.T, kid string, exp int64) string {
	t.Helper()
	hb, err := json.Marshal(map[string]any{"alg": "ES256", "kid": kid})
	if err != nil {
		t.Fatal(err)
	}
	pb, err := json.Marshal(map[string]any{"iss": "AMP", "exp": exp})
	if err != nil {
		t.Fatal(err)
	}
	sig := base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	return base64.RawURLEncoding.EncodeToString(hb) + "." +
		base64.RawURLEncoding.EncodeToString(pb) + "." + sig
}

func TestExtractWebPlayerJWT(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	other := makeTestJWT(t, "OtherKid", now.Add(48*time.Hour).Unix())
	web := makeTestJWT(t, "WebPlayKid", now.Add(72*time.Hour).Unix())

	bundle := `const a="` + other + `";const b="` + web + `";`
	if got := extractWebPlayerJWT(bundle); got != web {
		t.Fatalf("extractWebPlayerJWT picked %q, want WebPlayKid token", got)
	}

	if got := extractWebPlayerJWT(`const a="` + other + `";`); got != "" {
		t.Fatalf("expected empty string when WebPlayKid absent, got %q", got)
	}
}

func TestIsTokenFresh(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	fresh := makeTestJWT(t, "WebPlayKid", now.Add(25*time.Hour).Unix())
	expiringSoon := makeTestJWT(t, "WebPlayKid", now.Add(23*time.Hour).Unix())

	if !isTokenFresh(fresh, now) {
		t.Fatal("expected token with 25h remaining to be fresh")
	}
	if isTokenFresh(expiringSoon, now) {
		t.Fatal("expected token with 23h remaining to require renewal")
	}
	if isTokenFresh("not-a-jwt", now) {
		t.Fatal("expected invalid token not to be fresh")
	}
}
