//go:build linux
// +build linux

package service

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	pb "github.com/mame82/P4wnP1_aloa/proto"
)

// WHEN THE OPERATING SYSTEM HOLDS THE RADIO, THE BOOT TEMPLATE LEAVES IT ALONE.
//
// On a classic P4wnP1 image install.sh disables NetworkManager, and wlan0 is
// the engine's to configure. On a device that keeps NetworkManager -- the
// CardputerZero, where the OS's own setup wizard, settings page and every
// other app's network come through it -- wlan0 is NetworkManager's client
// link, and the engine's boot template used to put its access point AND a
// DHCP server on that same interface anyway.
//
// That never produced a working access point. The BCM43439 holds one
// interface mode at a time, NetworkManager kept wlan0 in station mode, and
// the result on a real device was a hostapd that broadcast nothing and held
// the radio's only AP slot, so the panel's sharing hotspot was refused; plus
// 172.24.0.1/24 on the home-network interface with a dnsmasq bound to it,
// which can offer leases to the operator's own LAN. All of it from an engine
// that, on this platform, is meant to BORROW networking only while a mode is
// armed and hand it back -- never seize it at boot.
//
// So the STARTUP deploy checks who holds the radio. Only the startup deploy:
// an operator who deploys a WiFi template from the console or the panel asked
// for it, and the panel's arm flow stops NetworkManager first.
//
// To give wlan0 back to the engine at boot, disable NetworkManager, which is
// what install.sh does on the images that want the engine's access point.

// bootDeployKey marks a context as the service's own startup deploy.
type bootDeployKey struct{}

func withBootDeploy(ctx context.Context) context.Context {
	return context.WithValue(ctx, bootDeployKey{}, true)
}

func isBootDeploy(ctx context.Context) bool {
	v, _ := ctx.Value(bootDeployKey{}).(bool)
	return v
}

// networkManagerHoldsWifi decides from what systemd and nmcli said. Pure, so
// the decision is tested without a NetworkManager.
//
//   - enabled: `systemctl is-enabled NetworkManager.service` output
//   - active:  `systemctl is-active NetworkManager.service` output
//   - devState: wlan0's STATE from `nmcli -t -f DEVICE,STATE device status`,
//     "" when NetworkManager is not running, nmcli failed, or wlan0 is not
//     listed (yet)
//
// THE ENABLED STATE IS WHAT COUNTS AT BOOT. P4wnP1.service starts before
// sysinit.target, long before NetworkManager is up, so "is it running" is
// "no" on every boot and would wave the access point through on precisely the
// devices this exists for. A NetworkManager that is enabled will take wlan0
// a few seconds later whatever the engine does first.
//
// Running and reporting wlan0 "unmanaged" is the one answer that hands the
// radio to the engine while NetworkManager runs: an operator told it to keep
// off that interface.
func networkManagerHoldsWifi(enabled, active, devState, iface string) (bool, string) {
	if active == "active" {
		switch devState {
		case "unmanaged":
			return false, ""
		case "":
			return true, fmt.Sprintf("NetworkManager is running and will manage %s", iface)
		default:
			return true, fmt.Sprintf("NetworkManager manages %s (%s)", iface, devState)
		}
	}
	switch enabled {
	case "enabled", "enabled-runtime", "alias", "linked", "linked-runtime":
		return true, fmt.Sprintf("NetworkManager is enabled and takes %s when it starts", iface)
	}
	return false, ""
}

// parseNmcliDeviceState finds iface's STATE in terse `nmcli -t -f
// DEVICE,STATE device status` output. Terse mode escapes a ':' inside a field
// as "\:", which no interface name the engine manages contains, so a plain
// split on the LAST colon is enough and refuses nothing it should accept.
func parseNmcliDeviceState(out, iface string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		i := strings.LastIndex(line, ":")
		if i <= 0 {
			continue
		}
		if line[:i] == iface {
			return line[i+1:]
		}
	}
	return ""
}

// probeOut runs a short probe and returns its stdout, trimmed. A failing exit
// status is NOT an error here: `systemctl is-enabled` exits non-zero for
// "disabled" and still prints the answer. A missing binary or a timeout gives
// "", which networkManagerHoldsWifi reads as "no NetworkManager".
func probeOut(name string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, name, args...).Output()
	return strings.TrimSpace(string(out))
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

// AdoptSettings records ws as the current WiFi settings WITHOUT deploying
// them: no hostapd, no wpa_supplicant, no link change. For a startup deploy
// that left a radio the OS holds alone, so GetWiFiState still reports the
// configured access point -- the name and key the panel's sharing hotspot
// broadcasts and its join code shows.
//
// The PSK GUARD RUNS HERE TOO, exactly as in DeploySettings. The shipped
// template database carries the upstream default key; DeploySettings was the
// only place it was swapped for this device's generated one, so a recorded
// copy that skipped the guard would hand the published key to the hotspot.
func (wSvc *WiFiService) AdoptSettings(ws *pb.WiFiSettings) {
	if ws == nil {
		return
	}
	wSvc.mutexSettings.Lock()
	defer wSvc.mutexSettings.Unlock()
	if ws.Ap_BSS != nil {
		bss := ws.Ap_BSS
		guardAccessPointPSK(&WiFiSettingsPSKView{
			Get: func() string { return bss.PSK },
			Set: func(v string) { bss.PSK = v },
		})
	}
	wSvc.State.CurrentSettings = ws
}

// probeNetworkManagerHoldsWifi asks the system. Called once per startup
// deploy.
func probeNetworkManagerHoldsWifi(iface string) (bool, string) {
	const unit = "NetworkManager.service"
	enabled := firstLine(probeOut("systemctl", "is-enabled", unit))
	active := firstLine(probeOut("systemctl", "is-active", unit))
	devState := ""
	if active == "active" {
		devState = parseNmcliDeviceState(probeOut("nmcli", "-t", "-f", "DEVICE,STATE", "device", "status"), iface)
	}
	return networkManagerHoldsWifi(enabled, active, devState, iface)
}
