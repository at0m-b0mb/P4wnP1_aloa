package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mame82/P4wnP1_aloa/oled"
	"github.com/mame82/P4wnP1_aloa/service/auth"
)

// fakePanel stands in for the daemon's socket.
func fakePanel(t *testing.T, frame []byte, text string, withheld bool) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "p4svc")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "p.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close(); os.RemoveAll(dir) })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 128)
				n, _ := c.Read(buf)
				cmd := strings.TrimSpace(string(buf[:n]))
				switch {
				case withheld:
					c.Write([]byte("NO this screen is not mirrored\n"))
				case cmd == "FRAME":
					c.Write([]byte("OK " + itoa(len(frame)) + "\n"))
					c.Write(frame)
				case cmd == "TEXT":
					c.Write([]byte("OK " + itoa(len(text)) + "\n"))
					c.Write([]byte(text))
				case strings.HasPrefix(cmd, "PRESS "):
					c.Write([]byte("OK\n"))
				default:
					c.Write([]byte("ERR unknown command\n"))
				}
			}(c)
		}
	}()
	return sock
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func withPanelSocket(t *testing.T, sock string) {
	t.Helper()
	old, oldGlob := panelSocket, lcdPanelGlob
	panelSocket = sock
	lcdPanelGlob = "/tmp/no-lcd-panel-here-7c1e/*.sock"
	t.Cleanup(func() { panelSocket, lcdPanelGlob = old, oldGlob })
}

// fakeLCD stands in for the CardputerZero panel's socket. Every command it
// receives is sent on the returned channel, so a test can prove a refused
// request never reached the panel.
func fakeLCD(t *testing.T, screen []byte, withheld bool) (string, chan string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "p4lcd")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "mirror.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close(); os.RemoveAll(dir) })
	got := make(chan string, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 128)
				n, _ := c.Read(buf)
				cmd := strings.TrimSpace(string(buf[:n]))
				got <- cmd
				switch {
				case cmd == "SCREEN" && withheld:
					c.Write([]byte("NO the first-run walkthrough is showing the admin password\n"))
				case cmd == "SCREEN":
					c.Write([]byte("OK " + itoa(len(screen)) + "\n"))
					c.Write(screen)
				case cmd == "INFO":
					j := `{"kind":"lcd","width":320,"height":170}`
					c.Write([]byte("OK " + itoa(len(j)) + "\n" + j))
				case strings.HasPrefix(cmd, "KEY "):
					c.Write([]byte("OK\n"))
				default:
					c.Write([]byte("ERR unknown command\n"))
				}
			}(c)
		}
	}()
	return sock, got
}

// withLCD makes the fake the only panel: no OLED daemon, and the glob pointing
// at it. The uid floor is lowered because the test runs as root. A panel
// process is faked as running under the test's own uid (findPanel requires
// one), and the first-boot credential handoff is pointed at nothing.
func withLCD(t *testing.T, sock string) {
	t.Helper()
	old, oldGlob, oldMin := panelSocket, lcdPanelGlob, lcdPanelMinUID
	panelSocket = "/tmp/definitely-not-a-socket-9f3a"
	lcdPanelGlob = sock
	lcdPanelMinUID = 0
	t.Cleanup(func() { panelSocket, lcdPanelGlob, lcdPanelMinUID = old, oldGlob, oldMin })
	withPanelProcesses(t, fakeProc{uid: uint32(os.Geteuid()), exe: "/usr/bin/p4wnp1_panel"})
	withFirstbootCreds(t, false)
}

// fakeProc is one process in a fake /proc.
type fakeProc struct {
	uid uint32
	exe string
}

// withPanelProcesses points findPanel at a fake /proc holding procs, and
// sets the panel executable to /usr/bin/p4wnp1_panel.
func withPanelProcesses(t *testing.T, procs ...fakeProc) {
	t.Helper()
	root := t.TempDir()
	for i, p := range procs {
		dir := filepath.Join(root, itoa(1000+i))
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(p.exe, filepath.Join(dir, "exe")); err != nil {
			t.Fatal(err)
		}
		u := itoa(int(p.uid))
		status := "Name:\tp4wnp1_panel\nUid:\t" + u + "\t" + u + "\t" + u + "\t" + u + "\nGid:\t0\t0\t0\t0\n"
		if err := os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0644); err != nil {
			t.Fatal(err)
		}
	}
	// Not a process: must be skipped, not trip the scan.
	if err := os.Mkdir(filepath.Join(root, "self-not-a-pid"), 0755); err != nil {
		t.Fatal(err)
	}
	oldRoot, oldExe := lcdProcRoot, lcdPanelExe
	lcdProcRoot, lcdPanelExe = root, "/usr/bin/p4wnp1_panel"
	t.Cleanup(func() { lcdProcRoot, lcdPanelExe = oldRoot, oldExe })
}

// withFirstbootCreds points the first-boot credential handoff at a temporary
// path, present or not.
func withFirstbootCreds(t *testing.T, present bool) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "firstboot-creds")
	if present {
		if err := os.WriteFile(p, []byte("WebPass=not-a-real-password\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	old := lcdFirstbootCredsPath
	lcdFirstbootCredsPath = p
	t.Cleanup(func() { lcdFirstbootCredsPath = old })
	return p
}

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 320, 170))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func drain(ch chan string) []string {
	var out []string
	for {
		select {
		case c := <-ch:
			out = append(out, c)
		case <-time.After(150 * time.Millisecond):
			return out
		}
	}
}

// The CardputerZero's Panel page: before this it said "no panel" while the
// device's own screen was running.
func TestLCDPanelRoutes(t *testing.T) {
	a, authed := panelHandler(t)
	shot := tinyPNG(t)

	t.Run("info says lcd and its size", func(t *testing.T) {
		sock, _ := fakeLCD(t, shot, false)
		withLCD(t, sock)
		w := httptest.NewRecorder()
		a.handlePanelInfo(w, authed(http.MethodGet, "/panel/info", ""))
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"kind":"lcd"`) ||
			!strings.Contains(w.Body.String(), `"width":320`) {
			t.Fatalf("code %d body %s", w.Code, w.Body.String())
		}
	})

	t.Run("image is the panel's PNG", func(t *testing.T) {
		sock, _ := fakeLCD(t, shot, false)
		withLCD(t, sock)
		w := httptest.NewRecorder()
		a.handlePanelImage(w, authed(http.MethodGet, "/panel.png", ""))
		if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
			t.Fatalf("code %d ct %q", w.Code, w.Header().Get("Content-Type"))
		}
		img, err := png.Decode(bytes.NewReader(w.Body.Bytes()))
		if err != nil || img.Bounds().Dx() != 320 || img.Bounds().Dy() != 170 {
			t.Fatalf("not the 320x170 frame: %v", err)
		}
	})

	t.Run("a non-PNG answer is not served as an image", func(t *testing.T) {
		sock, _ := fakeLCD(t, []byte("<script>alert(1)</script>"), false)
		withLCD(t, sock)
		w := httptest.NewRecorder()
		a.handlePanelImage(w, authed(http.MethodGet, "/panel.png", ""))
		if w.Code != http.StatusBadGateway {
			t.Fatalf("non-PNG -> %d, want 502", w.Code)
		}
	})

	t.Run("keys go through; bad names never reach the panel", func(t *testing.T) {
		sock, got := fakeLCD(t, shot, false)
		withLCD(t, sock)
		for _, k := range []string{"q", "enter", "esc", "tab", "up", "5"} {
			w := httptest.NewRecorder()
			a.handlePanelPress(w, authed(http.MethodPost, "/panel/press", `{"key":"`+k+`"}`))
			if w.Code != 200 {
				t.Errorf("key %s -> %d %s", k, w.Code, w.Body.String())
			}
		}
		sent := drain(got)
		if len(sent) != 6 || sent[0] != "KEY q" {
			t.Errorf("panel received %q", sent)
		}
		for _, bad := range []string{"shutdown", "", " ", "ab", "\u00e9", "q\nSCREEN"} {
			w := httptest.NewRecorder()
			body, _ := json.Marshal(map[string]string{"key": bad})
			a.handlePanelPress(w, authed(http.MethodPost, "/panel/press", string(body)))
			if w.Code != http.StatusBadRequest {
				t.Errorf("key %q -> %d, want 400", bad, w.Code)
			}
		}
		if leaked := drain(got); len(leaked) != 0 {
			t.Errorf("refused keys reached the panel: %q", leaked)
		}
	})

	t.Run("withheld is 409 and leaks nothing", func(t *testing.T) {
		sock, _ := fakeLCD(t, shot, true)
		withLCD(t, sock)
		w := httptest.NewRecorder()
		a.handlePanelImage(w, authed(http.MethodGet, "/panel.png", ""))
		if w.Code != http.StatusConflict {
			t.Fatalf("withheld -> %d, want 409", w.Code)
		}
	})

	t.Run("no text view", func(t *testing.T) {
		sock, _ := fakeLCD(t, shot, false)
		withLCD(t, sock)
		w := httptest.NewRecorder()
		a.handlePanelText(w, authed(http.MethodGet, "/panel.txt", ""))
		if w.Code != http.StatusNotFound {
			t.Fatalf("text on lcd -> %d, want 404", w.Code)
		}
	})

	t.Run("routes need a login", func(t *testing.T) {
		sock, got := fakeLCD(t, shot, false)
		withLCD(t, sock)
		for _, c := range []struct {
			fn     func(http.ResponseWriter, *http.Request)
			method string
			body   string
		}{
			{a.handlePanelImage, http.MethodGet, ""},
			{a.handlePanelInfo, http.MethodGet, ""},
			{a.handlePanelPress, http.MethodPost, `{"key":"enter"}`},
		} {
			var r *http.Request
			if c.body == "" {
				r = httptest.NewRequest(c.method, "/x", nil)
			} else {
				r = httptest.NewRequest(c.method, "/x", strings.NewReader(c.body))
			}
			r.Host = "172.16.0.1:8000"
			w := httptest.NewRecorder()
			c.fn(w, r)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("unauthenticated -> %d, want 401", w.Code)
			}
		}
		if leaked := drain(got); len(leaked) != 0 {
			t.Errorf("an unauthenticated request reached the panel: %q", leaked)
		}
	})

	t.Run("no panel at all is kind none", func(t *testing.T) {
		withPanelSocket(t, "/tmp/definitely-not-a-socket-9f3a")
		w := httptest.NewRecorder()
		a.handlePanelInfo(w, authed(http.MethodGet, "/panel/info", ""))
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"kind":"none"`) {
			t.Fatalf("code %d body %s", w.Code, w.Body.String())
		}
	})
}

// A socket is only trusted as the panel when its owner is a login user and,
// under /run/user/<uid>, the user whose directory it is in.
func TestFindPanelOwnership(t *testing.T) {
	sock, _ := fakeLCD(t, nil, false)
	old, oldGlob, oldMin := panelSocket, lcdPanelGlob, lcdPanelMinUID
	t.Cleanup(func() { panelSocket, lcdPanelGlob, lcdPanelMinUID = old, oldGlob, oldMin })
	panelSocket = "/tmp/definitely-not-a-socket-9f3a"
	lcdPanelGlob = sock
	// A panel process for every uid involved, so this test is about the
	// socket's ownership alone.
	withPanelProcesses(t,
		fakeProc{uid: uint32(os.Geteuid()), exe: "/usr/bin/p4wnp1_panel"},
		fakeProc{uid: 4242, exe: "/usr/bin/p4wnp1_panel"})

	lcdPanelMinUID = 1000 // the test runs as root: a root-owned socket is refused
	if got := findPanel(); got.kind != "none" {
		t.Errorf("a socket owned by uid 0 was trusted: %+v", got)
	}

	// Owner and directory disagree: /tmp/.../4242/p4wnp1_panel/mirror.sock
	// owned by root is someone else standing in for user 4242's panel.
	lcdPanelMinUID = 0
	base := t.TempDir()
	dir := filepath.Join(base, "4242", "p4wnp1_panel")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(dir, "mirror.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	lcdPanelGlob = filepath.Join(base, "*", "p4wnp1_panel", "mirror.sock")
	if got := findPanel(); got.kind != "none" {
		t.Errorf("a socket in user 4242's directory owned by another uid was trusted: %+v", got)
	}

	// And the positive control: matching owner is accepted.
	lcdPanelGlob = sock
	if got := findPanel(); got.kind != "lcd" {
		t.Errorf("a valid panel socket was not found: %+v", got)
	}
}

// The framebuffer is in the CONTROLLER's layout -- pages of vertically
// stacked bits -- not raster order. Reading it as rows of pixels produces a
// sheared image that still looks like a screen, which is the kind of wrong
// that survives a glance. So this draws a shape at known coordinates and
// checks those exact pixels come back.
func TestPanelPNGMatchesTheFramebufferLayout(t *testing.T) {
	fb := oled.NewFramebuffer()
	// Three marks at coordinates whose page and bit differ.
	marks := [][2]int{{0, 0}, {5, 9}, {127, 63}}
	for _, m := range marks {
		fb.Set(m[0], m[1], true)
	}

	raw, err := panelPNG(fb.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("the service produced something that is not a PNG: %v", err)
	}
	b := img.Bounds()
	const s = 1
	if b.Dx() != oled.Width*s || b.Dy() != oled.Height*s {
		t.Fatalf("image is %dx%d, want %dx%d", b.Dx(), b.Dy(), oled.Width*s, oled.Height*s)
	}

	lit := func(x, y int) bool {
		r, g, bl, _ := img.At(x*s, y*s).RGBA()
		return r+g+bl > 0x8000
	}
	for _, m := range marks {
		if !lit(m[0], m[1]) {
			t.Errorf("pixel (%d,%d) is set in the framebuffer but dark in the PNG", m[0], m[1])
		}
	}
	// And the pixels either side of a mark must NOT be lit, which is what
	// catches a shear: a wrong layout lights something, just not this.
	for _, m := range [][2]int{{1, 0}, {5, 10}, {126, 63}} {
		if lit(m[0], m[1]) {
			t.Errorf("pixel (%d,%d) is clear in the framebuffer but lit in the PNG", m[0], m[1])
		}
	}

	if _, err := panelPNG([]byte{1, 2, 3}); err == nil {
		t.Error("a short framebuffer was accepted")
	}
}

// panelHandler returns an apiHandler with a real auth manager, and a request
// factory that carries a valid token.
//
// The previous version of this file did neither. It built `&apiHandler{}`
// with no auth manager and asserted the handlers answered 200 to a request
// with no token -- so the test did not merely miss the fact that these three
// routes had no authentication, it pinned that behaviour down as correct.
// Every run went green while /api/v1/panel.png served the device's screen,
// and /api/v1/panel/press let anyone who could reach port 8000 press its
// buttons, to the whole network.
func panelHandler(t *testing.T) (*apiHandler, func(method, path, body string) *http.Request) {
	t.Helper()
	store, err := auth.NewStore(filepath.Join(t.TempDir(), "auth.json"))
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	const user, pass = "admin", "correct-horse-battery-staple"
	if err := store.SetPassword(user, pass); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	mgr := auth.NewManager(store, auth.NewSessions(), time.Hour)
	t.Cleanup(mgr.Close)
	sess, err := mgr.Login(context.Background(), user, pass)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	a := &apiHandler{authMgr: mgr}
	authed := func(method, path, body string) *http.Request {
		var r *http.Request
		if body == "" {
			r = httptest.NewRequest(method, path, nil)
		} else {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
		}
		// An IP literal cannot be DNS-rebound, so knownHost accepts it.
		r.Host = "172.16.0.1:8000"
		r.Header.Set(auth.HTTPAuthHeader, "Bearer "+sess.Token)
		return r
	}
	return a, authed
}

// TestPanelRoutesRefuseUnauthenticatedCallers is the test whose absence let
// the hole ship. It is deliberately separate from the behaviour tests: those
// can be rewritten freely, this one states the security property.
func TestPanelRoutesRefuseUnauthenticatedCallers(t *testing.T) {
	fb := oled.NewFramebuffer()
	fb.Text(0, 0, "HELLO")
	a, _ := panelHandler(t)

	for _, c := range []struct {
		name   string
		fn     func(http.ResponseWriter, *http.Request)
		method string
		path   string
		body   string
	}{
		{"panel.png", a.handlePanelImage, http.MethodGet, "/panel.png", ""},
		{"panel.txt", a.handlePanelText, http.MethodGet, "/panel.txt", ""},
		{"panel/press", a.handlePanelPress, http.MethodPost, "/panel/press", `{"button":"key1"}`},
	} {
		t.Run(c.name+" without a token", func(t *testing.T) {
			// A LIVE panel behind it: the refusal must come from the auth
			// check, not from there being nothing to serve. Without this the
			// test would pass against a device with no HAT and prove nothing.
			withPanelSocket(t, fakePanel(t, fb.Bytes(), "HELLO\n", false))
			var r *http.Request
			if c.body == "" {
				r = httptest.NewRequest(c.method, c.path, nil)
			} else {
				r = httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
			}
			r.Host = "172.16.0.1:8000"
			w := httptest.NewRecorder()
			c.fn(w, r)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("%s with no token -> %d, want 401. Body: %s",
					c.name, w.Code, w.Body.String())
			}
			if strings.Contains(w.Body.String(), "HELLO") {
				t.Fatalf("%s leaked panel content to an unauthenticated caller", c.name)
			}
		})

		t.Run(c.name+" with a junk token", func(t *testing.T) {
			withPanelSocket(t, fakePanel(t, fb.Bytes(), "HELLO\n", false))
			var r *http.Request
			if c.body == "" {
				r = httptest.NewRequest(c.method, c.path, nil)
			} else {
				r = httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
			}
			r.Host = "172.16.0.1:8000"
			r.Header.Set(auth.HTTPAuthHeader, "Bearer not-a-real-token")
			w := httptest.NewRecorder()
			c.fn(w, r)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("%s with a junk token -> %d, want 401", c.name, w.Code)
			}
		})
	}
}

func TestPanelRoutes(t *testing.T) {
	fb := oled.NewFramebuffer()
	fb.Text(0, 0, "HELLO")
	a, authed := panelHandler(t)

	t.Run("image", func(t *testing.T) {
		withPanelSocket(t, fakePanel(t, fb.Bytes(), "HELLO\n", false))
		w := httptest.NewRecorder()
		a.handlePanelImage(w, authed(http.MethodGet, "/panel.png", ""))
		if w.Code != 200 {
			t.Fatalf("code %d: %s", w.Code, w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); ct != "image/png" {
			t.Errorf("content type %q", ct)
		}
		if _, err := png.Decode(bytes.NewReader(w.Body.Bytes())); err != nil {
			t.Errorf("body is not a PNG: %v", err)
		}
	})

	t.Run("text", func(t *testing.T) {
		withPanelSocket(t, fakePanel(t, fb.Bytes(), "HELLO\n", false))
		w := httptest.NewRecorder()
		a.handlePanelText(w, authed(http.MethodGet, "/panel.txt", ""))
		if w.Code != 200 || !strings.Contains(w.Body.String(), "HELLO") {
			t.Errorf("code %d body %q", w.Code, w.Body.String())
		}
	})

	t.Run("press", func(t *testing.T) {
		withPanelSocket(t, fakePanel(t, nil, "", false))
		for _, b := range []string{"up", "key1", "press"} {
			w := httptest.NewRecorder()
			r := authed(http.MethodPost, "/panel/press", `{"button":"`+b+`"}`)
			a.handlePanelPress(w, r)
			if w.Code != 200 {
				t.Errorf("press %s -> %d %s", b, w.Code, w.Body.String())
			}
		}
		// A nonsense button must be refused BY THE SERVICE, so the error
		// names the real problem instead of whatever the socket says.
		w := httptest.NewRecorder()
		a.handlePanelPress(w, authed(http.MethodPost, "/panel/press", `{"button":"banana"}`))
		if w.Code != http.StatusBadRequest {
			t.Errorf("a nonsense button -> %d, want 400", w.Code)
		}
	})

	// A withheld screen is 409 CONFLICT, not 500. Nothing is broken; the
	// device is declining, and the console has to be able to tell those
	// apart to say something true to the operator.
	t.Run("withheld", func(t *testing.T) {
		withPanelSocket(t, fakePanel(t, fb.Bytes(), "secret", true))
		for _, h := range []struct {
			name string
			fn   func(http.ResponseWriter, *http.Request)
			req  *http.Request
		}{
			{"image", a.handlePanelImage, authed(http.MethodGet, "/panel.png", "")},
			{"text", a.handlePanelText, authed(http.MethodGet, "/panel.txt", "")},
		} {
			w := httptest.NewRecorder()
			h.fn(w, h.req)
			if w.Code != http.StatusConflict {
				t.Errorf("%s while withheld -> %d, want 409", h.name, w.Code)
			}
			if strings.Contains(w.Body.String(), "secret") {
				t.Errorf("%s leaked the withheld content", h.name)
			}
		}
	})

	// No daemon at all is the ordinary case on a plain image.
	t.Run("no daemon", func(t *testing.T) {
		withPanelSocket(t, "/tmp/definitely-not-a-socket-9f3a")
		w := httptest.NewRecorder()
		a.handlePanelImage(w, authed(http.MethodGet, "/panel.png", ""))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("no daemon -> %d, want 503", w.Code)
		}
	})
}

// The console names the device from /panel/info. A CardputerZero is known by
// its panel app being installed, even while the app is closed (no socket).
func TestPanelInfoNamesTheDevice(t *testing.T) {
	old := cardputerPanelBinary
	defer func() { cardputerPanelBinary = old }()

	dir := t.TempDir()
	bin := filepath.Join(dir, "p4wnp1_panel")
	cardputerPanelBinary = bin
	if got := deviceKind(panelTarget{}); got != "" {
		t.Fatalf("no panel app installed: device = %q, want empty", got)
	}
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := deviceKind(panelTarget{}); got != "cardputerzero" {
		t.Fatalf("panel app installed, app closed: device = %q, want cardputerzero", got)
	}
	cardputerPanelBinary = filepath.Join(dir, "absent")
	if got := deviceKind(panelTarget{kind: "lcd"}); got != "cardputerzero" {
		t.Fatalf("lcd socket answering: device = %q, want cardputerzero", got)
	}
	// A directory of that name is not the app.
	if err := os.Mkdir(cardputerPanelBinary, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := deviceKind(panelTarget{}); got != "" {
		t.Fatalf("a directory at the app path: device = %q, want empty", got)
	}
}

// rawPanel is a socket that answers every connection with fn, for the
// failure cases the well-behaved fakes above never produce.
func rawPanel(t *testing.T, fn func(c net.Conn)) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "p4raw")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "p.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close(); os.RemoveAll(dir) })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 128)
				_, _ = c.Read(buf)
				fn(c)
			}(c)
		}
	}()
	return sock
}

// The console reads 503 as "the panel app is not running" and drops to slow
// polling, so 503 must mean exactly that. A panel that is there but answers
// badly is 502, one that is too slow is 504, and a withheld screen stays 409.
func TestPanelFailureStatusCodes(t *testing.T) {
	a, authed := panelHandler(t)
	for _, c := range []struct {
		name string
		sock func(t *testing.T) string
		want int
	}{
		{"no daemon", func(t *testing.T) string { return "/tmp/definitely-not-a-socket-9f3a" }, http.StatusServiceUnavailable},
		{"panel says ERR", func(t *testing.T) string {
			return rawPanel(t, func(c net.Conn) { c.Write([]byte("ERR busy\n")) })
		}, http.StatusBadGateway},
		{"bad length", func(t *testing.T) string {
			return rawPanel(t, func(c net.Conn) { c.Write([]byte("OK 99999999999\n")) })
		}, http.StatusBadGateway},
		{"hangs up without answering", func(t *testing.T) string {
			return rawPanel(t, func(c net.Conn) {})
		}, http.StatusBadGateway},
		{"never answers", func(t *testing.T) string {
			return rawPanel(t, func(c net.Conn) { time.Sleep(panelDialTimeout + time.Second) })
		}, http.StatusGatewayTimeout},
		{"withheld", func(t *testing.T) string {
			return rawPanel(t, func(c net.Conn) { c.Write([]byte("NO secret on screen\n")) })
		}, http.StatusConflict},
	} {
		t.Run(c.name, func(t *testing.T) {
			withPanelSocket(t, c.sock(t))
			w := httptest.NewRecorder()
			a.handlePanelText(w, authed(http.MethodGet, "/panel.txt", ""))
			if w.Code != c.want {
				t.Errorf("-> %d %s, want %d", w.Code, w.Body.String(), c.want)
			}
		})
	}
}

// A socket that streams bytes with no newline must not make the engine
// buffer them: the status line is capped and the answer refused.
func TestPanelStatusLineIsBounded(t *testing.T) {
	sent := make(chan int64, 1)
	sock := rawPanel(t, func(c net.Conn) {
		chunk := bytes.Repeat([]byte("A"), 64<<10)
		var n int64
		_ = c.SetWriteDeadline(time.Now().Add(3 * time.Second))
		for {
			k, err := c.Write(chunk)
			n += int64(k)
			if err != nil {
				break
			}
		}
		sent <- n
	})
	_, err := panelAskAt(context.Background(), sock, "TEXT")
	var bad errPanelBad
	if !errors.As(err, &bad) {
		t.Fatalf("endless status line -> %v, want errPanelBad", err)
	}
	// The writer stops once the socket buffer fills, because nobody reads
	// past the cap. Megabytes here would mean the engine kept reading.
	if n := <-sent; n > 4<<20 {
		t.Errorf("the engine read %d bytes of an endless status line", n)
	}
}

// A browser that gives up must free the panel's one connection at once, not
// after panelDialTimeout.
func TestPanelAskHonoursCancellation(t *testing.T) {
	sock := rawPanel(t, func(c net.Conn) { time.Sleep(panelDialTimeout + time.Second) })
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err := panelAskAt(ctx, sock, "TEXT")
	if err == nil {
		t.Fatal("a cancelled ask succeeded")
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("cancelled ask held the connection for %v", took)
	}
}
