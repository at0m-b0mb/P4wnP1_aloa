//go:build linux
// +build linux

package service

import (
	"strings"
	"testing"

	pb "github.com/mame82/P4wnP1_aloa/proto"
)

// The access point's cipher and authentication choices, pinned.
//
// These are the lines that decide what an attacker in range can do, and
// they are assembled by string concatenation where a one-word change is
// invisible in review. So they are asserted, not trusted.
//
// WPA3 is deliberately absent and cannot be added here: it mandates
// Protected Management Frames, PMF needs the BIP-CMAC-128 cipher, and the
// BCM43430 in a Pi Zero W advertises only WEP40, WEP104, TKIP and
// CCMP-128. hostapd 2.10 on the device does have SAE compiled in -- the
// radio is the limit, not the software. See the README.
func TestHostapdConfigOffersNothingWeak(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings *pb.WiFiSettings
		want     []string
		reject   []string
	}{
		{
			name: "WPA2 PSK",
			settings: &pb.WiFiSettings{
				WorkingMode: pb.WiFiWorkingMode_AP,
				AuthMode:    pb.WiFiAuthMode_WPA2_PSK,
				Channel:     6,
				Ap_BSS:      &pb.WiFiBSSCfg{SSID: "test-ap", PSK: "correcthorsebattery"},
			},
			want: []string{"wpa=2", "wpa_key_mgmt=WPA-PSK", "rsn_pairwise=CCMP", "auth_algs=1"},
			// wpa=1 is WPA1. wpa_pairwise would re-admit TKIP. auth_algs=3
			// advertises the WEP-era Shared Key handshake.
			reject: []string{"TKIP", "wpa_pairwise", "wpa=1", "auth_algs=3", "wep"},
		},
		{
			name: "open network",
			settings: &pb.WiFiSettings{
				WorkingMode: pb.WiFiWorkingMode_AP,
				AuthMode:    pb.WiFiAuthMode_OPEN,
				Channel:     6,
				Ap_BSS:      &pb.WiFiBSSCfg{SSID: "open-ap"},
			},
			// An open AP has nothing to authenticate, so it must offer
			// Open System only -- never Shared Key, which is meaningless
			// without WEP and leaks keystream where it does work.
			want:   []string{"auth_algs=1"},
			reject: []string{"auth_algs=3", "TKIP", "wep"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := wifiCreateHostapdConfString(tc.settings)
			if err != nil {
				t.Fatalf("building the config failed: %v", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(cfg, w) {
					t.Errorf("config is missing %q:\n%s", w, cfg)
				}
			}
			low := strings.ToLower(cfg)
			for _, r := range tc.reject {
				if strings.Contains(low, strings.ToLower(r)) {
					t.Errorf("config offers %q, which it must not:\n%s", r, cfg)
				}
			}
		})
	}
}

// Settings are validated before a deploy stops what is running, and nothing
// with a line break reaches a config file.
func TestWifiSettingsValidatedUpFront(t *testing.T) {
	ap := func(ssid, psk string) *pb.WiFiSettings {
		return &pb.WiFiSettings{
			WorkingMode: pb.WiFiWorkingMode_AP,
			AuthMode:    pb.WiFiAuthMode_WPA2_PSK,
			Channel:     6,
			Ap_BSS:      &pb.WiFiBSSCfg{SSID: ssid, PSK: psk},
		}
	}
	sta := func(ssid, psk string) *pb.WiFiSettings {
		return &pb.WiFiSettings{
			WorkingMode:    pb.WiFiWorkingMode_STA,
			Client_BSSList: []*pb.WiFiBSSCfg{{SSID: ssid, PSK: psk}},
		}
	}
	hex64 := strings.Repeat("ab", 32)
	for _, ok := range []*pb.WiFiSettings{
		ap("test-ap", "correcthorsebattery"),
		ap("test-ap", hex64),
		ap(strings.Repeat("x", 32), "12345678"),
		sta("home", ""),
		sta("home", "correcthorsebattery"),
		{Disabled: true},
	} {
		if err := validateWifiSettings(ok); err != nil {
			t.Errorf("refused valid settings %+v: %v", ok, err)
		}
	}
	for name, bad := range map[string]*pb.WiFiSettings{
		"empty SSID":          ap("", "correcthorsebattery"),
		"33-byte SSID":        ap(strings.Repeat("x", 33), "correcthorsebattery"),
		"newline in SSID":     ap("a\nwpa=0", "correcthorsebattery"),
		"short PSK":           ap("test-ap", "1234567"),
		"64 chars, not hex":   ap("test-ap", strings.Repeat("z", 64)),
		"newline in PSK":      ap("test-ap", "correcthorse\nwpa=0"),
		"no AP BSS":           {WorkingMode: pb.WiFiWorkingMode_AP},
		"STA with no network": {WorkingMode: pb.WiFiWorkingMode_STA},
		"STA newline in SSID": sta("home\nnetwork={", ""),
		"STA short PSK":       sta("home", "short"),
		"nil settings":        nil,
	} {
		if err := validateWifiSettings(bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// The writers refuse too, in case anything reaches them another way.
	if cfg, err := wifiCreateHostapdConfString(ap("test-ap", "correcthorse\nwpa=0")); err == nil {
		t.Errorf("hostapd config written with a newline in the PSK:\n%s", cfg)
	}
	cfg, err := wifiCreateHostapdConfString(ap("test-ap", hex64))
	if err != nil || !strings.Contains(cfg, "wpa_psk="+hex64) || strings.Contains(cfg, "wpa_passphrase") {
		t.Errorf("a 64-hex key must go in as wpa_psk: %v\n%s", err, cfg)
	}
	open, err := wifiCreateWpaSupplicantConfStringList([]*pb.WiFiBSSCfg{{SSID: `a"b`}})
	if err != nil || !strings.Contains(open, "ssid=612262") {
		t.Errorf("open network SSID not written as hex: %v\n%s", err, open)
	}
}

// Every dnsmasq field is one line of its config; a line break must not get in,
// and the lease file (written and deleted as root) must be the service's own.
func TestDHCPConfigRefusesLineBreaksAndForeignLeaseFiles(t *testing.T) {
	good := func() *pb.DHCPServerSettings {
		return &pb.DHCPServerSettings{
			ListenInterface: "usbeth",
			LeaseFile:       "/tmp/dnsmasq_usbeth.leases",
			Ranges:          []*pb.DHCPServerRange{{RangeLower: "172.16.0.2", RangeUpper: "172.16.0.2", LeaseTime: "5m"}},
			Options:         map[uint32]string{3: "", 6: ""},
		}
	}
	if _, err := DHCPCreateConfigFileString(good()); err != nil {
		t.Fatalf("refused the default shape: %v", err)
	}
	for name, mutate := range map[string]func(*pb.DHCPServerSettings){
		"script with newline": func(s *pb.DHCPServerSettings) { s.CallbackScript = "/bin/true\ndhcp-script=/tmp/x" },
		"option with newline": func(s *pb.DHCPServerSettings) { s.Options[6] = "1.1.1.1\nconf-file=/tmp/x" },
		"range with newline":  func(s *pb.DHCPServerSettings) { s.Ranges[0].LeaseTime = "5m\nport=53" },
		"lease file /etc":     func(s *pb.DHCPServerSettings) { s.LeaseFile = "/etc/shadow" },
		"lease file escape":   func(s *pb.DHCPServerSettings) { s.LeaseFile = "/tmp/dnsmasq_../etc/x.leases" },
	} {
		s := good()
		mutate(s)
		if cfg, err := DHCPCreateConfigFileString(s); err == nil {
			t.Errorf("%s: accepted:\n%s", name, cfg)
		}
	}
	if dhcpLeaseFileAllowed("/etc/passwd") || !dhcpLeaseFileAllowed("/tmp/dnsmasq_wlan0.leases") {
		t.Error("dhcpLeaseFileAllowed has the wrong idea of the service's lease files")
	}
}
