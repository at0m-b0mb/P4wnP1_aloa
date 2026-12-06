//go:build linux
// +build linux

package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	pb "github.com/mame82/P4wnP1_aloa/proto"
)

// withScriptBase points the DHCP callback-script folder at a temporary
// directory holding one ordinary script, and returns the folder.
func withScriptBase(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "lease.sh"), []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	old := dhcpCallbackScriptBase
	dhcpCallbackScriptBase = base
	t.Cleanup(func() { dhcpCallbackScriptBase = old })
	return base
}

func dhcpSettingsWithScript(script string) *pb.DHCPServerSettings {
	return &pb.DHCPServerSettings{
		ListenInterface: "usbeth",
		LeaseFile:       "/tmp/dnsmasq_usbeth.leases",
		CallbackScript:  script,
		Ranges:          []*pb.DHCPServerRange{{RangeLower: "172.16.0.2", RangeUpper: "172.16.0.2", LeaseTime: "5m"}},
	}
}

// dnsmasq runs dhcp-script as root on every lease. Any absolute path used to
// be written straight into its config, so a signed-in session could have root
// run any executable on the device. It is now confined to the bash script
// folder, the same way trigger bash scripts are.
func TestDHCPCallbackScriptIsConfinedToTheScriptFolder(t *testing.T) {
	base := withScriptBase(t)

	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "evil.sh")
	if err := os.WriteFile(outside, []byte("#!/bin/sh\nid\n"), 0700); err != nil {
		t.Fatal(err)
	}
	// A symlink inside the folder that leads out of it.
	if err := os.Symlink(outside, filepath.Join(base, "jump.sh")); err != nil {
		t.Fatal(err)
	}
	// A symlinked directory component.
	if err := os.Symlink(outsideDir, filepath.Join(base, "dir")); err != nil {
		t.Fatal(err)
	}

	for name, script := range map[string]string{
		"absolute path outside":      "/bin/sh",
		"absolute path elsewhere":    outside,
		"relative ../ walk":          "../../../bin/sh",
		"absolute ../ walk":          base + "/../../bin/sh",
		"symlink leaf escapes":       "jump.sh",
		"symlinked directory escape": "dir/evil.sh",
		"the folder itself":          ".",
		"the folder by absolute":     base,
		"prefix lookalike":           base + "-evil/lease.sh",
	} {
		s := dhcpSettingsWithScript(script)
		if err := validateDHCPServerSettings(s); err == nil {
			t.Errorf("%s (%q): validateDHCPServerSettings accepted it", name, script)
		}
		if cfg, err := DHCPCreateConfigFileString(s); err == nil {
			t.Errorf("%s (%q): config written:\n%s", name, script, cfg)
		}
	}

	// A bare name in the folder is accepted, and the config carries the
	// RESOLVED path in the folder, never the string as given.
	want := filepath.Join(base, "lease.sh")
	for _, script := range []string{"lease.sh", "./lease.sh", want} {
		cfg, err := DHCPCreateConfigFileString(dhcpSettingsWithScript(script))
		if err != nil {
			t.Errorf("%q: a script in the folder was refused: %v", script, err)
			continue
		}
		if !strings.Contains(cfg, "dhcp-script="+want+"\n") {
			t.Errorf("%q: config does not run %s:\n%s", script, want, cfg)
		}
	}

	// Empty means no script at all.
	cfg, err := DHCPCreateConfigFileString(dhcpSettingsWithScript(""))
	if err != nil {
		t.Fatalf("no script was refused: %v", err)
	}
	if strings.Contains(cfg, "dhcp-script") {
		t.Errorf("an empty callback script still wrote a dhcp-script line:\n%s", cfg)
	}
}

// DeploySettings must refuse bad DHCP server settings BEFORE it tears
// anything down. It used to stop dnsmasq and replace the interface address
// first, and only find the problem when it wrote the dnsmasq config -- so a
// refused setting still cost the host its link to the device.
//
// The interface named here does not exist. DeploySettings returns nil for an
// absent interface before doing anything else, so an error can only come
// from validation that runs ahead of the interface lookup -- that is, ahead
// of every teardown step.
func TestDeploySettingsValidatesDHCPBeforeTeardown(t *testing.T) {
	withScriptBase(t)
	nim := &NetworkInterfaceManager{InterfaceName: "p4nosuch0", state: &NetworkInterfaceState{}}
	settings := func(script string) *pb.EthernetInterfaceSettings {
		return &pb.EthernetInterfaceSettings{
			Name:               "p4nosuch0",
			Mode:               pb.EthernetInterfaceSettings_DHCP_SERVER,
			Enabled:            true,
			IpAddress4:         "172.16.0.1",
			Netmask4:           "255.255.255.252",
			DhcpServerSettings: dhcpSettingsWithScript(script),
		}
	}

	err := nim.DeploySettings(settings("/bin/sh"))
	if err == nil || !strings.Contains(err.Error(), "callback script") {
		t.Fatalf("a callback script outside the folder was not refused up front: %v", err)
	}
	if nim.state.CurrentSettings != nil {
		t.Errorf("refused settings were stored as current: %+v", nim.state.CurrentSettings)
	}

	bad := settings("")
	bad.DhcpServerSettings.Options = map[uint32]string{6: "1.1.1.1\nconf-file=/tmp/x"}
	if err := nim.DeploySettings(bad); err == nil {
		t.Error("a line break in a DHCP option was not refused up front")
	}

	// Positive control: valid settings for the absent interface are not an
	// error (that is the pre-existing behaviour, unchanged).
	if err := nim.DeploySettings(settings("lease.sh")); err != nil {
		t.Errorf("valid settings for an absent interface errored: %v", err)
	}
	if nim.state.InterfacePresent {
		t.Error("the test interface unexpectedly exists")
	}

	// Settings that are not for a DHCP server are not judged by DHCP rules.
	manual := settings("/bin/sh")
	manual.Mode = pb.EthernetInterfaceSettings_MANUAL
	if err := nim.DeploySettings(manual); err != nil {
		t.Errorf("MANUAL mode was refused over unused DHCP server settings: %v", err)
	}
}
