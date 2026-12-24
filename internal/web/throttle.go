package web

import (
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	throttleWindow  = 5 * time.Minute
	maxUserFailures = 5      // per username and client address in one window
	maxIPFailures   = 30     // per client address in one window
	maxThrottleKeys = 10_000 // beyond this an arbitrary counter is dropped
)

// throttle counts failed password checks in memory. No counter is per username alone, so one client
// cannot lock an account out for others. The zero value is ready to use.
type throttle struct {
	mu     sync.Mutex
	counts map[string]failures
}

type failures struct {
	n     int
	until time.Time // end of the window that the first failure opened
}

// take reserves one password check for username from ip, or returns how long the client has to wait.
// A check counts as failed until succeeded takes it back, so parallel requests cannot overshoot.
func (t *throttle) take(username, ip string, now time.Time) time.Duration {
	key := throttleKey(username, ip)
	t.mu.Lock()
	defer t.mu.Unlock()
	user, addr := t.current(key, now), t.current(ip, now)
	var wait time.Duration
	if user.n >= maxUserFailures {
		wait = user.until.Sub(now)
	}
	if addr.n >= maxIPFailures {
		wait = max(wait, addr.until.Sub(now))
	}
	if wait == 0 {
		t.count(key, user, now)
		t.count(ip, addr, now)
	}
	return wait
}

// succeeded forgets the username's failures from ip and takes back the address's reserved check.
func (t *throttle) succeeded(username, ip string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.counts, throttleKey(username, ip))
	if f, ok := t.counts[ip]; ok {
		if f.n--; f.n > 0 {
			t.counts[ip] = f
		} else {
			delete(t.counts, ip)
		}
	}
}

func (t *throttle) current(key string, now time.Time) failures {
	if f := t.counts[key]; now.Before(f.until) {
		return f
	}
	return failures{}
}

func (t *throttle) count(key string, f failures, now time.Time) {
	if f.n == 0 {
		f.until = now.Add(throttleWindow)
	}
	f.n++
	if t.counts == nil {
		t.counts = map[string]failures{}
	}
	if _, ok := t.counts[key]; !ok && len(t.counts) >= maxThrottleKeys {
		for old := range t.counts {
			delete(t.counts, old)
			break
		}
	}
	t.counts[key] = f
}

// throttleKey bounds the attacker-chosen username: valid ones are at most 64 bytes.
func throttleKey(username, ip string) string { return ip + "\x00" + username[:min(len(username), 65)] }

// tooManyAttempts sets Retry-After for a 429 and returns the message to show with it.
func tooManyAttempts(w http.ResponseWriter, wait time.Duration) string {
	w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
	return fmt.Sprintf("Too many failed attempts. Try again in %d min.", (wait+time.Minute-1)/time.Minute)
}
