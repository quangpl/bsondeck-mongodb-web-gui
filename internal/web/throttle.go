package web

import (
	"fmt"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"
)

const (
	throttleWindow     = 5 * time.Minute
	maxUserFailures    = 5      // per username and client address in one window
	maxIPFailures      = 30     // per client address in one window
	maxAccountFailures = 20     // per username from all addresses, before each address gets one try
	maxThrottleKeys    = 10_000 // beyond this a counter is dropped
)

// throttle counts failed password checks in memory. An IPv6 client is its /64, which is one
// subscriber's to choose addresses from. The count per username alone never refuses an address
// that has not failed yet, so one client cannot lock an account out for others.
// The zero value is ready to use.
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
	ip = throttleAddr(ip)
	key, account := throttleKey(username, ip), throttleKey(username, "")
	t.mu.Lock()
	defer t.mu.Unlock()
	user, addr, all := t.current(key, now), t.current(ip, now), t.current(account, now)
	limit := maxUserFailures
	if all.n >= maxAccountFailures {
		limit = 1
	}
	var wait time.Duration
	if user.n >= limit {
		wait = user.until.Sub(now)
	}
	if addr.n >= maxIPFailures {
		wait = max(wait, addr.until.Sub(now))
	}
	if wait == 0 {
		t.count(key, user, now)
		t.count(ip, addr, now)
		t.count(account, all, now)
	}
	return wait
}

// succeeded forgets the username's failures from ip and takes back the check reserved on the
// address and on the account.
func (t *throttle) succeeded(username, ip string) {
	ip = throttleAddr(ip)
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.counts, throttleKey(username, ip))
	for _, key := range []string{ip, throttleKey(username, "")} {
		if f, ok := t.counts[key]; ok {
			if f.n--; f.n > 0 {
				t.counts[key] = f
			} else {
				delete(t.counts, key)
			}
		}
	}
}

// throttleAddr is what failures from ip count against.
func throttleAddr(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	if a = a.Unmap(); a.Is4() {
		return a.String()
	}
	p, _ := a.WithZone("").Prefix(64)
	return p.String()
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
		t.evict(now)
	}
	t.counts[key] = f
}

// evict drops one counter, preferring one that is over or small: dropping one that has reached a
// limit would hand back the attempts it stands for.
func (t *throttle) evict(now time.Time) {
	var victim string
	for key, f := range t.counts {
		victim = key
		if f.n < maxUserFailures || !now.Before(f.until) {
			break
		}
	}
	delete(t.counts, victim)
}

// throttleKey bounds the attacker-chosen username: valid ones are at most 64 bytes.
// An empty ip is the account's own counter.
func throttleKey(username, ip string) string { return ip + "\x00" + username[:min(len(username), 65)] }

// tooManyAttempts sets Retry-After for a 429 and returns the message to show with it.
func tooManyAttempts(w http.ResponseWriter, wait time.Duration) string {
	w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
	return fmt.Sprintf("Too many failed attempts. Try again in %d min.", (wait+time.Minute-1)/time.Minute)
}
