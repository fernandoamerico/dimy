package handlers

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	loginMaxFailures = 10
	loginWindow      = 15 * time.Minute
)

type attempts struct {
	count int
	since time.Time
}

// ponytail: in-memory, per process. Move to the database if Dimy ever runs replicas.
var (
	failuresMu sync.Mutex
	failures   = map[string]*attempts{}
)

// clientIP trusts X-Forwarded-For only when the peer is a local reverse proxy,
// and then only the last hop, which is the one that proxy wrote.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsPrivate() || ip.IsLoopback()) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			hops := strings.Split(xff, ",")
			return strings.TrimSpace(hops[len(hops)-1])
		}
	}
	return host
}

// loginBlocked counts the attempt up front, so parallel requests cannot slip
// past the limit, and reports whether this one is over it.
func loginBlocked(key string) bool {
	failuresMu.Lock()
	defer failuresMu.Unlock()
	now := time.Now()
	for k, a := range failures {
		if now.Sub(a.since) > loginWindow {
			delete(failures, k)
		}
	}
	a := failures[key]
	if a == nil {
		a = &attempts{since: now}
		failures[key] = a
	}
	a.count++
	return a.count > loginMaxFailures
}

func loginSucceeded(key string) {
	failuresMu.Lock()
	defer failuresMu.Unlock()
	delete(failures, key)
}
