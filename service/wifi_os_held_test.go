//go:build linux
// +build linux

package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	pb "github.com/mame82/P4wnP1_aloa/proto"
)

// The decision table. The case that matters most is the FIRST: on every boot
// P4wnP1.service runs before NetworkManager has started, so "is it running"
// says no on precisely the devices that keep it. Deciding on that alone
// would leave the bug in place on every boot and fix it only on a restart.
func TestNetworkManagerHoldsWifi(t *testing.T) {
	for _, c := range []struct {
		name                     string
		enabled, active, devStat string
		want                     bool
	}{
		{"boot: enabled, not started yet", "enabled", "inactive", "", true},
		{"boot: enabled, activating", "enabled", "activating", "", true},
		{"running, connected", "enabled", "active", "connected", true},
		{"running, disconnected (still grabs the radio)", "enabled", "active", "disconnected", true},
		{"running, wlan0 not listed yet", "enabled", "active", "", true},
		{"running, told to keep off wlan0", "enabled", "active", "unmanaged", false},
		{"started by hand though disabled", "disabled", "active", "connected", true},
		{"classic image: install.sh disabled it", "disabled", "inactive", "", false},
		{"masked", "masked", "inactive", "", false},
		{"not installed", "", "", "", false},
		{"enabled-runtime", "enabled-runtime", "inactive", "", true},
		{"alias", "alias", "inactive", "", true},
	} {
		got, why := networkManagerHoldsWifi(c.enabled, c.active, c.devStat, "wlan0")
		if got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
		if got && !strings.Contains(why, "wlan0") {
			t.Errorf("%s: the journal reason %q does not name the interface", c.name, why)
		}
	}
}

func TestParseNmcliDeviceState(t *testing.T) {
	out := "wlan0:connected\np2p-dev-wlan0:disconnected\nuap0:unmanaged\nlo:connected (externally)\n"
	for iface, want := range map[string]string{
		"wlan0": "connected",
		"uap0":  "unmanaged",
		"lo":    "connected (externally)",
		"eth0":  "",
	} {
		if got := parseNmcliDeviceState(out, iface); got != want {
			t.Errorf("%s: got %q, want %q", iface, got, want)
		}
	}
	// A prefix must not match: p2p-dev-wlan0 is not wlan0.
	if got := parseNmcliDeviceState("p2p-dev-wlan0:disconnected\n", "wlan0"); got != "" {
		t.Errorf("matched a different device by suffix: %q", got)
	}
	if got := parseNmcliDeviceState("", "wlan0"); got != "" {
		t.Errorf("empty output gave %q", got)
	}
}

// Only the service's own startup deploy carries the mark. A console or panel
// deploy is an operator asking for the access point, and must still get it.
func TestBootDeployMarkIsOnlyOnTheStartupContext(t *testing.T) {
	if isBootDeploy(context.Background()) {
		t.Fatal("a plain context is marked as the startup deploy")
	}
	if !isBootDeploy(withBootDeploy(context.Background())) {
		t.Fatal("withBootDeploy did not mark the context")
	}

	b, err := os.ReadFile("service.go")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`DeployStoredMasterTemplate\(withBootDeploy\(`).Match(b) {
		t.Error("the startup deploy in service.go no longer passes withBootDeploy, so " +
			"the radio check never runs and the access point lands on the OS's wlan0 again")
	}
	if n := strings.Count(string(b), "withBootDeploy("); n != 1 {
		t.Errorf("withBootDeploy appears %d times in service.go; it belongs to the startup deploy only", n)
	}
}

// The startup template was not the only place the WiFi DHCP server came from:
// every network interface deploys its built-in defaults the moment it is
// created, and the WiFi defaults are a DHCP server on 172.24.0.1. Found on
// the device after the template fix: wlan0 clean of the access point, and a
// dnsmasq on it anyway.
func TestInterfaceConstructionAsksWhoHoldsTheRadio(t *testing.T) {
	b, err := os.ReadFile("SubSysNetworkManager.go")
	if err != nil {
		t.Fatal(err)
	}
	fn := regexp.MustCompile(`(?s)func NewNetworkInterfaceManager\(.*?\n\}\n`).FindString(string(b))
	if fn == "" {
		t.Fatal("NewNetworkInterfaceManager not found")
	}
	probe := strings.Index(fn, "probeNetworkManagerHoldsWifi(")
	deploy := strings.Index(fn, "nim.ReDeploy()")
	if probe < 0 || deploy < 0 || probe > deploy {
		t.Error("NewNetworkInterfaceManager deploys interface defaults without first " +
			"asking whether the OS holds the WiFi radio")
	}
}

// A deferred Close on a value whose constructor failed panics on nil. It took
// the engine down on a real boot (BlueZ not yet on the bus); systemd's restart
// hid it.
func TestNoDeferredCloseBeforeItsErrorCheck(t *testing.T) {
	re := regexp.MustCompile(`(\w+), err :?= [^\n]+\n\s*defer \w+\.Close\(\)\n\s*if err != nil`)
	for _, path := range []string{filepath.Join("bluetooth", "controller.go")} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if m := re.Find(b); m != nil {
			t.Errorf("%s defers Close before checking the constructor's error:\n%s", path, m)
		}
	}
}

// AdoptSettings records without deploying -- and must not record the
// PUBLISHED key. DeploySettings was the only place that swapped it, so a
// copy that skipped the guard would hand the upstream default to the
// sharing hotspot, which broadcasts whatever GetWiFiState reports.
func TestAdoptSettingsRecordsThroughThePSKGuard(t *testing.T) {
	newSvc := func() *WiFiService {
		return &WiFiService{mutexSettings: &sync.Mutex{}, State: &pb.WiFiState{}}
	}

	t.Run("a chosen key is recorded as it is", func(t *testing.T) {
		w := newSvc()
		w.AdoptSettings(&pb.WiFiSettings{WorkingMode: pb.WiFiWorkingMode_AP,
			Ap_BSS: &pb.WiFiBSSCfg{SSID: "lab", PSK: "a genuinely chosen passphrase"}})
		cs := w.State.CurrentSettings
		if cs == nil || cs.Ap_BSS.SSID != "lab" || cs.Ap_BSS.PSK != "a genuinely chosen passphrase" {
			t.Fatalf("recorded %+v", cs)
		}
	})

	t.Run("nil changes nothing", func(t *testing.T) {
		w := newSvc()
		before := &pb.WiFiSettings{Ap_BSS: &pb.WiFiBSSCfg{SSID: "kept"}}
		w.State.CurrentSettings = before
		w.AdoptSettings(nil)
		if w.State.CurrentSettings != before {
			t.Fatal("AdoptSettings(nil) replaced the current settings")
		}
	})

	t.Run("the published key is replaced, not recorded", func(t *testing.T) {
		// Writes generatedPSKPath, so only where that is a throwaway
		// filesystem: the test-linux container runs as root.
		if os.Geteuid() != 0 {
			t.Skip("needs root to write " + generatedPSKPath + "; runs in make test-linux")
		}
		w := newSvc()
		w.AdoptSettings(&pb.WiFiSettings{WorkingMode: pb.WiFiWorkingMode_AP,
			Ap_BSS: &pb.WiFiBSSCfg{SSID: "x", PSK: "MaMe82-P4wnP1"}})
		got := w.State.CurrentSettings.Ap_BSS.PSK
		if got == "MaMe82-P4wnP1" || isCompromisedPSK(got) || len(got) < 8 {
			t.Fatalf("the recorded key is %q", got)
		}
	})
}

// The fallback script follows the same rule, and wraps BOTH wlan0 lines: the
// DHCP server without the access point is the half that reaches the
// operator's own LAN.
func TestServicestartLeavesAnOSHeldRadioAlone(t *testing.T) {
	path := filepath.Join("..", "dist", "scripts", "servicestart.sh")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	guard := regexp.MustCompile(`(?s)if os_holds_wifi; then.*?\nelse\n(.*?)\nfi\n`).FindStringSubmatch(src)
	if guard == nil {
		t.Fatal("servicestart.sh has no `if os_holds_wifi; then ... else ... fi` block")
	}
	for _, line := range []string{"wifi set ap", "net set server -i wlan0"} {
		if !strings.Contains(guard[1], line) {
			t.Errorf("%q is not inside the guarded else-branch", line)
		}
		if strings.Count(src, line) != 1 {
			t.Errorf("%q appears more than once; a copy outside the guard would still run", line)
		}
	}

	// Run the function itself against stand-in systemctl and nmcli.
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	fn := regexp.MustCompile(`(?s)os_holds_wifi\(\) \{.*?\n\}\n`).FindString(src)
	if fn == "" {
		t.Fatal("os_holds_wifi() not found")
	}
	for _, c := range []struct {
		name                   string
		enabled, active, nmcli string
		want                   bool
	}{
		{"boot, enabled", "enabled", "inactive", "", true},
		{"running, connected", "enabled", "active", "wlan0:connected", true},
		{"running, unmanaged", "enabled", "active", "wlan0:unmanaged", false},
		{"disabled", "disabled", "inactive", "", false},
		{"absent", "", "", "", false},
	} {
		dir := t.TempDir()
		write := func(name, body string) {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0755); err != nil {
				t.Fatal(err)
			}
		}
		write("systemctl", `case "$1" in is-enabled) echo "`+c.enabled+`";; is-active) echo "`+c.active+`";; esac`+"\n")
		write("nmcli", `printf '%s\n' "`+c.nmcli+`"`+"\n")
		cmd := exec.Command(bash, "-c", fn+"\nos_holds_wifi")
		cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
		err := cmd.Run()
		if got := err == nil; got != c.want {
			t.Errorf("%s: os_holds_wifi = %v, want %v", c.name, got, c.want)
		}
	}
}
