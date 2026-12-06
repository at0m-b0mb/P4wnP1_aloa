//go:build linux
// +build linux

package service

import (
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/mame82/P4wnP1_aloa/common_web"
	"github.com/mame82/P4wnP1_aloa/netlink"
	pb "github.com/mame82/P4wnP1_aloa/proto"
	"github.com/mame82/P4wnP1_aloa/service/util"
	"github.com/golang/protobuf/proto"
	"log"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	wifi_if_name                   string = "wlan0"
	WPA_SUPPLICANT_CONNECT_TIMEOUT        = time.Second * 20
	HOSTAPD_WAIT_AP_UP_TIMEOUT            = time.Second * 8
)

func wifiCheckExternalBinaries() error {
	if !binaryAvailable("wpa_supplicant") {
		return errors.New("wpa_supplicant seems to be missing, please install it")
	}
	// to create wpa_supplicant.conf
	if !binaryAvailable("wpa_passphrase") {
		return errors.New("wpa_passphrase seems to be missing, please install it")
	}
	if !binaryAvailable("hostapd") {
		return errors.New("hostapd seems to be missing, please install it")
	}
	// for wifiScan
	if !binaryAvailable("iw") {
		return errors.New("The tool 'iw' seems to be missing, please install it")
	}

	return nil
}

type WiFiService struct {
	RootSvc *Service

	State *pb.WiFiState
	//Settings *pb.WiFi2Settings

	mutexSettings           *sync.Mutex              // Lock settings on change
	CmdWpaSupplicant        *exec.Cmd                //Manages wpa-supplicant process
	mutexWpaSupplicant      *sync.Mutex              //mutex for wpa-supplicant proc
	CmdHostapd              *exec.Cmd                //Manages hostapd process
	mutexHostapd            *sync.Mutex              //hostapd proc lock
	IfaceName               string                   //Name of WiFi interface
	PathWpaSupplicantConf   string                   // path to config file for wpa-supplicant
	PathHostapdConf         string                   // path to config file for hostapd
	LoggerHostapd           *util.TeeLogger          //logger for hostapd
	LoggerWpaSupplicant     *util.TeeLogger          //logger for WPA supplicant
	OutMonitorWpaSupplicant *wpaSupplicantOutMonitor //Monitors wpa_supplicant output and sets signals where needed
	OutMonitorHostapd       *hostapdOutMonitor       //Monitors hostapd output and sets signals where needed
}

func (wSvc *WiFiService) StartHostapd(timeout time.Duration) (err error) {
	log.Printf("Starting hostapd for interface '%s'...\n", wSvc.IfaceName)

	wSvc.mutexHostapd.Lock()
	defer wSvc.mutexHostapd.Unlock()

	//stop hostapd if already running
	if wSvc.CmdHostapd != nil {
		// avoid deadlock
		wSvc.mutexHostapd.Unlock()
		wSvc.StopHostapd()
		wSvc.mutexHostapd.Lock()
	}

	wSvc.CmdHostapd = exec.Command("/usr/sbin/hostapd", wSvc.PathHostapdConf)
	// the logger is the signal generator for OutMonitorHostapd, so we reset the signal before applying the logger
	wSvc.OutMonitorHostapd.resultReceived.Reset()
	wSvc.CmdHostapd.Stdout = wSvc.LoggerHostapd.LogWriter
	wSvc.CmdHostapd.Stderr = wSvc.LoggerHostapd.LogWriter
	err = wSvc.CmdHostapd.Start()
	if err != nil {
		// Forget the command: a Cmd that never started has no Process, and
		// leaving it set made every later stop dereference that nil.
		wSvc.CmdHostapd = nil
		return errors.New(fmt.Sprintf("Error starting hostapd '%v'", err))
	}

	//wait for result in output
	apUp, errcon := wSvc.OutMonitorHostapd.WaitConnectResultOnce(timeout)
	if errcon != nil {
		log.Printf("... hostapd reached timeout of '%v' without beeing able to bring up an Access Point\n", timeout)
		// avoid dead lock
		wSvc.mutexHostapd.Unlock()
		wSvc.StopHostapd()
		wSvc.mutexHostapd.Lock()
		return errors.New("TIMEOUT REACHED")
	}

	if apUp {
		//We could return success and keep wpa_supplicant running
		log.Printf("... hostapd AP for interface '%s' started\n", wSvc.IfaceName)
		return nil
	} else {
		log.Println("... hostapd failed to bring up an Access Point, stopping ...")
		//wifiStopWpaSupplicant(nameIface)
		// avoid dead lock
		wSvc.mutexHostapd.Unlock()
		wSvc.StopHostapd()
		wSvc.mutexHostapd.Lock()
		log.Println("... hostapd terminated")
		return errors.New("Hostapd failed to bring up Access Point")
	}
}

func (wSvc *WiFiService) StopHostapd() (err error) {
	eSuccess := fmt.Sprintf("... hostapd for interface '%s' stopped", wSvc.IfaceName)
	eCantStop := fmt.Sprintf("... couldn't terminate hostapd for interface '%s'", wSvc.IfaceName)

	log.Println("... killing hostapd")
	wSvc.mutexHostapd.Lock()
	defer wSvc.mutexHostapd.Unlock()

	if wSvc.CmdHostapd == nil {
		log.Printf("... hostapd for interface '%s' isn't running, no need to stop it\n", wSvc.IfaceName)
		return nil
	}

	/*
		wSvc.CmdHostapd.Process.Signal(syscall.SIGTERM)
		time.Sleep(time.Millisecond * 500)
		if wSvc.CmdHostapd.ProcessState == nil || !wSvc.CmdHostapd.ProcessState.Exited() {
			wSvc.CmdHostapd.Process.Kill()
			wSvc.CmdHostapd.Wait()

			//wSvc.CmdHostapd.Process.Kill()
			if wSvc.CmdHostapd.ProcessState.Exited() {
				wSvc.CmdHostapd = nil
				log.Println(eSuccess)
				return nil
			} else {
				log.Println(eCantStop)
				return errors.New(eCantStop)
			}

		}
	*/
	err = ProcSoftKill(wSvc.CmdHostapd, time.Second)
	if err != nil {
		return errors.New(eCantStop)
	}

	wSvc.CmdHostapd = nil
	log.Println(eSuccess)
	return nil
}

func (wSvc *WiFiService) StopWpaSupplicant() (err error) {
	eSuccess := fmt.Sprintf("... wpa_supplicant for interface '%s' stopped", wSvc.IfaceName)
	eCantStop := fmt.Sprintf("... couldn't terminate wpa_supplicant for interface '%s'", wSvc.IfaceName)

	log.Printf("... stop running wpa_supplicant processes for interface '%s'\n", wSvc.IfaceName)

	wSvc.mutexWpaSupplicant.Lock()
	defer wSvc.mutexWpaSupplicant.Unlock()

	if wSvc.CmdWpaSupplicant == nil {
		log.Printf("... wpa_supplicant for interface '%s' wasn't running, no need to stop it\n", wSvc.IfaceName)
		return nil
	}

	/*
		log.Printf("... sending SIGTERM for wpa_supplicant on interface '%s' with PID\n", wSvc.IfaceName, wSvc.CmdWpaSupplicant.Process.Pid)
		wSvc.CmdWpaSupplicant.Process.Signal(syscall.SIGTERM)
		wSvc.CmdWpaSupplicant.Wait()
		if !wSvc.CmdWpaSupplicant.ProcessState.Exited() {
			log.Printf("... wpa_supplicant didn't react on SIGTERM for interface '%s', trying SIGKILL\n", wSvc.IfaceName)
			wSvc.CmdWpaSupplicant.Process.Kill()

			time.Sleep(500 * time.Millisecond)
			if wSvc.CmdWpaSupplicant.ProcessState.Exited() {
				wSvc.CmdWpaSupplicant = nil
				log.Println(eSuccess)
				return nil
			} else {
				log.Println(eCantStop)
				return errors.New(eCantStop)
			}
		}
	*/
	if p := wSvc.CmdWpaSupplicant.Process; p != nil {
		log.Printf("... stopping wpa_supplicant for %s (pid %d)\n", wSvc.IfaceName, p.Pid)
	}
	err = ProcSoftKill(wSvc.CmdWpaSupplicant, time.Second*2)
	if err != nil {
		return errors.New(eCantStop)
	}

	wSvc.CmdWpaSupplicant = nil
	log.Println(eSuccess)
	return nil
}

func (wSvc *WiFiService) StartWpaSupplicant(timeout time.Duration) (err error) {
	log.Printf("Starting wpa_supplicant for interface '%s'...\n", wSvc.IfaceName)

	wSvc.mutexWpaSupplicant.Lock()
	defer wSvc.mutexWpaSupplicant.Unlock()

	//stop wpa_supplicant if already running
	if wSvc.CmdWpaSupplicant != nil {
		// avoid dead lock
		wSvc.mutexWpaSupplicant.Unlock()
		wSvc.StopWpaSupplicant()
		wSvc.mutexWpaSupplicant.Lock()
	}

	//we monitor output of wpa_supplicant till we are connected, fail due to wrong PSK or timeout is reached
	//Note: PID file creation doesn't work when not started as daemon, so we do it manually, later on
	wSvc.CmdWpaSupplicant = exec.Command("/sbin/wpa_supplicant", "-c", wSvc.PathWpaSupplicantConf, "-i", wSvc.IfaceName)
	// the logger is the signal generator for OutMonitorWpaSupplicant, so we reset the signal before apllying the logger
	wSvc.OutMonitorWpaSupplicant.resultReceived.Reset()
	wSvc.CmdWpaSupplicant.Stdout = wSvc.LoggerWpaSupplicant.LogWriter

	err = wSvc.CmdWpaSupplicant.Start()
	if err != nil {
		// Forget the command. Left set, with no Process behind it, the next
		// StopWpaSupplicant read CmdWpaSupplicant.Process.Pid -- a nil
		// dereference on every WiFi deploy from then on.
		wSvc.CmdWpaSupplicant = nil
		return err
	}

	//wait for result in output
	connected, errcon := wSvc.OutMonitorWpaSupplicant.WaitConnectResultOnce(timeout)
	if errcon != nil {
		log.Printf("... wpa_supplicant reached timeout of '%v' without beeing able to connect to given network\n", timeout)
		log.Println("... killing wpa_supplicant")
		// avoid dead lock
		wSvc.mutexWpaSupplicant.Unlock()
		wSvc.StopWpaSupplicant()
		wSvc.mutexWpaSupplicant.Lock()
		return errors.New("TIMEOUT REACHED")
	}
	if connected {
		//We could return success and keep wpa_supplicant running
		log.Println("... connected to given WiFi network, wpa_supplicant running")
		return nil
	} else {
		//we stop wpa_supplicant and return err
		log.Println("... seems the wrong PSK was provided for the given WiFi network, stopping wpa_supplicant ...")
		//wifiStopWpaSupplicant(nameIface)
		log.Println("... killing wpa_supplicant")
		// avoid dead lock
		wSvc.mutexWpaSupplicant.Unlock()
		wSvc.StopWpaSupplicant()
		wSvc.mutexWpaSupplicant.Lock()
		return errors.New("Wrong PSK")
	}
}

func MatchGivenBBSToScanResult(scanRes []BSS, targets []*pb.WiFiBSSCfg) (matches []*pb.WiFiBSSCfg) {
	for _, bssCfgTarget := range targets {
		for _, bssCfgScan := range scanRes {
			if bssCfgScan.SSID == bssCfgTarget.SSID {
				log.Printf("Found SSID '%s'\n", bssCfgScan.SSID)
				if len(bssCfgTarget.PSK) == 0 && bssCfgScan.AuthMode != WiFiAuthMode_OPEN {
					log.Printf("No PSK provided for '%s', but authentication mode isn't OPEN. Ignoring this network ...\n", bssCfgScan.SSID)
				} else {
					// SSID match, possible candidate
					matches = append(matches, bssCfgTarget)
				}

			}
		}
	}
	return
}

func (wSvc *WiFiService) runStaMode(newWifiSettings *pb.WiFiSettings) (err error) {
	if len(newWifiSettings.Client_BSSList) == 0 {
		return errors.New("Error: WiFi mode set to station (STA) but no BSS configurations provided")
	}

	//scan for provided wifi
	scanres, err := WifiScan(wSvc.IfaceName)
	if err != nil {
		return errors.New(fmt.Sprintf("Scanning for existing WiFi networks failed: %v", err))
	}

	matchingBssList := MatchGivenBBSToScanResult(scanres, newWifiSettings.Client_BSSList)
	if len(matchingBssList) == 0 {
		return errors.New(fmt.Sprintf("Non of the given SSIDs found during scan\n"))
	}

	// Create config for the remaining networks
	confstr, err := wifiCreateWpaSupplicantConfStringList(matchingBssList)
	if err != nil {
		return err
	}
	// store config to file
	log.Printf("Creating wpa_supplicant configuration file at '%s'\n", wSvc.PathWpaSupplicantConf)
	// 0600, not os.ModePerm (0777). This file contains the pre-shared key in
	// cleartext; world-readable gives it to any local account, and
	// world-WRITABLE lets one rewrite the network the device joins.
	// wpa_supplicant runs as root, so it loses nothing.
	err = os.WriteFile(wSvc.PathWpaSupplicantConf, []byte(confstr), 0600)
	if err != nil {
		return err
	}

	//ToDo: proper error handling, in case connection not possible
	err = wSvc.StartWpaSupplicant(WPA_SUPPLICANT_CONNECT_TIMEOUT)
	if err != nil {
		return err
	}

	return nil
}

// ToDo: Output monitor for AP-ENABLED (same approach as for wpa_supplicant)
func (wSvc *WiFiService) runAPMode(newWifiSettings *pb.WiFiSettings) (err error) {
	// Generate hostapd.conf, and STOP if it could not be written.
	//
	// This error used to be discarded, and the consequence was not a failed
	// deploy but a WRONG one: StartHostapd runs either way, and hostapd reads
	// whatever is already at PathHostapdConf. That path is fixed
	// (/tmp/hostapd_wlan0.conf), so the stale contents are the PREVIOUS
	// deployment's -- a different SSID, a different PSK, or an open network
	// where the operator had just asked for WPA2. The console reports the new
	// settings, the panel shows the new settings, and the radio broadcasts the
	// old ones, with nothing anywhere saying so.
	//
	// A full or read-only /tmp, or the EACCES that fs.protected_regular raises
	// if someone else owns a file at that path, all reach this line.
	if err = hostapdCreateConfigFile2(newWifiSettings, wSvc.PathHostapdConf); err != nil {
		return fmt.Errorf("could not write the hostapd configuration, refusing to start the "+
			"access point on a stale one: %v", err)
	}

	//start hostapd
	err = wSvc.StartHostapd(HOSTAPD_WAIT_AP_UP_TIMEOUT)
	if err != nil {
		fmt.Println("Wait 2 seconds and retry to to start hostapd once...")
		time.Sleep(2 * time.Second)
		err = wSvc.StartHostapd(HOSTAPD_WAIT_AP_UP_TIMEOUT)
		if err != nil {
			return err
		}
	}

	return nil
}

// describeWifiSettings renders WiFi settings for a log line WITHOUT their
// pre-shared keys.
//
// The previous line was `log.Printf("Settings: %+v\n", newWifiSettings)`.
// protoc-gen-go gives every message a String() that text-marshals the whole
// nested structure, so %+v expanded it in full -- including the access point's
// PSK and the PSK of every saved client network. Those went to the systemd
// journal, which any local account can read:
//
//	journalctl -u P4wnP1.service | grep -o 'PSK:"[^"]*"'
//
// The client keys are the worse half: they are the OPERATOR'S own networks --
// home, office, a client site -- not the appliance's.
//
// This also contradicted the policy already written down in
// wifi_psk_guard.go, which deliberately declines to print even a PSK that is
// public, on the grounds that a log line which sometimes contains a key trains
// everyone reading logs to expect keys in them.
func describeWifiSettings(s *pb.WiFiSettings) string {
	if s == nil {
		return "<nil>"
	}
	ap := "none"
	if s.Ap_BSS != nil {
		ap = fmt.Sprintf("SSID %q, PSK %s", s.Ap_BSS.SSID, redactedPSK(s.Ap_BSS.PSK))
	}
	clients := make([]string, 0, len(s.Client_BSSList))
	for _, c := range s.Client_BSSList {
		if c == nil {
			continue
		}
		clients = append(clients, fmt.Sprintf("%q (PSK %s)", c.SSID, redactedPSK(c.PSK)))
	}
	return fmt.Sprintf("name=%q mode=%v reg=%q channel=%d disabled=%v nexmon=%v ap={%s} clients=[%s]",
		s.Name, s.WorkingMode, s.Regulatory, s.Channel, s.Disabled, s.Nexmon,
		ap, strings.Join(clients, ", "))
}

// redactedPSK says whether a key is set, and nothing else. Not even its
// length: that is a meaningful hint when someone is guessing.
func redactedPSK(psk string) string {
	if psk == "" {
		return "unset"
	}
	return "set"
}

// validWifiSSID: 1 to 32 bytes (802.11 counts bytes, and an emoji is 3-4 of
// them), and no control characters -- the SSID is written as a line of the
// hostapd file.
func validWifiSSID(ssid string) error {
	if ssid == "" {
		return errors.New("the SSID is empty")
	}
	if n := len(ssid); n > 32 {
		return fmt.Errorf("the SSID is %d bytes; 802.11 allows 32 (an emoji costs 3-4 bytes each)", n)
	}
	for _, b := range []byte(ssid) {
		if b < 0x20 || b == 0x7f {
			return errors.New("the SSID contains a control character (a line break, tab or similar)")
		}
	}
	return nil
}

// validWifiPSK: a WPA passphrase is 8 to 63 printable ASCII characters, or
// the key itself as exactly 64 hex digits. Nothing else is a key hostapd or
// wpa_supplicant accept, and printable-only also keeps line breaks out of
// the config files.
func validWifiPSK(psk string) error {
	if isHexPSK(psk) {
		return nil
	}
	if n := len(psk); n < 8 || n > 63 {
		return fmt.Errorf("the WiFi password is %d characters; WPA needs 8 to 63 (or 64 hex digits)", n)
	}
	for _, b := range []byte(psk) {
		if b < 0x20 || b > 0x7e {
			return errors.New("the WiFi password may only contain printable ASCII characters")
		}
	}
	return nil
}

// isHexPSK reports a raw 256-bit key written as 64 hex digits.
func isHexPSK(psk string) bool {
	if len(psk) != 64 {
		return false
	}
	_, err := hex.DecodeString(psk)
	return err == nil
}

// validateWifiSettings checks everything a deploy will write, before the
// deploy stops what is running. Client networks with no SSID are skipped
// (they can never match a scan), but a plain STA deploy needs at least one.
func validateWifiSettings(ws *pb.WiFiSettings) error {
	if ws == nil {
		return errors.New("no WiFi settings given")
	}
	if ws.Disabled {
		return nil
	}
	mode := ws.WorkingMode
	if mode == pb.WiFiWorkingMode_AP || mode == pb.WiFiWorkingMode_STA_FAILOVER_AP {
		if ws.Ap_BSS == nil {
			return errors.New("WiFiSettings don't contain a BSS configuration for an AP")
		}
		if err := validWifiSSID(ws.Ap_BSS.SSID); err != nil {
			return fmt.Errorf("access point: %v", err)
		}
		if ws.AuthMode == pb.WiFiAuthMode_WPA2_PSK {
			if err := validWifiPSK(ws.Ap_BSS.PSK); err != nil {
				return fmt.Errorf("access point: %v", err)
			}
		}
	}
	if mode == pb.WiFiWorkingMode_STA || mode == pb.WiFiWorkingMode_STA_FAILOVER_AP {
		usable := 0
		for _, bss := range ws.Client_BSSList {
			if bss == nil || bss.SSID == "" {
				continue
			}
			if err := validWifiSSID(bss.SSID); err != nil {
				return fmt.Errorf("network %q: %v", bss.SSID, err)
			}
			if bss.PSK != "" {
				if err := validWifiPSK(bss.PSK); err != nil {
					return fmt.Errorf("network %q: %v", bss.SSID, err)
				}
			}
			usable++
		}
		if usable == 0 && mode == pb.WiFiWorkingMode_STA {
			return errors.New("WiFi mode set to station (STA) but no network to join was given")
		}
	}
	return nil
}

func (wSvc *WiFiService) DeploySettings(newWifiSettings *pb.WiFiSettings) (wstate *pb.WiFiState, err error) {
	log.Println("Deploying new WiFi settings...")
	log.Printf("Settings: %s", describeWifiSettings(newWifiSettings))

	wSvc.mutexSettings.Lock()
	defer wSvc.mutexSettings.Unlock()

	// Never bring up an access point on a PSK that is published in this
	// project's source. See wifi_psk_guard.go -- the shipped template database
	// still carries the upstream default, and it would otherwise be what a
	// freshly flashed device actually broadcasts.
	if newWifiSettings != nil && newWifiSettings.Ap_BSS != nil {
		bss := newWifiSettings.Ap_BSS
		guardAccessPointPSK(&WiFiSettingsPSKView{
			Get: func() string { return bss.PSK },
			Set: func(v string) { bss.PSK = v },
		})
	}

	// Validate BEFORE tearing anything down. The checks below used to live
	// in the config writers, which run after wpa_supplicant and hostapd have
	// been stopped -- so an empty SSID or a 7-character PSK left the device
	// with no network at all, which over the device's own AP is the only way
	// in. And a PSK or SSID with a newline in it was written into the hostapd
	// file as a second line: "x\nwpa=0" turned the AP open.
	if err = validateWifiSettings(newWifiSettings); err != nil {
		return wSvc.State, err
	}

	//ToDo: Dis/Enable nexmon if needed

	//stop wpa_supplicant if needed
	err = wSvc.StopWpaSupplicant()
	if err != nil {
		return wSvc.State, err
	}
	//kill hostapd in case it is still running
	err = wSvc.StopHostapd()
	if err != nil {
		return wSvc.State, err
	}

	// Note: When hostapd is killed, the WiFi interface is shut down. If the firmware is reloade (toggeling
	// nexmon) the whole interface gets destroyed. Both have influence on processes depending on the network
	// configuration of the WiFi interface (e.g. DHCP server / client). In order to avoid errors, we reconfigure the
	// WiFi network interface after changing the WiFi state.
	// We do this after setting the respective WiFi mode (STA / AP / FAILOVER), but in order to make this modes
	// work, we enable the interface first - regardless of its 'enabled' state.
	iface, tmperr := net.InterfaceByName(wSvc.IfaceName)
	if tmperr == nil {
		netlink.NetworkLinkUp(iface)
	}

	// Set proper regulatory domain
	//
	// The reason is LOGGED, not swallowed. This line printed `err`, not
	// `errReg` -- and `err` is nil here, it holds the result of the
	// StopHostapd above -- so every rejected domain read "Error setting
	// WiFi regulatory domain 'XX': <nil>" in the journal the WiFi page
	// sends the operator to. They learned that something failed and
	// nothing about what, and could not tell a code this kernel's regdb
	// does not carry from no regdb at all.
	errReg := wifiSetReg(newWifiSettings.Regulatory)
	if errReg != nil {
		//we don't abort on error here: the AP still comes up, under whatever domain was already in force
		log.Printf("Error setting WiFi regulatory domain '%s': %v\n", newWifiSettings.Regulatory, errReg)
	}

	var triggerEvent *pb.Event = nil
	if !newWifiSettings.Disabled {
		switch newWifiSettings.WorkingMode {
		case pb.WiFiWorkingMode_AP:
			err = wSvc.runAPMode(newWifiSettings)
			// emit Trigger event if AP is Up
			if err == nil {
				triggerEvent = ConstructEventTrigger(common_web.TRIGGER_EVT_TYPE_WIFI_AP_STARTED)
			}
		case pb.WiFiWorkingMode_STA, pb.WiFiWorkingMode_STA_FAILOVER_AP:
			errSta := wSvc.runStaMode(newWifiSettings)
			if errSta == nil {
				triggerEvent = ConstructEventTrigger(common_web.TRIGGER_EVT_TYPE_WIFI_CONNECTED_AS_STA)
			} else {
				//in failover mode, we try to enable AP first
				if newWifiSettings.WorkingMode == pb.WiFiWorkingMode_STA_FAILOVER_AP {
					log.Println(errSta)
					log.Printf("Trying to fail over to Access Point Mode...")
					err = wSvc.runAPMode(newWifiSettings)
					if err == nil {
						triggerEvent = ConstructEventTrigger(common_web.TRIGGER_EVT_TYPE_WIFI_AP_STARTED)
					}
				} else {
					err = errSta
				}
			}
		default:
			// None allowed working mode, so we leave wSvc as UNKNOWN
			err = errors.New("Unknown working mode")
		}
	}
	//fmt.Println("HOSTAPD ERR CHECK\n==============\n-->", err)
	if err == nil {
		log.Printf("... WiFi settings deployed successfully\n")
	} else {
		log.Printf("... deploying WiFi settings failed: %s\n", err.Error())
		return wSvc.State, err
	}

	// At this point, we reestablish the interface settings
	//ReInitNetworkInterface(wSvc.IfaceName)
	if nim, err := wSvc.RootSvc.SubSysNetwork.GetManagedInterface(wSvc.IfaceName); err == nil {
		nim.ReDeploy()
	}

	// update settings (wSvc is updated by runAPMode/runStaMode)
	wSvc.State.CurrentSettings = newWifiSettings

	// update rest of state
	if serr := wSvc.UpdateStateFromIw(); serr != nil {
		log.Println("Couldn't update internal WiFi state:", serr)
	}

	// Fire the event after everything is done, especially after redeployment of the network interface settings
	// to allow an ActionTrigger which deploys another ethernet settings template (without changing the settings
	// in parallel)
	// ToDo: check if it makes sense to lock the methods responsible for deploying ethernet interface settings and WifI settings (both long-running)
	if triggerEvent != nil {
		wSvc.RootSvc.SubSysEvent.Emit(triggerEvent)
	}

	return wSvc.State, nil
}

// wifiIfaceWaitTimeout bounds how long NewWifiService waits for wlan0 to
// appear. P4wnP1.service runs with DefaultDependencies=no and
// Before=sysinit.target -- deliberately, so the USB gadget is enumerated
// before an impatient host gives up -- which means it is NOT ordered against
// systemd-udevd. brcmfmac loads its firmware asynchronously over SDIO, so on a
// cold boot wlan0 frequently does not exist yet at the moment this runs.
//
// Waiting here rather than adding Wants=sys-subsystem-net-devices-wlan0.device
// to the unit is deliberate: that would stall the unit for the 90-second
// DefaultDeviceTimeoutSec on any board where wlan0 never appears at all (a Pi
// Zero without WiFi), delaying everything else the device does.
const wifiIfaceWaitTimeout = 15 * time.Second

// NewWifiService builds the WiFi subsystem.
//
// It returns an error rather than panicking. It used to panic on either a
// missing external binary or a missing wlan0, and since it is called from
// NewService() with no recover() in the path, a cold-boot race against udev
// took the WHOLE device down -- no USB, no HID, no web console -- for the rest
// of that boot. The caller now degrades: everything else still comes up and
// only the WiFi RPCs report the subsystem as unavailable.
func NewWifiService(rootSvc *Service) (res *WiFiService, err error) {
	ifName := wifi_if_name
	if err = wifiCheckExternalBinaries(); err != nil {
		// Permanent: no amount of waiting installs hostapd.
		return nil, fmt.Errorf("WiFi unavailable: %w", err)
	}

	// Transient: poll for the interface instead of failing on the first look.
	if !CheckInterfaceExistence(ifName) {
		log.Printf("WiFi interface '%s' not present yet, waiting up to %s ...", ifName, wifiIfaceWaitTimeout)
		deadline := time.Now().Add(wifiIfaceWaitTimeout)
		for !CheckInterfaceExistence(ifName) {
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("WiFi interface '%s' did not appear within %s", ifName, wifiIfaceWaitTimeout)
			}
			time.Sleep(250 * time.Millisecond)
		}
		log.Printf("... WiFi interface '%s' appeared", ifName)
	}

	res = &WiFiService{
		RootSvc:               rootSvc,
		mutexSettings:         &sync.Mutex{},
		CmdWpaSupplicant:      nil,
		mutexWpaSupplicant:    &sync.Mutex{},
		CmdHostapd:            nil,
		mutexHostapd:          &sync.Mutex{},
		IfaceName:             ifName,
		PathWpaSupplicantConf: fmt.Sprintf("/tmp/wpa_supplicant_%s.conf", ifName),
		PathHostapdConf:       fmt.Sprintf("/tmp/hostapd_%s.conf", ifName),
	}

	res.OutMonitorWpaSupplicant = NewWpaSupplicantOutMonitor()
	res.OutMonitorHostapd = NewHostapdOutMonitor()

	res.LoggerHostapd = util.NewTeeLogger(true)
	res.LoggerHostapd.SetPrefix("hostapd: ")
	res.LoggerHostapd.AddOutput(res.OutMonitorHostapd)

	res.LoggerWpaSupplicant = util.NewTeeLogger(true)
	res.LoggerWpaSupplicant.SetPrefix("wpa_supplicant: ")
	res.LoggerWpaSupplicant.AddOutput(res.OutMonitorWpaSupplicant) // add watcher too tee'ed output writers

	// Initial settings and state on service start

	res.State = &pb.WiFiState{
		Mode:    pb.WiFiStateMode_STA_NOT_CONNECTED,
		Channel: 0,
		Ssid:    "",
	}

	res.State.CurrentSettings = &pb.WiFiSettings{
		Disabled:       false,
		WorkingMode:    pb.WiFiWorkingMode_AP,
		Client_BSSList: []*pb.WiFiBSSCfg{&pb.WiFiBSSCfg{SSID: "", PSK: ""}},
		Ap_BSS:         &pb.WiFiBSSCfg{},
	}
	return res, nil
}

// io.Writer firing a signal if predefined output arrives
type hostapdOutMonitor struct {
	resultReceived *util.Signal
	result         bool
	*sync.Mutex
}

func (m *hostapdOutMonitor) Write(p []byte) (n int, err error) {
	// if result already received, the write could exit (early out)
	if m.resultReceived.IsSet() {
		// fix endless loop of writing 'CTRL-EVENT-TERMINATING'
		return len(p), nil
	}

	// check if buffer contains relevant strings (assume write is called line wise by the hosted process
	// otherwise we'd need to utilize an io.Reader
	line := string(p)

	switch {
	case strings.Contains(line, "AP-DISABLED"):
		log.Printf("Starting Access Point failed\n")
		m.Lock()
		defer m.Unlock()
		m.result = false
		m.resultReceived.Set()
	case strings.Contains(line, "AP-ENABLED"):
		log.Printf("Access point is up\n")
		m.Lock()
		defer m.Unlock()
		m.result = true
		m.resultReceived.Set()
	}
	return len(p), nil
}

func (m *hostapdOutMonitor) WaitConnectResultOnce(timeout time.Duration) (connected bool, err error) {
	err = m.resultReceived.WaitTimeout(timeout)
	if err != nil {
		return false, errors.New("Couldn't retrieve hostapd connection state before timeout")
	}

	m.Lock()
	defer m.Unlock()
	connected = m.result
	m.resultReceived.Reset() //Disable result received, for next use
	return
}

func NewHostapdOutMonitor() *hostapdOutMonitor {
	return &hostapdOutMonitor{
		resultReceived: util.NewSignal(false, false),
		Mutex:          &sync.Mutex{},
		result:         false,
	}
}

type wpaSupplicantOutMonitor struct {
	resultReceived *util.Signal
	result         bool
	*sync.Mutex
}

func (m *wpaSupplicantOutMonitor) Write(p []byte) (n int, err error) {
	// if result already received, the write could exit (early out)
	if m.resultReceived.IsSet() {
		return len(p), nil
	}

	// check if buffer contains relevant strings (assume write is called line wise by the hosted process
	// otherwise we'd need to utilize an io.Reader
	line := string(p)

	switch {
	case strings.Contains(line, "WRONG_KEY"):
		log.Printf("Seems the provided PSK doesn't match\n")
		m.Lock()
		defer m.Unlock()
		m.result = false
		m.resultReceived.Set()
	case strings.Contains(line, "CTRL-EVENT-CONNECTED"):
		// CTRL-EVENT-CONNECTED - Connection to 4e:66:41:a0:5b:35 completed
		log.Printf("Connected to target network\n")
		m.Lock()
		defer m.Unlock()
		m.result = true
		m.resultReceived.Set()
	}
	return len(p), nil
}

func (m *wpaSupplicantOutMonitor) WaitConnectResultOnce(timeout time.Duration) (connected bool, err error) {
	err = m.resultReceived.WaitTimeout(timeout)
	if err != nil {
		return false, errors.New("Couldn't retrieve wpa_supplicant connection state before timeout")
	}

	m.Lock()
	defer m.Unlock()
	connected = m.result
	m.resultReceived.Reset() //Disable result received, for next use
	return
}

func NewWpaSupplicantOutMonitor() *wpaSupplicantOutMonitor {
	return &wpaSupplicantOutMonitor{
		resultReceived: util.NewSignal(false, false),
		Mutex:          &sync.Mutex{},
	}
}

type WiFiAuthMode int

const (
	WiFiAuthMode_OPEN WiFiAuthMode = iota
	//WiFiAuthMode_WEP
	WiFiAuthMode_WPA_PSK
	WiFiAuthMode_WPA2_PSK
	WiFiAuthMode_UNSUPPORTED
)

type BSS struct {
	SSID           string
	BSSID          net.HardwareAddr
	Frequency      int
	BeaconInterval time.Duration //carefull, on IE level beacon interval isn't measured in milliseconds
	AuthMode       WiFiAuthMode
	Signal         float32 //Signal strength in dBm
}

func WifiScan(ifName string) (result []BSS, err error) {
	proc := exec.Command("/sbin/iw", ifName, "scan")
	res, err := proc.CombinedOutput()
	if err != nil {
		return nil, errors.New(fmt.Sprintf("Error running scan: '%s'\niw output: %s", err, res))
	}

	result, err = ParseIwScan(string(res))

	return
}

func wifiCreateWpaSupplicantConfStringList(bsslist []*pb.WiFiBSSCfg) (config string, err error) {
	// if a PSK is provided, we assume it is needed, otherwise we assume OPEN AUTHENTICATION
	for _, bss := range bsslist {
		ssid := bss.SSID
		psk := bss.PSK
		if isHexPSK(psk) {
			// A raw key: wpa_passphrase refuses it (it wants 8-63
			// characters), and none is needed. The SSID is written as hex,
			// which wpa_supplicant takes unquoted, so no character in it can
			// end the string early.
			config += fmt.Sprintf("network={\n\tssid=%x\n\tpsk=%s\n}\n", ssid, psk)
		} else if len(psk) > 0 {
			fmt.Println("Connecting WiFi with PSK")
			// The passphrase goes on STDIN, never in argv.
			//
			// wpa_passphrase takes `<ssid> [passphrase]`, and reads the
			// passphrase from stdin when the argument is omitted. Passing it as
			// an argument put the operator's WiFi key in
			// /proc/<pid>/cmdline, which is world-readable on Linux -- so for
			// as long as the process lived, every local account on the device
			// could read it with a plain `cat`. It is a short-lived process,
			// but a poll loop does not need long, and the same key is usually
			// the operator's real home or office network.
			//
			// stdin is not world-readable, so this closes it entirely rather
			// than narrowing the window.
			proc := exec.Command("/usr/bin/wpa_passphrase", ssid)
			proc.Stdin = strings.NewReader(psk + "\n")
			cres, err := proc.CombinedOutput()

			if err != nil {
				// The PSK used to be interpolated into this error, which then
				// reached the journal and the operator's browser. Never put a
				// secret in an error string: errors get logged, forwarded and
				// pasted into bug reports.
				return "", fmt.Errorf("could not create wpa_supplicant.conf for SSID '%s': %s", ssid, string(cres))
			}
			config += string(cres)
		} else {
			fmt.Println("Connecting WiFi with OPEN AUTH")
			// The SSID as hex, unquoted: interpolated into ssid="%s", a quote
			// or line break in a network name ended the string and let the
			// rest be read as configuration.
			config += fmt.Sprintf(
				`network={
			ssid=%x
			key_mgmt=NONE
		}
`, ssid)

		}

	}

	config = "ctrl_interface=/run/wpa_supplicant\n" + config

	return
}

func wifiCreateHostapdConfString(ws *pb.WiFiSettings) (config string, err error) {
	if ws.WorkingMode != pb.WiFiWorkingMode_AP && ws.WorkingMode != pb.WiFiWorkingMode_STA_FAILOVER_AP {
		return "", errors.New("Couldn't create hostapd configuration, the settings don't include an AP")
	}

	if ws.Ap_BSS == nil {
		return "", errors.New("WiFiSettings don't contain a BSS configuration for an AP")
	}

	// 802.11 caps an SSID at 32 BYTES, not 32 characters, and hostapd
	// refuses to start if it is longer. Refused here instead, with the byte
	// count, because the alternative is hostapd exiting during deploy and
	// the operator seeing "the WiFi does not work" with nothing pointing at
	// the name they just chose. The distinction matters now that the
	// default SSID contains an emoji: one of those is four bytes, so eight
	// of them is already a quarter of the budget.
	//
	// validWifiSSID also refuses control characters: this is written as one
	// line of the config, and a line break would start another.
	if err := validWifiSSID(ws.Ap_BSS.SSID); err != nil {
		return "", err
	}

	config = fmt.Sprintf("interface=%s\n", wifi_if_name)

	config += fmt.Sprintf("driver=nl80211\n")                            //netlink capable driver
	config += fmt.Sprintf("hw_mode=g\n")                                 //Use 2.4GHz band
	config += fmt.Sprintf("ieee80211n=1\n")                              //Enable 802.111n
	config += fmt.Sprintf("wmm_enabled=1\n")                             //Enable WMM
	config += fmt.Sprintf("ht_capab=[HT40][SHORT-GI-20][DSSS_CCK-40]\n") // 40MHz channels with 20ns guard interval
	config += fmt.Sprintf("macaddr_acl=0\n")                             //Accept all MAC addresses

	config += fmt.Sprintf("ssid=%s\n", ws.Ap_BSS.SSID)
	// Tell hostapd the SSID is UTF-8, so the beacon carries the flag that
	// says so. Without it an emoji or accented name is advertised as opaque
	// bytes and clients are left to guess the encoding -- most guess right,
	// which is exactly the kind of "works on my phone" difference that is
	// painful to debug later. The default SSID on this image has an emoji
	// in it, so this is not hypothetical.
	config += fmt.Sprintf("utf8_ssid=1\n")
	config += fmt.Sprintf("channel=%d\n", ws.Channel)

	if ws.AuthMode == pb.WiFiAuthMode_WPA2_PSK {
		config += fmt.Sprintf("auth_algs=1\n") //Use WPA authentication
		config += fmt.Sprintf("wpa=2\n")       //Use WPA2
		//ToDo: check if PSK could be provided encrypted
		config += fmt.Sprintf("wpa_key_mgmt=WPA-PSK\n") //Use a pre-shared key

		// Checked again here, not only in DeploySettings, because this is
		// the line a newline would break out of ("x\nwpa=0" made the AP
		// open). A 64-hex-digit key goes in as wpa_psk: hostapd refuses it
		// as a passphrase.
		if err := validWifiPSK(ws.Ap_BSS.PSK); err != nil {
			return "", err
		}
		if isHexPSK(ws.Ap_BSS.PSK) {
			config += fmt.Sprintf("wpa_psk=%s\n", ws.Ap_BSS.PSK)
		} else {
			config += fmt.Sprintf("wpa_passphrase=%s\n", ws.Ap_BSS.PSK) //Set PSK
		}
		config += fmt.Sprintf("rsn_pairwise=CCMP\n") //Use Use AES, instead of TKIP
	} else {
		// OPEN SYSTEM ONLY (1), not 3.
		//
		// auth_algs=3 advertises Shared Key authentication alongside Open
		// System. Shared Key is the WEP-era challenge-response handshake:
		// it is meaningless without WEP configured, it cannot succeed here,
		// and where it does work it is strictly worse than open -- the
		// challenge/response pair leaks enough to recover the keystream.
		//
		// On an open AP there is nothing to authenticate, so offer the one
		// mechanism that is honest about that. Nothing on this device ever
		// sets a WEP key, so the shared-key half was pure advertisement for
		// a broken scheme.
		config += fmt.Sprintf("auth_algs=1\n") //Open System only; never Shared Key
	}

	if ws.HideSsid {
		config += fmt.Sprintf("ignore_broadcast_ssid=2\n") //Require clients to know the SSID
	} else {
		config += fmt.Sprintf("ignore_broadcast_ssid=0\n") //Send beacons + probes
	}

	return
}

func hostapdCreateConfigFile2(s *pb.WiFiSettings, filename string) (err error) {
	log.Printf("Creating hostapd configuration file at '%s'\n", filename)
	fileContent, err := wifiCreateHostapdConfString(s)
	if err != nil {
		return
	}
	// 0600: this carries wpa_passphrase in cleartext. See the note on the
	// wpa_supplicant config above.
	err = os.WriteFile(filename, []byte(fileContent), 0600)
	return
}

// ToDo: Create netlink based implementation (not relying on 'iw'): low priority
func ParseIwScan(scanresult string) (bsslist []BSS, err error) {
	//fmt.Printf("Parsing:\n%s\n", scanresult)

	//split into BSS sections
	rp := regexp.MustCompile("(?msU)^BSS.*")
	strBSSList := rp.Split(scanresult, -1)
	if len(strBSSList) < 1 {
		return nil, errors.New("Error parsing iw scan result") //splitting should always result in one element at least
	}

	bsslist = []BSS{}

	rp_bssid := regexp.MustCompile("[0-9a-f]{2}:[0-9a-f]{2}:[0-9a-f]{2}:[0-9a-f]{2}:[0-9a-f]{2}:[0-9a-f]{2}")
	rp_freq := regexp.MustCompile("(?m)freq:\\s*([0-9]{4})")
	rp_ssid := regexp.MustCompile("(?m)SSID:\\s*(.*)\n")
	rp_beacon_intv := regexp.MustCompile("(?m)beacon interval:\\s*([0-9]*)TU")

	rp_WEP := regexp.MustCompile("(?m)WEP:")
	rp_WPA := regexp.MustCompile("(?m)WPA:")
	rp_WPA2 := regexp.MustCompile("(?m)RSN:")
	rp_PSK := regexp.MustCompile("(?m)Authentication suites: PSK") //ToDo: check if PSK occurs under respective IE (RSN or WPA, when either is chosen)

	//signal: -75.00 dBm
	rp_signal := regexp.MustCompile("(?m)signal:\\s*(-?[0-9]*\\.[0-9]*)")
	for idx, strBSS := range strBSSList[1:] {
		currentBSS := BSS{}
		//fmt.Printf("BSS %d\n================\n%s\n", idx, strBSS)
		fmt.Printf("BSS %d\n================\n", idx)

		//BSSID (should be in first line)
		strBSSID := rp_bssid.FindString(strBSS)
		fmt.Printf("BSSID: %s\n", strBSSID)
		currentBSS.BSSID, err = net.ParseMAC(strBSSID)
		if err != nil {
			return nil, err
		}

		//freq
		strFreq_sub := rp_freq.FindStringSubmatch(strBSS)
		strFreq := "0"
		if len(strFreq_sub) > 1 {
			strFreq = strFreq_sub[1]
		}
		fmt.Printf("Freq: %s\n", strFreq)
		tmpI64, err := strconv.ParseInt(strFreq, 10, 32)
		if err != nil {
			return nil, err
		}
		currentBSS.Frequency = int(tmpI64)

		//ssid
		strSsid_sub := rp_ssid.FindStringSubmatch(strBSS)
		strSSID := ""
		if len(strSsid_sub) > 1 {
			strSSID = strSsid_sub[1]
		}
		fmt.Printf("SSID: '%s'\n", strSSID)
		currentBSS.SSID = strSSID

		//beacon interval
		strBI_sub := rp_beacon_intv.FindStringSubmatch(strBSS)
		strBI := "100"
		if len(strBI_sub) > 1 {
			strBI = strBI_sub[1]
		}
		fmt.Printf("Beacon Interval: %s\n", strBI)
		tmpI64, err = strconv.ParseInt(strBI, 10, 32)
		if err != nil {
			return nil, err
		}
		currentBSS.BeaconInterval = time.Microsecond * time.Duration(tmpI64*1024) //1TU = 1024 microseconds (not 1000)

		//auth type
		//assume OPEN
		//if "WEP: is present assume UNSUPPORTED
		//if "WPA:" is present assume WPA (overwrite WEP/UNSUPPORTED)
		//if "RSN:" is present assume WPA2 (overwrite WPA/UNSUPPORTED)
		//in case of WPA/WPA2 check for presence of "Authentication suites: PSK" to assure PSK support, otherwise assume unsupported (no EAP/CHAP support for now)
		currentBSS.AuthMode = WiFiAuthMode_OPEN
		if rp_WEP.MatchString(strBSS) {
			currentBSS.AuthMode = WiFiAuthMode_UNSUPPORTED
		}
		if rp_WPA.MatchString(strBSS) {
			currentBSS.AuthMode = WiFiAuthMode_WPA_PSK
		}
		if rp_WPA2.MatchString(strBSS) {
			currentBSS.AuthMode = WiFiAuthMode_WPA2_PSK
		}
		if currentBSS.AuthMode == WiFiAuthMode_WPA_PSK || currentBSS.AuthMode == WiFiAuthMode_WPA2_PSK {
			if !rp_PSK.MatchString(strBSS) {
				currentBSS.AuthMode = WiFiAuthMode_UNSUPPORTED
			}
		}
		switch currentBSS.AuthMode {
		case WiFiAuthMode_UNSUPPORTED:
			fmt.Println("AuthMode: UNSUPPORTED")
		case WiFiAuthMode_OPEN:
			fmt.Println("AuthMode: OPEN")
		case WiFiAuthMode_WPA_PSK:
			fmt.Println("AuthMode: WPA PSK")
		case WiFiAuthMode_WPA2_PSK:
			fmt.Println("AuthMode: WPA2 PSK")
		}

		//signal
		strSignal_sub := rp_signal.FindStringSubmatch(strBSS)
		strSignal := "0.0"
		if len(strSignal_sub) > 1 {
			strSignal = strSignal_sub[1]
		}
		tmpFloat, err := strconv.ParseFloat(strSignal, 32)
		if err != nil {
			return nil, err
		}
		currentBSS.Signal = float32(tmpFloat)
		fmt.Printf("Signal: %s dBm\n", strSignal)

		bsslist = append(bsslist, currentBSS)
	}

	return bsslist, nil
} //ToDo: Create netlink based implementation (not relying on 'iw'): low priority

// StateSnapshot refreshes the state from iw and returns a copy, under the
// settings lock. GetWiFiState called UpdateStateFromIw with no lock while a
// deploy could be writing the same fields, and then serialised the shared
// State while the next refresh wrote it again.
func (wSvc *WiFiService) StateSnapshot() *pb.WiFiState {
	wSvc.mutexSettings.Lock()
	defer wSvc.mutexSettings.Unlock()
	if err := wSvc.UpdateStateFromIw(); err != nil {
		log.Println("Couldn't update internal WiFi state:", err)
	}
	return proto.Clone(wSvc.State).(*pb.WiFiState)
}

// UpdateStateFromIw: the caller holds mutexSettings.
func (wsvc WiFiService) UpdateStateFromIw() (err error) {
	proc := exec.Command("/sbin/iw", "dev", wsvc.IfaceName, "info")
	res, err := proc.CombinedOutput()
	if err != nil {
		return errors.New(fmt.Sprintf("Error fetching wifi info: '%s'\niw output: %s", err, res))
	}

	/*
		AP
		--
		Interface wlan0
		ifindex 2
		wdev 0x1
		addr b8:27:eb:71:bb:bc
		ssid \xf0\x9f\x92\xa5\xf0\x9f\x96\xa5\xf0\x9f\x92\xa5 \xe2\x93\x85\xe2\x9e\x83\xe2\x93\x8c\xe2\x93\x83\xf0\x9f\x85\x9f\xe2\x9d\xb6
		type AP
		wiphy 0
		channel 2 (2417 MHz), width: 20 MHz, center1: 2417 MHz
		txpower 31.00 dBm

		NOT CONNECTED
		-------------
		Interface wlan0
		ifindex 2
		wdev 0x1
		addr b8:27:eb:71:bb:bc
		type managed
		wiphy 0
		channel 2 (2417 MHz), width: 20 MHz, center1: 2417 MHz
		txpower 31.00 dBm

		CONNECTED
		-----------
		Interface wlan0
		ifindex 2
		wdev 0x1
		addr b8:27:eb:71:bb:bc
		ssid WLAN-579086
		type managed
		wiphy 0
		channel 6 (2437 MHz), width: 20 MHz, center1: 2437 MHz
		txpower 31.00 dBm


	*/

	output := string(res)

	//split into BSS sections
	reSsid := regexp.MustCompile("(?m)ssid (.*)\n")
	reMode := regexp.MustCompile("(?m)type (.*)\n")
	reChannel := regexp.MustCompile("(?m)channel ([0-9]+) .*\n")

	strSsid_sub := reSsid.FindStringSubmatch(output)
	strSsid := ""
	if len(strSsid_sub) > 1 {
		unSsid, uerr := strconv.Unquote(fmt.Sprintf("\"%s\"", strSsid_sub[1]))
		if uerr == nil {
			strSsid = unSsid
		} else {
			fmt.Println("Unquote error", uerr)
		}

	}
	//	fmt.Printf("SSID: %s\n", strSsid)

	strChannel_sub := reChannel.FindStringSubmatch(output)
	strChannel := "0"
	if len(strChannel_sub) > 1 {
		strChannel = strChannel_sub[1]
	}
	//	fmt.Printf("Channel: %s\n", strChannel)

	strMode_sub := reMode.FindStringSubmatch(output)
	strMode := "0"
	if len(strMode_sub) > 1 {
		strMode = strMode_sub[1]
	}

	switch strings.ToLower(strMode) {
	case "ap":
		wsvc.State.Mode = pb.WiFiStateMode_AP_UP
	default:
		wsvc.State.Mode = pb.WiFiStateMode_STA_NOT_CONNECTED
	}

	// Always written, so it is cleared when iw reports no SSID. It used to be
	// set only when present, so the last network seen stayed in the state
	// after the radio left it.
	wsvc.State.Ssid = strSsid
	if len(strSsid) > 0 {
		if wsvc.State.Mode == pb.WiFiStateMode_STA_NOT_CONNECTED {
			wsvc.State.Mode = pb.WiFiStateMode_STA_CONNECTED // when a SSID is present, the wifi interface is connected to an AP
		}
	}

	intCh := 0
	intCh, _ = strconv.Atoi(strChannel)
	wsvc.State.Channel = uint32(intCh)

	return nil
}

func wifiSetReg(reg string) (err error) {
	if len(reg) == 0 {
		reg = "US" //default
		log.Printf("No ISO/IEC 3166-1 alpha2 regulatory domain provided, defaulting to '%s'\n", reg)
	}

	reg = strings.ToUpper(reg)

	// CombinedOutput, not Run. `iw` says WHY on stderr -- "Invalid
	// regulatory domain" for a code it does not accept, a different
	// complaint when the kernel carries no regdb at all -- and Run threw
	// that away, so the caller could only log "exit status 234". The WiFi
	// page sends the operator to the journal for the reason, so the reason
	// has to be in it.
	proc := exec.Command("/sbin/iw", "reg", "set", reg)
	out, rerr := proc.CombinedOutput()
	if rerr != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("iw reg set %s: %v -- %s", reg, rerr, msg)
		}
		return fmt.Errorf("iw reg set %s: %v (no output)", reg, rerr)
	}

	log.Printf("Notified kernel to use ISO/IEC 3166-1 alpha2 regulatory domain '%s'\n", reg)
	return nil
}

func ProcSoftKill(cmd *exec.Cmd, timeToKill time.Duration) (err error) {
	if cmd.Process == nil {
		// process already dead
		return nil
	}

	//send SIGTERM for softkill
	cmd.Process.Signal(syscall.SIGTERM)

	//we wait for process to exit or issue SIGKILL after timeout
	hasExitted := make(chan interface{}, 0)
	go func() {
		cmd.Process.Wait() // even if waite ends with error, the process should have died
		//fmt.Println("WAIT RES ENDED")
		close(hasExitted)
	}()

	select {
	case <-hasExitted:
		//fmt.Println("HAS EXITED")
		return nil
	case <-time.After(timeToKill):
		//timeout exceeded, send SIGKILL
		//fmt.Println("TIMEOUT, SENDING SIGKILL")
		cmd.Process.Kill()
		// And wait for it to be gone. Returning straight after the signal
		// let the caller start the replacement while the old daemon still
		// held the interface and its control socket, and the new one failed.
		select {
		case <-hasExitted:
			return nil
		case <-time.After(2 * time.Second):
			// Stuck in the kernel; nothing more to do from here. Not an
			// error, as before: callers would keep a dead Cmd and retry it.
			log.Printf("... pid %d did not exit within 2s of SIGKILL", cmd.Process.Pid)
			return nil
		}
	}
}
