package service

import (
	"net/http"
	"time"
)

// Bounding what a peer can hold before it has proved anything.
//
// The HTTP server sets ReadHeaderTimeout and IdleTimeout and nothing else, and
// neither covers the BODY. net/http drains an unread body after the handler
// returns with no deadline of its own, and the auth handler's body read used to
// set a deadline and then clear it again -- so a peer that sent headers and
// then trickled a body, or sent nothing at all, held a socket and a goroutine
// in this root process for as long as it liked. With no limit on connections
// either, enough of those exhaust file descriptors and memory on a 512 MB board
// that is also running hostapd, dnsmasq and the USB gadget.
//
// So every request starts with a read deadline on its connection. It is lifted
// only where a request has authenticated and needs longer: the event stream,
// which lives as long as the console tab, and the RPC route, whose body may be
// a few megabytes over a slow link. A server-wide ReadTimeout would have been
// the blunt version of the same thing; doing it per request is what lets those
// two routes out of it.
//
// What an expired deadline does: a blocked body read fails, and if the handler
// has already consumed the body, net/http's background read fails too and
// CANCELS THE REQUEST CONTEXT. That is the point for an unauthenticated
// request, and the reason the authenticated long-lived routes must lift it.

// requestReadTimeout is how long any request may take to arrive, body
// included, before it has authenticated. A variable so tests can shorten it.
var requestReadTimeout = 15 * time.Second

// authedBodyReadTimeout is how long an authenticated RPC body may take. The
// largest is maxAPIBodyBytes (8 MiB), which at 1 Mbit/s over Bluetooth PAN is
// about 70 seconds.
var authedBodyReadTimeout = 2 * time.Minute

// maxHTTPConns and maxGRPCConns cap simultaneous connections on each listener.
// The console holds a handful (a browser opens at most six per origin, one of
// them the event stream) and the CLI one; 128 is far above that and far below
// what it takes to run a Pi Zero out of descriptors. Past the cap, new
// connections wait in the kernel's accept backlog rather than being served.
const (
	maxHTTPConns = 128
	maxGRPCConns = 128
)

// withRequestReadDeadline puts a read deadline on the connection of every
// request before anything else looks at it.
func withRequestReadDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Not every ResponseWriter can (a test recorder cannot); there is
		// nothing to bound then, so the error is ignored.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(requestReadTimeout))
		next.ServeHTTP(w, r)
	})
}

// liftReadDeadline removes the connection's read deadline. Call it only
// after the request has authenticated.
func liftReadDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
}

// extendReadDeadline moves the connection's read deadline to d from now.
// Call it only after the request has authenticated.
func extendReadDeadline(w http.ResponseWriter, d time.Duration) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(d))
}
