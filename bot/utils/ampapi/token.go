package ampapi

import (
	"errors"
	"io"
	"net/http"
	"regexp"
)

var (
	appleMusicIndexJSRe = regexp.MustCompile(`/assets/index[-~.][^"' <>]+\.js`)
	appleMusicJWTRe     = regexp.MustCompile(`eyJ([^"'` + "`" + `]+)`)
)

func GetToken() (string, error) {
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

	token := appleMusicJWTRe.FindString(string(body))
	if token == "" {
		return "", errors.New("GetToken: could not extract JWT from bundle " + indexJsUri)
	}

	return token, nil
}
