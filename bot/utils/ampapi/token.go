package ampapi

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	webPlayerTokenKID  = "WebPlayKid"
	tokenRenewBefore   = 24 * time.Hour
)

var (
	appleMusicIndexJSRe = regexp.MustCompile(`/assets/index[-~.][^"' <>]+\.js`)
	appleMusicJWTRe     = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{20,}`)

	cachedTokenMu sync.Mutex
	cachedToken   string
)

func decodeJWTSegment(token string, index int) ([]byte, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || index < 0 || index > 2 {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[index], "="))
	if err != nil {
		return nil, false
	}
	return raw, true
}

func jwtHeaderKID(token string) string {
	raw, ok := decodeJWTSegment(token, 0)
	if !ok {
		return ""
	}
	var hdr struct {
		KID string `json:"kid"`
	}
	if err := json.Unmarshal(raw, &hdr); err != nil {
		return ""
	}
	return hdr.KID
}

func jwtExpiry(token string) (time.Time, bool) {
	raw, ok := decodeJWTSegment(token, 1)
	if !ok {
		return time.Time{}, false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil || claims.Exp <= 0 {
		return time.Time{}, false
	}
	return time.Unix(claims.Exp, 0), true
}

func isTokenFresh(token string, now time.Time) bool {
	if token == "" {
		return false
	}
	exp, ok := jwtExpiry(token)
	if !ok {
		return false
	}
	return exp.Sub(now) > tokenRenewBefore
}

// extractWebPlayerJWT selects the MusicKit developer token whose JWT header
// carries kid="WebPlayKid". Apple's web player bundle can embed multiple JWTs
// for different clients, so matching only the first "eyJ..." is fragile.
func extractWebPlayerJWT(script string) string {
	matches := appleMusicJWTRe.FindAllString(script, -1)
	for _, candidate := range matches {
		if jwtHeaderKID(candidate) == webPlayerTokenKID {
			return candidate
		}
	}
	return ""
}

func GetToken() (string, error) {
	cachedTokenMu.Lock()
	if isTokenFresh(cachedToken, time.Now()) {
		tok := cachedToken
		cachedTokenMu.Unlock()
		return tok, nil
	}
	cachedTokenMu.Unlock()

	req, err := http.NewRequest("GET", "https://music.apple.com", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", StatusError(resp)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", err
	}

	indexJsUri := appleMusicIndexJSRe.FindString(string(body))
	if indexJsUri == "" {
		return "", errors.New("GetToken: could not find index JS bundle URL in music.apple.com response")
	}

	req, err = http.NewRequest("GET", "https://music.apple.com"+indexJsUri, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")

	resp, err = httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", StatusError(resp)
	}

	body, err = io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return "", err
	}

	token := extractWebPlayerJWT(string(body))
	if token == "" {
		return "", errors.New("GetToken: could not extract WebPlayKid JWT from bundle " + indexJsUri)
	}

	cachedTokenMu.Lock()
	cachedToken = token
	cachedTokenMu.Unlock()

	return token, nil
}
