package web

import (
	"strconv"
	"testing"
	"time"
)

func TestThrottleManyAddresses(t *testing.T) {
	var th throttle
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range maxUserFailures {
		th.take("admin", "2001:db8::"+strconv.Itoa(i+1), now)
	}
	if th.take("admin", "2001:db8::ffff:9", now) == 0 {
		t.Error("addresses of one /64 are counted apart")
	}
	for i := range maxAccountFailures - maxUserFailures {
		th.take("admin", "10.0.0."+strconv.Itoa(i), now)
	}
	// Over the account's limit an address that has not failed still gets one try.
	if th.take("admin", "10.1.0.1", now) != 0 {
		t.Error("new address locked out")
	}
	if th.take("admin", "10.1.0.1", now) == 0 {
		t.Error("second try allowed over the account limit")
	}

	for i := range maxThrottleKeys {
		th.take("u", "x"+strconv.Itoa(i), now)
	}
	if th.take("admin", "2001:db8::1", now) == 0 {
		t.Error("a counter at its limit was evicted")
	}
}

func TestThrottle(t *testing.T) {
	var th throttle
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fail := func(user, ip string, n int) {
		t.Helper()
		for i := range n {
			if wait := th.take(user, ip, now); wait != 0 {
				t.Fatalf("%s@%s: attempt %d refused for %s", user, ip, i+1, wait)
			}
		}
	}

	fail("admin", "1.1.1.1", maxUserFailures)
	if wait := th.take("admin", "1.1.1.1", now.Add(time.Minute)); wait != throttleWindow-time.Minute {
		t.Errorf("wait = %s, want %s", wait, throttleWindow-time.Minute)
	}
	fail("admin", "2.2.2.2", 1) // another address is not locked out
	fail("alice", "1.1.1.1", 1) // nor another account from the same one

	now = now.Add(throttleWindow)
	fail("admin", "1.1.1.1", maxUserFailures-1)
	fail("admin", "1.1.1.1", 1)
	th.succeeded("admin", "1.1.1.1")
	fail("admin", "1.1.1.1", maxUserFailures) // success reset the username counter

	// The address limit holds across usernames; successful checks do not use it up.
	for range maxIPFailures * 2 {
		fail("bob", "3.3.3.3", 1)
		th.succeeded("bob", "3.3.3.3")
	}
	for i := range maxIPFailures {
		fail("user"+strconv.Itoa(i), "3.3.3.3", 1)
	}
	if th.take("fresh", "3.3.3.3", now) == 0 {
		t.Error("address limit not enforced")
	}

	for i := range maxThrottleKeys {
		th.take("u", strconv.Itoa(i), now)
	}
	if len(th.counts) > maxThrottleKeys {
		t.Errorf("%d counters, want at most %d", len(th.counts), maxThrottleKeys)
	}
}
