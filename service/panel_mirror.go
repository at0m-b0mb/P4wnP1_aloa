package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mame82/P4wnP1_aloa/oled"
)

// Mirroring the OLED panel into the web console.
//
// The panel daemon owns the framebuffer and the buttons and runs as its own
// process, so the service does not render anything here -- it is a proxy. It
// connects to the daemon's unix socket, asks for the current frame, and turns
// 1024 bytes of 1bpp page-layout data into a PNG.
//
// Both routes sit behind the same authentication and the same browser-origin
// guard as every RPC. A session that can reach these can already reboot the
// device through the API, so the reachable surface does not widen -- but the
// panel stops being the control that requires you to be in the room, and
// that is a real change, stated here and in the daemon.
//
// A screen the daemon declares secret -- the first-boot credentials -- is
// refused with 409 rather than served. That exception is the whole reason
// showing a password on the panel is safer than leaving it on the card.

// panelSocket is where the daemon listens. A variable so tests can point it
// at a temporary path.
var panelSocket = oled.MirrorSocket

// panelDialTimeout is short on purpose: the daemon is on the same box, and a
// console view that polls twice a second must fail fast when there is no
// panel rather than queue up.
const panelDialTimeout = 2 * time.Second

// --- which panel is this? ----------------------------------------------------
//
// Two different screens can sit behind the Panel page. The OLED HAT daemon
// (root, 128x64 1bpp, five-way pad and three keys) on the Pi Zero image; and,
// on a CardputerZero, the p4wnp1-panel app (320x170 colour, a keyboard), which
// runs as the logged-in user and so serves its socket from that user's runtime
// directory. Same line protocol, different commands: SCREEN answers a PNG the
// panel encoded itself, KEY takes a key name. Before this, the CardputerZero's
// Panel page only ever said "no panel", while the screen it should have shown
// was right there.

// lcdPanelGlob is where a CardputerZero panel listens. A variable for tests.
var lcdPanelGlob = "/run/user/*/p4wnp1_panel/mirror.sock"

// lcdPanelMinUID: only a socket owned by a login user (the panel never runs as
// root, and a system account has no business answering here). Tests lower it.
var lcdPanelMinUID uint32 = 1000

// lcdPanelExe is the binary a process must be running for its socket to be
// trusted as the CardputerZero panel, and lcdProcRoot is where to look for
// running processes. Variables for tests.
var (
	lcdPanelExe = cardputerPanelBinary
	lcdProcRoot = "/proc"
)

type panelTarget struct {
	kind string // "oled", "lcd" or "none"
	path string
}

// lcdPanelUIDs returns the effective uids of every running process whose
// executable is the panel app. A socket in /run/user/<uid>/ is only the panel
// if a panel process runs as that uid: the ownership checks in findPanel
// stop one user standing in for ANOTHER user's panel, but any login user
// could otherwise bind the path in their own runtime directory and answer
// as the panel -- receiving every key the console sends and choosing what the
// console shows. The service runs as root, so it can read every /proc/<pid>/exe.
//
// An exe that reads "<path> (deleted)" is still accepted: after a package
// upgrade the panel that is running is the binary that USED to be at that
// path, until it restarts, and only root could have put it there.
func lcdPanelUIDs() map[uint32]bool {
	uids := map[uint32]bool{}
	entries, err := os.ReadDir(lcdProcRoot)
	if err != nil {
		return uids
	}
	for _, e := range entries {
		if _, err := strconv.ParseUint(e.Name(), 10, 32); err != nil {
			continue
		}
		dir := filepath.Join(lcdProcRoot, e.Name())
		exe, err := os.Readlink(filepath.Join(dir, "exe"))
		if err != nil || (exe != lcdPanelExe && exe != lcdPanelExe+" (deleted)") {
			continue
		}
		if uid, ok := procEffectiveUID(filepath.Join(dir, "status")); ok {
			uids[uid] = true
		}
	}
	return uids
}

// procEffectiveUID reads the effective uid from a /proc/<pid>/status file:
// the second field of its "Uid:" line (real, effective, saved, filesystem).
func procEffectiveUID(statusPath string) (uint32, bool) {
	b, err := os.ReadFile(statusPath)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "Uid:") {
			continue
		}
		f := strings.Fields(strings.TrimPrefix(line, "Uid:"))
		if len(f) < 2 {
			return 0, false
		}
		uid, err := strconv.ParseUint(f[1], 10, 32)
		if err != nil {
			return 0, false
		}
		return uint32(uid), true
	}
	return 0, false
}

func findPanel() panelTarget {
	if fi, err := os.Stat(panelSocket); err == nil && fi.Mode()&os.ModeSocket != 0 {
		return panelTarget{"oled", panelSocket}
	}
	matches, _ := filepath.Glob(lcdPanelGlob)
	var running map[uint32]bool // scanned once, and only if a socket is there
	for _, m := range matches {
		fi, err := os.Lstat(m)
		if err != nil || fi.Mode()&os.ModeSocket == 0 {
			continue
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || st.Uid < lcdPanelMinUID {
			continue
		}
		// /run/user/<uid>/...: the socket must belong to the user whose
		// runtime directory it is in, so one user cannot stand in for
		// another's panel. (Tests use a path with no uid in it.)
		if uid, err := strconv.ParseUint(filepath.Base(filepath.Dir(filepath.Dir(m))), 10, 32); err == nil && uint32(uid) != st.Uid {
			continue
		}
		// And the panel app itself must be running as that user.
		if running == nil {
			running = lcdPanelUIDs()
		}
		if !running[st.Uid] {
			continue
		}
		return panelTarget{"lcd", m}
	}
	return panelTarget{"none", ""}
}

// lcdFirstbootCredsPath is the first-boot credential handoff. While it exists
// the panel's first-run walkthrough may be showing (or about to show) the
// admin, SSH and Wi-Fi passwords. A variable for tests.
var lcdFirstbootCredsPath = oled.FirstRunFile

// lcdSecretPending reports whether the first-boot credentials have not yet
// been acknowledged and erased. Anything but a clean "does not exist" counts
// as pending: this guards a password, so it fails closed.
func lcdSecretPending() bool {
	_, err := os.Lstat(lcdFirstbootCredsPath)
	return err == nil || !os.IsNotExist(err)
}

// errLCDSecretPending is the engine's own refusal to mirror or drive the
// CardputerZero panel while the first-boot credentials are pending. The OLED
// path has the daemon's secret guard; the LCD path trusted the panel app's
// NO answer and nothing else, and KEY had no guard at all -- so a remote
// session could step the walkthrough onto a password screen. 409 like the
// daemon's own refusal: nothing is broken.
var errLCDSecretPending = errPanelWithheld{"the panel is not mirrored until the first-boot credentials have been acknowledged on the device"}

// lcdKeyName reports whether name is a key the CardputerZero panel takes:
// a named key, or one printable ASCII character. The panel checks again; this
// is so a bad name is a 400 that says so, not whatever the socket answers.
func lcdKeyName(name string) bool {
	switch name {
	case "up", "down", "left", "right", "enter", "esc", "tab", "del", "backspace", "space", "help":
		return true
	}
	return len(name) == 1 && name[0] > 0x20 && name[0] < 0x7f
}

// panelAsk sends one command to the OLED daemon and returns the payload.
func panelAsk(ctx context.Context, cmd string) (payload []byte, err error) {
	return panelAskAt(ctx, panelSocket, cmd)
}

// panelStatusMax caps the status line. Every real answer is a short "OK n",
// "NO why" or "ERR why"; without a cap, a socket that streams bytes and never
// sends a newline makes this root process buffer all of it until it runs out
// of memory. On a CardputerZero the socket lives in a login user's runtime
// directory, so that user (not root) decides what it sends.
const panelStatusMax = 512

// panelPayloadMax caps an "OK n" payload. A 320x170 PNG is far smaller.
const panelPayloadMax = 1 << 20

// panelAskAt sends one command to the panel at path and returns the payload.
//
// The error says which kind of failure it was, because the console acts on
// the status code: errNoPanel (503) means there is no panel to talk to and
// the page backs off; errPanelTimeout (504) and errPanelBad (502) mean a
// panel is there but did not answer properly, which is worth retrying soon.
//
// ctx is the browser's request. The panel serves one connection at a time,
// so a fetch the browser has given up on must let go of it now rather than
// sit there until panelDialTimeout runs out.
func panelAskAt(ctx context.Context, path, cmd string) (payload []byte, err error) {
	ctx, cancel := context.WithTimeout(ctx, panelDialTimeout)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, errNoPanel
	}
	defer c.Close()
	deadline, _ := ctx.Deadline()
	_ = c.SetDeadline(deadline)
	// Cancelling the request moves the deadline to the past, which wakes any
	// blocked read or write at once.
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	if _, err := fmt.Fprintf(c, "%s\n", cmd); err != nil {
		return nil, panelIOErr(err, "the panel did not take the command")
	}
	r := bufio.NewReaderSize(c, panelStatusMax)
	line, err := r.ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		return nil, errPanelBad{"the panel answered with an over-long status line"}
	}
	if err != nil {
		return nil, panelIOErr(err, "no answer from the panel")
	}
	status := strings.TrimSpace(string(line))
	switch {
	case status == "OK":
		return nil, nil
	case strings.HasPrefix(status, "OK "):
		n, convErr := strconv.Atoi(strings.TrimPrefix(status, "OK "))
		if convErr != nil || n < 0 || n > panelPayloadMax {
			return nil, errPanelBad{"the panel answered with a bad length"}
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, panelIOErr(err, "the panel answer was short")
		}
		return buf, nil
	case strings.HasPrefix(status, "NO "):
		return nil, errPanelWithheld{strings.TrimPrefix(status, "NO ")}
	default:
		return nil, errPanelBad{strings.TrimPrefix(status, "ERR ")}
	}
}

// panelIOErr sorts a failed read or write on a connected socket: running out
// of time is a 504, anything else (the panel hung up) is a 502.
func panelIOErr(err error, what string) error {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return errPanelTimeout
	}
	return errPanelBad{what}
}

// errNoPanel: nothing is listening. The ordinary case on a board with no HAT,
// or a CardputerZero with the panel app closed.
var errNoPanel = errors.New("no panel daemon")

// errPanelTimeout: a panel is listening but did not answer in time.
var errPanelTimeout = errors.New("the panel did not answer in time")

// errPanelBad: a panel answered, but with an error or something that does
// not follow the protocol.
type errPanelBad struct{ why string }

func (e errPanelBad) Error() string { return e.why }

// errPanelWithheld is the daemon refusing to mirror what is on screen. A
// distinct type because it is a 409, not a 500: nothing is broken.
type errPanelWithheld struct{ why string }

func (e errPanelWithheld) Error() string { return e.why }

// panelPNG renders the daemon's 1bpp framebuffer.
//
// The buffer is in the CONTROLLER's layout -- Pages rows of Width bytes, each
// byte eight vertically stacked pixels with bit 0 at the top -- not in raster
// order. Reading it as rows of pixels produces a sheared mess that still
// looks plausibly like a screen, which is exactly the kind of wrong that
// survives review.
func panelPNG(buf []byte) ([]byte, error) {
	const w, h = oled.Width, oled.Height
	if len(buf) != w*h/8 {
		return nil, fmt.Errorf("expected %d bytes, got %d", w*h/8, len(buf))
	}
	// 1:1. The obvious thing is to scale up here so the browser gets
	// something bigger than a postage stamp, but a 4x image is sixteen
	// times the pixels to encode, and this encodes on a single-core Pi Zero
	// W every time a browser asks. The console scales it instead, with
	// image-rendering:pixelated, which is both free and sharper than
	// anything a resampler would give you for a 1bpp source.
	const s = 1
	img := image.NewRGBA(image.Rect(0, 0, w*s, h*s))
	// The real panel is a blue-white monochrome OLED on black.
	on := color.RGBA{0x7A, 0xD3, 0xFF, 0xFF}
	off := color.RGBA{0x05, 0x08, 0x0C, 0xFF}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := off
			if buf[(y/8)*w+x]&(1<<uint(y%8)) != 0 {
				c = on
			}
			for dy := 0; dy < s; dy++ {
				for dx := 0; dx < s; dx++ {
					img.Set(x*s+dx, y*s+dy, c)
				}
			}
		}
	}
	// BestSpeed, not BestCompression: this runs on a single-core Pi Zero W
	// and the console asks for a new one twice a second.
	var out bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&out, img); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (a *apiHandler) handlePanelImage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		apiError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	/* Authenticate BEFORE touching the panel.
	 *
	 * This was missing. These three routes shipped with no auth and no
	 * origin guard at all, while every other handler on the same mux called
	 * authenticate() -- and the comment where they are registered claimed
	 * they had "Same auth and same origin guard as the RPCs", which made the
	 * hole read as a decision someone had already checked.
	 *
	 * What it exposed: panel.png and panel.txt handed the device's screen to
	 * anyone who could reach port 8000, and panel/press let them PRESS THE
	 * BUTTONS -- unauthenticated remote control of the physical console, on
	 * a box whose whole purpose is to be plugged into someone else's
	 * machine, over an AP that is deliberately broadcasting. The one saving
	 * grace was the secret guard in PanelSource.Publish, which withholds the
	 * first-boot credentials screen, so the password itself did not leak.
	 * That guard was never meant to be the only thing standing there.
	 */
	if _, ok := a.authenticate(w, r); !ok {
		return
	}
	var pngBytes []byte
	switch t := findPanel(); t.kind {
	case "lcd":
		if lcdSecretPending() {
			a.panelErr(w, errLCDSecretPending)
			return
		}
		buf, err := panelAskAt(r.Context(), t.path, "SCREEN")
		if err != nil {
			a.panelErr(w, err)
			return
		}
		// The panel encoded it; check it is one before calling it image/png.
		if !bytes.HasPrefix(buf, []byte("\x89PNG\r\n\x1a\n")) {
			apiError(w, http.StatusBadGateway, "the panel sent something that is not a PNG")
			return
		}
		pngBytes = buf
	case "oled":
		buf, err := panelAsk(r.Context(), "FRAME")
		if err != nil {
			a.panelErr(w, err)
			return
		}
		if pngBytes, err = panelPNG(buf); err != nil {
			apiError(w, http.StatusBadGateway, err.Error())
			return
		}
	default:
		a.panelErr(w, errNoPanel)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(pngBytes)
}

func (a *apiHandler) handlePanelText(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		apiError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	if _, ok := a.authenticate(w, r); !ok {
		return
	}
	if findPanel().kind == "lcd" {
		apiError(w, http.StatusNotFound, "this panel has no text view")
		return
	}
	buf, err := panelAsk(r.Context(), "TEXT")
	if err != nil {
		a.panelErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(buf)
}

func (a *apiHandler) handlePanelPress(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		apiError(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	if _, ok := a.authenticate(w, r); !ok {
		return
	}
	var req struct {
		Button string `json:"button"`
		Key    string `json:"key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&req); err != nil {
		apiError(w, http.StatusBadRequest, "malformed request body")
		return
	}
	if t := findPanel(); t.kind == "lcd" {
		name := req.Key
		if name == "" {
			name = req.Button
		}
		if !lcdKeyName(name) {
			apiError(w, http.StatusBadRequest, "no such key: "+name)
			return
		}
		if lcdSecretPending() {
			a.panelErr(w, errLCDSecretPending)
			return
		}
		if _, err := panelAskAt(r.Context(), t.path, "KEY "+name); err != nil {
			a.panelErr(w, err)
			return
		}
		apiJSON(w, http.StatusOK, map[string]string{"pressed": name})
		return
	}
	// Validated HERE as well as in the daemon, so a nonsense value never
	// reaches the socket and the error names the real problem.
	if _, ok := oled.ParseButton(req.Button); !ok {
		apiError(w, http.StatusBadRequest, "no such button: "+req.Button)
		return
	}
	if _, err := panelAsk(r.Context(), "PRESS "+req.Button); err != nil {
		a.panelErr(w, err)
		return
	}
	apiJSON(w, http.StatusOK, map[string]string{"pressed": req.Button})
}

// handlePanelInfo says which panel is behind the page, so the console draws
// the right screen and the right controls. {"kind":"none"} is a 200: having no
// panel is a fact about the device, not an error.
// cardputerPanelBinary is the CardputerZero panel app (package p4wnp1-panel).
// Its presence is how the engine knows it runs on a CardputerZero even while
// the app is closed, so the console can talk about this device by name rather
// than "a Raspberry Pi". A variable so tests can point it elsewhere.
var cardputerPanelBinary = "/usr/bin/p4wnp1_panel"

// deviceKind names the hardware for the console: "cardputerzero", or "" when
// this is an ordinary Pi image.
func deviceKind(panel panelTarget) string {
	if panel.kind == "lcd" {
		return "cardputerzero"
	}
	if fi, err := os.Stat(cardputerPanelBinary); err == nil && fi.Mode().IsRegular() {
		return "cardputerzero"
	}
	return ""
}

func (a *apiHandler) handlePanelInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		apiError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	if _, ok := a.authenticate(w, r); !ok {
		return
	}
	info := struct {
		Kind   string `json:"kind"`
		Width  int    `json:"width,omitempty"`
		Height int    `json:"height,omitempty"`
		Device string `json:"device,omitempty"`
	}{Kind: "none"}
	t := findPanel()
	info.Device = deviceKind(t)
	switch t.kind {
	case "oled":
		info.Kind, info.Width, info.Height = "oled", oled.Width, oled.Height
	case "lcd":
		info.Kind, info.Width, info.Height = "lcd", 320, 170
		if buf, err := panelAskAt(r.Context(), t.path, "INFO"); err == nil {
			var got struct {
				Width  int `json:"width"`
				Height int `json:"height"`
			}
			if json.Unmarshal(buf, &got) == nil && got.Width > 0 && got.Width <= 4096 &&
				got.Height > 0 && got.Height <= 4096 {
				info.Width, info.Height = got.Width, got.Height
			}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	apiJSON(w, http.StatusOK, info)
}

func (a *apiHandler) panelErr(w http.ResponseWriter, err error) {
	if wh, ok := err.(errPanelWithheld); ok {
		// Not a fault. The panel is deliberately not showing this remotely.
		apiError(w, http.StatusConflict, wh.why)
		return
	}
	switch {
	case errors.Is(err, errNoPanel):
		// No daemon is the ordinary case on a board with no HAT, and on every
		// plain image. 503 so the console can say "no panel" rather than
		// "something is broken" -- and only then, because the console takes
		// 503 to mean the app is not running and slows its polling right down.
		apiError(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, errPanelTimeout):
		apiError(w, http.StatusGatewayTimeout, err.Error())
	default:
		// The panel is there and answered badly: a fault, not an absence.
		apiError(w, http.StatusBadGateway, err.Error())
	}
}
