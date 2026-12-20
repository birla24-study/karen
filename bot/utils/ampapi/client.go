package ampapi

import (
	"net/http"
	"time"
)

// httpClient bounds all Apple Music API requests so a stalled upstream socket
// cannot hang a rip or status probe indefinitely.
var httpClient = &http.Client{
	Timeout: 30 * time.Second,
}
