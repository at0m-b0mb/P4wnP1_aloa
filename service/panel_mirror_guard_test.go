//go:build linux
// +build linux

package service

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// While the first-boot credentials are pending, the CardputerZero panel's
// walkthrough may be showing the admin, SSH and Wi-Fi passwords. The OLED path
// has the daemon's secret guard; the LCD path trusted the panel app's own NO
// and nothing else, and KEY had no guard at all -- a remote session could step
// the walkthrough onto a password screen. The engine now refuses both itself,
// without contacting the panel.
func TestLCDPanelRefusedWhileFirstbootCredsPending(t *testing.T) {
	a, authed := panelHandler(t)
	sock, got := fakeLCD(t, tinyPNG(t), false)
	withLCD(t, sock)
	withFirstbootCreds(t, true)

	w := httptest.NewRecorder()
	a.handlePanelImage(w, authed(http.MethodGet, "/panel.png", ""))
	if w.Code != http.StatusConflict {
		t.Errorf("SCREEN with credentials pending -> %d, want 409", w.Code)
	}
	if !strings.Contains(w.Body.String(), "first-boot") {
		t.Errorf("409 body does not say why: %s", w.Body.String())
	}

	for _, k := range []string{"enter", "q", "down"} {
		w := httptest.NewRecorder()
		a.handlePanelPress(w, authed(http.MethodPost, "/panel/press", `{"key":"`+k+`"}`))
		if w.Code != http.StatusConflict {
			t.Errorf("KEY %s with credentials pending -> %d, want 409", k, w.Code)
		}
	}
	if leaked := drain(got); len(leaked) != 0 {
		t.Fatalf("the panel was contacted while credentials were pending: %q", leaked)
	}

	// A bad key name is still a 400 first: the guard does not hide input errors.
	w = httptest.NewRecorder()
	a.handlePanelPress(w, authed(http.MethodPost, "/panel/press", `{"key":"shutdown"}`))
	if w.Code != http.StatusBadRequest {
		t.Errorf("bad key with credentials pending -> %d, want 400", w.Code)
	}

	// Positive control: once the handoff is gone, both go through.
	withFirstbootCreds(t, false)
	w = httptest.NewRecorder()
	a.handlePanelImage(w, authed(http.MethodGet, "/panel.png", ""))
	if w.Code != http.StatusOK {
		t.Errorf("SCREEN after acknowledgement -> %d, want 200", w.Code)
	}
	w = httptest.NewRecorder()
	a.handlePanelPress(w, authed(http.MethodPost, "/panel/press", `{"key":"enter"}`))
	if w.Code != http.StatusOK {
		t.Errorf("KEY after acknowledgement -> %d, want 200", w.Code)
	}
	if sent := drain(got); len(sent) != 2 || sent[0] != "SCREEN" || sent[1] != "KEY enter" {
		t.Errorf("panel received %q, want SCREEN then KEY enter", sent)
	}
}

// The ownership checks stop one user standing in for ANOTHER user's panel,
// but any login user could bind the path in their own runtime directory and
// answer as the panel. findPanel now also requires the panel app itself to be
// running as the socket's owner.
func TestFindPanelRequiresTheRunningPanelApp(t *testing.T) {
	sock, _ := fakeLCD(t, nil, false)
	withLCD(t, sock)
	me := uint32(os.Geteuid())

	cases := []struct {
		name  string
		procs []fakeProc
		want  string
	}{
		{"no panel process at all", nil, "none"},
		{"panel app running as another uid", []fakeProc{{uid: me + 4242, exe: "/usr/bin/p4wnp1_panel"}}, "none"},
		{"another program running as the owner", []fakeProc{{uid: me, exe: "/usr/bin/python3"}}, "none"},
		{"a lookalike path", []fakeProc{{uid: me, exe: "/home/user/usr/bin/p4wnp1_panel"}}, "none"},
		{"the panel app as the owner", []fakeProc{{uid: me, exe: "/usr/bin/p4wnp1_panel"}}, "lcd"},
		{"the panel app after an upgrade replaced it", []fakeProc{{uid: me, exe: "/usr/bin/p4wnp1_panel (deleted)"}}, "lcd"},
		{"among other processes", []fakeProc{
			{uid: 0, exe: "/usr/sbin/sshd"},
			{uid: me + 1, exe: "/usr/bin/p4wnp1_panel"},
			{uid: me, exe: "/usr/bin/p4wnp1_panel"},
		}, "lcd"},
	}
	for _, c := range cases {
		withPanelProcesses(t, c.procs...)
		if got := findPanel(); got.kind != c.want {
			t.Errorf("%s: findPanel = %+v, want %s", c.name, got, c.want)
		}
	}

	// And against the REAL /proc: this test binary is the "panel app", running
	// as the socket's owner. Proves the parsing matches what the kernel
	// actually serves, not only the fake above.
	self, err := os.Readlink("/proc/self/exe")
	if err != nil {
		t.Skipf("no /proc/self/exe: %v", err)
	}
	oldRoot, oldExe := lcdProcRoot, lcdPanelExe
	t.Cleanup(func() { lcdProcRoot, lcdPanelExe = oldRoot, oldExe })
	lcdProcRoot, lcdPanelExe = "/proc", self
	if got := findPanel(); got.kind != "lcd" {
		t.Errorf("real /proc, this process as the panel app: findPanel = %+v, want lcd", got)
	}
	lcdPanelExe = self + "-not-running"
	if got := findPanel(); got.kind != "none" {
		t.Errorf("real /proc, panel app not running: findPanel = %+v, want none", got)
	}
}

func TestProcEffectiveUIDReadsTheSecondField(t *testing.T) {
	p := t.TempDir() + "/status"
	// real 1000, EFFECTIVE 0: a setuid program. The socket it creates is
	// owned by the effective uid, so that is the one to match.
	if err := os.WriteFile(p, []byte("Name:\tx\nUid:\t1000\t0\t0\t0\nGid:\t1\t1\t1\t1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if uid, ok := procEffectiveUID(p); !ok || uid != 0 {
		t.Errorf("procEffectiveUID = %d, %v; want 0, true", uid, ok)
	}
	if err := os.WriteFile(p, []byte("Name:\tx\nUid:\tgarbage\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, ok := procEffectiveUID(p); ok {
		t.Error("a malformed Uid line was accepted")
	}
}
