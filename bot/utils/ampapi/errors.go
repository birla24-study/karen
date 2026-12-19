package ampapi

import (
	"errors"
	"fmt"
	"net/http"
)

// ErrRateLimited indicates Apple Music API responded with HTTP 429 Too Many Requests.
var ErrRateLimited = errors.New("429 Too Many Requests")

// StatusError converts a non-200 HTTP response into an error, wrapping
// ErrRateLimited for HTTP 429 so callers can detect Apple rate limits reliably.
func StatusError(resp *http.Response) error {
	if resp == nil {
		return errors.New("nil HTTP response")
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		if resp.Status != "" && resp.Status != ErrRateLimited.Error() {
			return fmt.Errorf("%w (%s)", ErrRateLimited, resp.Status)
		}
		return ErrRateLimited
	}
	return errors.New(resp.Status)
}
