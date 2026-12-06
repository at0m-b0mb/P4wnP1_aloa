//go:build linux
// +build linux

package service

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mame82/P4wnP1_aloa/service/auth"
)

// deadlineRig serves the real auth and JSON API handlers behind the same
// top-level wrapping StartRpcServerAndWeb uses -- withRequestReadDeadline
// outermost, then RecoverHandler -- on a real TCP listener, because a read
// deadline is a property of a socket and a recorder has none.
type deadlineRig struct {
	addr  string
	token string
	svc   *Service
}

func newDeadlineRig(t *testing.T, preAuth, authedBody time.Duration) *deadlineRig {
	t.Helper()
	oldPre, oldBody := requestReadTimeout, authedBodyReadTimeout
	requestReadTimeout, authedBodyReadTimeout = preAuth, authedBody
	t.Cleanup(func() { requestReadTimeout, authedBodyReadTimeout = oldPre, oldBody })

	store, err := auth.NewStore(filepath.Join(t.TempDir(), "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	const user, pass = "admin", "correct-horse-battery-staple"
	if err := store.SetPassword(user, pass); err != nil {
		t.Fatal(err)
	}
	mgr := auth.NewManager(store, auth.NewSessions(), time.Hour)
	t.Cleanup(mgr.Close)
	sess, err := mgr.Login(context.Background(), user, pass)
	if err != nil {
		t.Fatal(err)
	}

	svc := &Service{SubSysEvent: NewEventManager(20)}
	svc.SubSysEvent.Start()
	api, err := NewAPIHandler(&server{rootSvc: svc}, mgr)
	if err != nil {
		t.Fatal(err)
	}
	authH := GuardBrowserOrigin(auth.HTTPHandler(mgr))
	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, auth.HTTPPrefix):
			authH.ServeHTTP(w, r)
		case strings.HasPrefix(r.URL.Path, APIPrefix):
			api.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	ts := httptest.NewUnstartedServer(withRequestReadDeadline(RecoverHandler(root)))
	ts.Config.ReadHeaderTimeout = 5 * time.Second
	ts.Config.IdleTimeout = 120 * time.Second
	ts.Start()
	t.Cleanup(ts.Close)
	return &deadlineRig{addr: ts.Listener.Addr().String(), token: sess.Token, svc: svc}
}

func (rig *deadlineRig) dial(t *testing.T) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", rig.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// sendHead writes a request line and headers, announcing a body of n bytes
// that the caller then sends (or does not).
func sendHead(t *testing.T, c net.Conn, method, path, token string, n int) {
	t.Helper()
	h := fmt.Sprintf("%s %s HTTP/1.1\r\nHost: 172.16.0.1:8000\r\nContent-Type: application/json\r\n", method, path)
	if token != "" {
		h += "Authorization: Bearer " + token + "\r\n"
	}
	if n >= 0 {
		h += fmt.Sprintf("Content-Length: %d\r\n", n)
	}
	if _, err := io.WriteString(c, h+"\r\n"); err != nil {
		t.Fatal(err)
	}
}

// closedWithin reports whether the server closes c within d. Anything still
// unread (a response) is consumed on the way.
func closedWithin(c net.Conn, d time.Duration) (bool, error) {
	_ = c.SetReadDeadline(time.Now().Add(d))
	_, err := io.Copy(io.Discard, c)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return false, nil
	}
	return true, err
}

// The finding: a peer that announces a body and never sends it held a socket
// and a goroutine forever. The unauthenticated request is answered 401 and
// then net/http drains the body -- with no deadline, before this.
func TestStalledBodyIsCutOffBeforeAuth(t *testing.T) {
	rig := newDeadlineRig(t, 300*time.Millisecond, 2*time.Minute)
	c := rig.dial(t)
	start := time.Now()
	sendHead(t, c, http.MethodPost, "/api/v1/rpc/EchoRequest", "", 1000)
	closed, err := closedWithin(c, 5*time.Second)
	if !closed {
		t.Fatal("a stalled unauthenticated body still held the connection after 5s")
	}
	t.Logf("closed after %v (%v)", time.Since(start).Round(time.Millisecond), err)

	// Same, with headers only and nothing after them on a GET: also bounded.
	c2 := rig.dial(t)
	sendHead(t, c2, http.MethodGet, "/api/v1/events", "", 50)
	if closed, _ := closedWithin(c2, 5*time.Second); !closed {
		t.Fatal("a stalled unauthenticated GET still held the connection after 5s")
	}
}

// The negative control: the same stall against a deadline too long to reach
// is still holding the connection, so the test above measures the deadline
// and not something else closing the socket.
func TestStalledBodyNegativeControl(t *testing.T) {
	rig := newDeadlineRig(t, time.Hour, time.Hour)
	c := rig.dial(t)
	sendHead(t, c, http.MethodPost, "/api/v1/rpc/EchoRequest", "", 1000)
	if closed, err := closedWithin(c, 1500*time.Millisecond); closed {
		t.Fatalf("the connection closed without a deadline to close it (%v): the test above proves nothing", err)
	}
}

// The login route reads its body before any password is checked. Its
// deadline used to be cleared once the JSON object was parsed, so a valid
// object followed by a body that never finished held the socket forever while
// net/http drained it. decodeLimited's own deadline (15s, a constant in the
// auth package) now stays in force.
func TestLoginBodyTrickleIsCutOff(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the auth package's 15s body deadline")
	}
	rig := newDeadlineRig(t, 300*time.Millisecond, 2*time.Minute)
	c := rig.dial(t)
	obj := `{"username":"admin","password":"wrong"}`
	sendHead(t, c, http.MethodPost, "/api/auth/login", "", len(obj)+64)
	if _, err := io.WriteString(c, obj); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	closed, _ := closedWithin(c, 25*time.Second)
	if !closed {
		t.Fatal("a login body that never finished still held the connection after 25s")
	}
	t.Logf("closed after %v", time.Since(start).Round(time.Millisecond))
}

// An authenticated RPC body may take longer than the pre-auth deadline, up to
// authedBodyReadTimeout -- and no longer.
func TestAuthenticatedRPCBodyGetsLonger(t *testing.T) {
	rig := newDeadlineRig(t, 300*time.Millisecond, 3*time.Second)

	// Slow but within the authenticated allowance: answered.
	c := rig.dial(t)
	body := `{"msg":"hello"}`
	sendHead(t, c, http.MethodPost, "/api/v1/rpc/EchoRequest", rig.token, len(body))
	for i := 0; i < len(body); i++ {
		time.Sleep(60 * time.Millisecond) // ~0.9s in all, three times the pre-auth deadline
		if _, err := c.Write([]byte{body[i]}); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(got), "hello") {
		t.Fatalf("slow authenticated body -> %d %s", resp.StatusCode, got)
	}

	// Stalled past it: cut off.
	c2 := rig.dial(t)
	sendHead(t, c2, http.MethodPost, "/api/v1/rpc/EchoRequest", rig.token, 1000)
	start := time.Now()
	if closed, _ := closedWithin(c2, 10*time.Second); !closed {
		t.Fatal("a stalled authenticated body held the connection past authedBodyReadTimeout")
	}
	if el := time.Since(start); el < 2*time.Second {
		t.Errorf("an authenticated body was cut after %v, before its %v allowance", el, authedBodyReadTimeout)
	}
}

// The event stream lives as long as the console tab. Once it has
// authenticated, the pre-auth deadline must not cut it: an expired read
// deadline cancels the request's context, which ends EventListen.
func TestAuthenticatedEventStreamOutlivesTheDeadline(t *testing.T) {
	rig := newDeadlineRig(t, 300*time.Millisecond, 2*time.Minute)
	c := rig.dial(t)
	sendHead(t, c, http.MethodGet, "/api/v1/events", rig.token, -1)
	br := bufio.NewReader(c)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events -> %d", resp.StatusCode)
	}

	// Well past the pre-auth deadline, an event must still arrive.
	time.Sleep(1200 * time.Millisecond)
	rig.svc.SubSysEvent.Emit(ConstructEventLog("conn-limits-test", LOG_LEVEL_INFORMATION, "still-here"))
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 4096)
	var seen strings.Builder
	for !strings.Contains(seen.String(), "still-here") {
		n, err := resp.Body.Read(buf)
		seen.Write(buf[:n])
		if err != nil {
			t.Fatalf("the event stream ended %v after open (%v); got %q", 1200*time.Millisecond, err, seen.String())
		}
	}
}
