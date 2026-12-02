package graph

// Microsoft Graph throttling (HTTP 429, or 503 with Retry-After). When it
// happens, background work (thumbnails, prefetching, kept-folder downloads)
// checks Throttled() and backs off, so onedriver stops adding to the load.

import (
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

const defaultThrottleWait = 60 * time.Second

var (
	throttleM      sync.Mutex
	throttledUntil time.Time
)

// ErrThrottled is returned (wrapped) for throttled requests.
var ErrThrottled = errors.New("throttled by OneDrive")

// noteThrottle records a throttling response. Returns true if it was one.
func noteThrottle(resp *http.Response) bool {
	if resp.StatusCode != http.StatusTooManyRequests &&
		!(resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get("Retry-After") != "") {
		return false
	}
	wait := defaultThrottleWait
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
		wait = time.Duration(s) * time.Second
	}
	throttleM.Lock()
	until := time.Now().Add(wait)
	if until.After(throttledUntil) {
		throttledUntil = until
	}
	throttleM.Unlock()
	log.Warn().Dur("wait", wait).Msg("OneDrive is throttling requests, pausing background work.")
	return true
}

// Throttled reports whether OneDrive asked us to back off and the wait
// hasn't passed yet.
func Throttled() bool {
	return ThrottleRemaining() > 0
}

// ThrottleRemaining is how long to keep backing off.
func ThrottleRemaining() time.Duration {
	throttleM.Lock()
	defer throttleM.Unlock()
	return time.Until(throttledUntil)
}

// IsThrottled reports whether err came from a throttled request.
func IsThrottled(err error) bool {
	return errors.Is(err, ErrThrottled)
}
