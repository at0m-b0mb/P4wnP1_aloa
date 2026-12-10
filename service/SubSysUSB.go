//go:build linux
// +build linux

package service

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"github.com/mame82/P4wnP1_aloa/common"
	"github.com/mame82/P4wnP1_aloa/hid"
	pb "github.com/mame82/P4wnP1_aloa/proto"
	"io/ioutil"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	USB_EP_USAGE_HID_RAW      = 1
	USB_EP_USAGE_HID_KEYBOARD = 1
	USB_EP_USAGE_HID_MOUSE    = 1
	USB_EP_USAGE_RNDIS        = 2
	USB_EP_USAGE_CDC_ECM      = 2
	USB_EP_USAGE_CDC_SERIAL   = 2
	USB_EP_USAGE_UMS          = 2
	USB_EP_USAGE_MAX          = 7

	USB_GADGET_NAME     = "mame82_gadget"
	USB_GADGET_DIR_BASE = "/sys/kernel/config/usb_gadget"
	USB_GADGET_DIR      = USB_GADGET_DIR_BASE + "/" + USB_GADGET_NAME

	USB_bcdDevice = "0x0100" //Version 1.00
	USB_bcdUSB    = "0x0200" //mode: USB 2.0

	// composite class / subclass / proto (needs single configuration)
	USB_bDeviceClass    = "0xEF"
	USB_bDeviceSubClass = "0x02"
	USB_bDeviceProtocol = "0x01"

	USB_CONFIGURATION_MaxPower     = "250"
	USB_CONFIGURATION_bmAttributes = "0x80" //should be 0x03 for USB_OTG_SRP | USB_OTG_HNP

	//OS descriptors for RNDIS composite function on Windows
	USB_FUNCTION_RNDIS_os_desc_use                         = "1"
	USB_FUNCTION_RNDIS_os_desc_b_vendor_code               = "0xbc"
	USB_FUNCTION_RNDIS_os_desc_qw_sign                     = "MSFT100"
	USB_FUNCTION_RNDIS_os_desc_interface_compatible_id     = "RNDIS"
	USB_FUNCTION_RNDIS_os_desc_interface_sub_compatible_id = "5162001"

	//HID function, keyboard constants
	USB_FUNCTION_HID_KEYBOARD_protocol      = "1"
	USB_FUNCTION_HID_KEYBOARD_subclass      = "1"
	USB_FUNCTION_HID_KEYBOARD_report_length = "8"
	USB_FUNCTION_HID_KEYBOARD_report_desc   = "\x05\x01\t\x06\xa1\x01\x05\x07\x19\xe0)\xe7\x15\x00%\x01u\x01\x95\x08\x81\x02\x95\x01u\x08\x81\x03\x95\x05u\x01\x05\x08\x19\x01)\x05\x91\x02\x95\x01u\x03\x91\x03\x95\x06u\x08\x15\x00%e\x05\x07\x19\x00)e\x81\x00\xc0"
	USB_FUNCTION_HID_KEYBOARD_name          = "hid.keyboard"

	//HID function, mouse constants
	USB_FUNCTION_HID_MOUSE_protocol      = "2"
	USB_FUNCTION_HID_MOUSE_subclass      = "1"
	USB_FUNCTION_HID_MOUSE_report_length = "6"
	USB_FUNCTION_HID_MOUSE_report_desc   = "\x05\x01\t\x02\xa1\x01\t\x01\xa1\x00\x85\x01\x05\t\x19\x01)\x03\x15\x00%\x01\x95\x03u\x01\x81\x02\x95\x01u\x05\x81\x03\x05\x01\t0\t1\x15\x81%\x7fu\x08\x95\x02\x81\x06\x95\x02u\x08\x81\x01\xc0\xc0\x05\x01\t\x02\xa1\x01\t\x01\xa1\x00\x85\x02\x05\t\x19\x01)\x03\x15\x00%\x01\x95\x03u\x01\x81\x02\x95\x01u\x05\x81\x01\x05\x01\t0\t1\x15\x00&\xff\x7f\x95\x02u\x10\x81\x02\xc0\xc0"
	USB_FUNCTION_HID_MOUSE_name          = "hid.mouse"

	//HID function, custom vendor device constants
	USB_FUNCTION_HID_RAW_protocol      = "1"
	USB_FUNCTION_HID_RAW_subclass      = "1"
	USB_FUNCTION_HID_RAW_report_length = "64"
	USB_FUNCTION_HID_RAW_report_desc   = "\x06\x00\xff\t\x01\xa1\x01\t\x01\x15\x00&\xff\x00u\x08\x95@\x81\x02\t\x02\x15\x00&\xff\x00u\x08\x95@\x91\x02\xc0"
	USB_FUNCTION_HID_RAW_name          = "hid.raw"
)

var (
	ErrUsbNotUsable  = errors.New("USB subsystem not available")
	ErrHidNotUsable  = errors.New("HIDScript not available (mouse and keyboard disabled)")
	rp_usbHidDevName = regexp.MustCompile("(?m)DEVNAME=(.*)\n")
)

type UsbManagerState struct {
	//UndeployedGadgetSettings *pb.GadgetSettings
	DevicePath map[string]string
}

type UsbGadgetManager struct {
	RootSvc *Service
	Usable  bool

	State *UsbManagerState
	// ToDo: variable, indicating if HIDScript is usable
	hidCtl             *hid.HIDController // Points to an HID controller instance only if keyboard and/or mouse are enabled, nil otherwise
	gadgetSettingsLock *sync.Mutex
}

func (gm *UsbGadgetManager) HandleEvent(event hid.Event) {
	fmt.Printf("GADGET MANAGER HID EVENT: %+v\n", event)
	gm.RootSvc.SubSysEvent.Emit(ConstructEventHID(event))
}

// HidDevicePaths returns the /dev nodes of the HID functions, read under the
// deploy lock. DeployGadgetSettings rewrites State.DevicePath while holding
// it, and reading the map without the lock is the runtime's fatal
// "concurrent map read and map write" -- not a panic, so no recover saves it.
func (gm *UsbGadgetManager) HidDevicePaths() (keyboard, mouse, raw string) {
	gm.gadgetSettingsLock.Lock()
	defer gm.gadgetSettingsLock.Unlock()
	return gm.State.DevicePath[USB_FUNCTION_HID_KEYBOARD_name],
		gm.State.DevicePath[USB_FUNCTION_HID_MOUSE_name],
		gm.State.DevicePath[USB_FUNCTION_HID_RAW_name]
}

func (gm *UsbGadgetManager) HidScriptUsable() error {
	_, err := gm.hidController()
	return err
}

// hidController returns the current HID controller, or ErrHidNotUsable.
//
// Callers must use the controller this returns, not read gm.hidCtl again
// afterwards. Checking under the lock and then dereferencing the field
// without it was a race: a deploy that disables HID sets the field to nil in
// between, and the nil dereference lands in a trigger-action goroutine that
// has no recover, which takes the whole service down. An old controller that
// a deploy aborted in the meantime only makes the call fail.
func (gm *UsbGadgetManager) hidController() (*hid.HIDController, error) {
	// Fix: If a TriggerAction fires a HIDScript during Deployment of GadgetSettings, this method is called
	// upfront, to check if mouse or keyboard are up
	// We avoid returning false, if Deployment is still going on (undefined state), so we block
	gm.gadgetSettingsLock.Lock()
	defer gm.gadgetSettingsLock.Unlock()

	if gm.hidCtl == nil {
		return nil, ErrHidNotUsable
	}
	return gm.hidCtl, nil
}

func (gm *UsbGadgetManager) HidScriptRun(ctx context.Context, scriptContent string) (result interface{}, err error) {
	hc, err := gm.hidController()
	if err != nil {
		return
	}

	scriptVal, err := hc.RunScript(ctx, scriptContent, true)
	if err != nil {
		return nil, err
	}

	return scriptVal.Export()
}

func (gm *UsbGadgetManager) HidScriptStartBackground(ctx context.Context, scriptContent string) (job *hid.AsyncOttoJob, err error) {
	hc, err := gm.hidController()
	if err != nil {
		return
	}

	return hc.StartScriptAsBackgroundJob(ctx, scriptContent, true)
}

// WaitBackgroundJobResult(ctx context.Context, job *AsyncOttoJob) (val otto.Value, err error) {
func (gm *UsbGadgetManager) HidScriptWaitBackgroundJobResult(ctx context.Context, job *hid.AsyncOttoJob) (result interface{}, err error) {
	hc, err := gm.hidController()
	if err != nil {
		return
	}

	scriptVal, err := hc.WaitBackgroundJobResult(ctx, job)
	if err != nil {
		return nil, err
	}

	return scriptVal.Export()
}

func (gm *UsbGadgetManager) HidScriptGetBackgroundJobByID(id int) (job *hid.AsyncOttoJob, err error) {
	hc, err := gm.hidController()
	if err != nil {
		return
	}

	return hc.GetBackgroundJobByID(id)
}

func (gm *UsbGadgetManager) HidScriptGetAllRunningBackgroundJobs() (jobs []*hid.AsyncOttoJob, err error) {
	hc, err := gm.hidController()
	if err != nil {
		return
	}

	return hc.GetAllBackgroundJobs()
}

func (gm *UsbGadgetManager) HidScriptCancelAllRunningBackgroundJobs() (err error) {
	hc, err := gm.hidController()
	if err != nil {
		return
	}

	hc.CancelAllBackgroundJobs()
	return
}

func NewUSBGadgetManager(rooSvc *Service) (newUGM *UsbGadgetManager, err error) {
	newUGM = &UsbGadgetManager{
		RootSvc:            rooSvc,
		Usable:             true,
		gadgetSettingsLock: &sync.Mutex{},
		State: &UsbManagerState{
			DevicePath: map[string]string{},
		},
	}

	if err = CheckLibComposite(); err != nil {
		//return nil, errors.New(fmt.Sprintf("Couldn't load libcomposite: %v", err))
		newUGM.Usable = false
		return newUGM, nil
	}

	newUGM.State.DevicePath[USB_FUNCTION_HID_KEYBOARD_name] = ""
	newUGM.State.DevicePath[USB_FUNCTION_HID_MOUSE_name] = ""
	newUGM.State.DevicePath[USB_FUNCTION_HID_RAW_name] = ""

	defGS := GetDefaultGadgetSettings()
	//newUGM.State.UndeployedGadgetSettings = &defGS //preload state with default settings
	err = newUGM.DeployGadgetSettings(&defGS)
	if err != nil {
		newUGM.Usable = false
		return newUGM, nil
	}
	return
}

func ValidateGadgetSetting(gs *pb.GadgetSettings) error {
	/* ToDo: validations
	- Done: check host_addr/dev_addr of RNDIS + CDC ECM to be valid MAC addresses via regex
	- check host_addr/dev_addr of RNDIS + CDC ECM for duplicates
	- Done: check EP consumption to be not more than 7 (below; USB_EP_USAGE_*)
	- check serial, product, Manufacturer to not be empty
	- check Pid, Vid with regex (Note: we don't check if Vid+Pid have been used for another composite function setup, yet)
	- Done: If the gadget is enabled, at least one function has to be enabled
	*/

	log.Println("Validating gadget settings ...")

	// RNDIS and CDC ECM each carry their own settings message, and enabling
	// the function without supplying one used to be a nil dereference right
	// here -- gs.RndisSettings.DevAddr on a nil RndisSettings. The panic was
	// caught by RecoverHandler, so the caller got "internal error; the
	// service survived and the details are in the journal" and no hint that
	// a field was missing, for every composition they tried.
	//
	// It is easy to hit and hard to diagnose. The web console happens to be
	// safe because it reads the deployed settings and sends the whole object
	// back, so the sub-messages ride along; anything that builds a request
	// from scratch -- a script, a stored template written by hand, the API --
	// does not. Validation is exactly the wrong place to crash: it runs
	// before the endpoint-budget check below, so even a request that should
	// have been cleanly refused for consuming 8 endpoints died here instead.
	//
	// Missing settings are a client error, not something to paper over with
	// defaults: substituting a default MAC would silently change the address
	// the host has pinned its route to.
	if gs.Use_RNDIS {
		if gs.RndisSettings == nil {
			return errors.New("RNDIS is enabled but no rndis_settings were supplied " +
				"(it needs dev_addr and host_addr MAC addresses)")
		}
		if _, err := net.ParseMAC(gs.RndisSettings.DevAddr); err != nil {
			return fmt.Errorf("Validation Error RNDIS DeviceAddress: %v", err)
		}
		if _, err := net.ParseMAC(gs.RndisSettings.HostAddr); err != nil {
			return fmt.Errorf("Validation Error RNDIS HostAddress: %v", err)
		}
	}

	if gs.Use_CDC_ECM {
		if gs.CdcEcmSettings == nil {
			return errors.New("CDC ECM is enabled but no cdc_ecm_settings were supplied " +
				"(it needs dev_addr and host_addr MAC addresses)")
		}
		if _, err := net.ParseMAC(gs.CdcEcmSettings.DevAddr); err != nil {
			return fmt.Errorf("Validation Error CDC ECM DeviceAddress: %v", err)
		}
		if _, err := net.ParseMAC(gs.CdcEcmSettings.HostAddr); err != nil {
			return fmt.Errorf("Validation Error CDC ECM HostAddress: %v", err)
		}
	}

	// Same shape of bug, one function along: UMS needs a backing file, and
	// reading gs.UmsSettings.File on a nil UmsSettings would panic the same
	// way. Caught by reading for it rather than by it happening.
	if gs.Use_UMS && gs.UmsSettings == nil {
		return errors.New("USB Mass Storage is enabled but no ums_settings were supplied " +
			"(it needs a backing image file)")
	}
	// Refuse a bad image NAME here, before anything is torn down: a deploy
	// that fails halfway leaves the host with no gadget at all.
	if gs.Use_UMS {
		if _, err := umsBackingPath(gs.UmsSettings.File, gs.UmsSettings.Cdrom); err != nil {
			return err
		}
	}

	//check endpoint consumption
	sumEp := 0
	if gs.Use_RNDIS {
		sumEp += USB_EP_USAGE_RNDIS
	}
	if gs.Use_CDC_ECM {
		sumEp += USB_EP_USAGE_CDC_ECM
	}
	if gs.Use_UMS {
		sumEp += USB_EP_USAGE_UMS
	}
	if gs.Use_HID_MOUSE {
		sumEp += USB_EP_USAGE_HID_MOUSE
	}
	if gs.Use_HID_RAW {
		sumEp += USB_EP_USAGE_HID_RAW
	}
	if gs.Use_HID_KEYBOARD {
		sumEp += USB_EP_USAGE_HID_KEYBOARD
	}
	if gs.Use_SERIAL {
		sumEp += USB_EP_USAGE_CDC_SERIAL
	}

	strConsumption := fmt.Sprintf("Gadget Settings consume %v out of %v available USB Endpoints\n", sumEp, USB_EP_USAGE_MAX)
	log.Print(strConsumption)
	if sumEp > USB_EP_USAGE_MAX {
		return errors.New(strConsumption)
	}

	//check if composite gadget is enabled without functions
	if gs.Enabled &&
		!gs.Use_CDC_ECM &&
		!gs.Use_RNDIS &&
		!gs.Use_HID_KEYBOARD &&
		!gs.Use_HID_MOUSE &&
		!gs.Use_HID_RAW &&
		!gs.Use_UMS &&
		!gs.Use_SERIAL {
		return errors.New("if the composite gadget isn't disabled, as least one function has to be enabled")
	}

	// The FILE behind the image name is checked here too (missing, a symlink
	// out of the folder, not a regular file). That check used to run only
	// while building the new gadget, after the HID controller was aborted and
	// the old gadget destroyed, so a typo in the image name cost the host
	// every USB function rather than just being refused. Last, so a request
	// that is also over the endpoint budget is refused for that.
	if gs.Use_UMS {
		if file, _ := umsBackingPath(gs.UmsSettings.File, gs.UmsSettings.Cdrom); file != "" {
			if _, err := umsResolveImage(file, gs.UmsSettings.Cdrom); err != nil {
				return err
			}
		}
	}

	return nil
}

func addUSBEthernetBridge() {
	//Create the bridge
	CreateBridge(USB_ETHERNET_BRIDGE_NAME)
	setInterfaceMac(USB_ETHERNET_BRIDGE_NAME, USB_ETHERNET_BRIDGE_MAC)
	SetBridgeSTP(USB_ETHERNET_BRIDGE_NAME, false) //aboid loosing time by learning interface states, both usb0 and usb1 have to be set to forward
	SetBridgeForwardDelay(USB_ETHERNET_BRIDGE_NAME, 0)

	//add the interfaces
	if err := AddInterfaceToBridgeIfExistent(USB_ETHERNET_BRIDGE_NAME, "usb0"); err != nil {
		log.Println(err)
	}
	if err := AddInterfaceToBridgeIfExistent(USB_ETHERNET_BRIDGE_NAME, "usb1"); err != nil {
		log.Println(err)
	}

	//enable the bridge
	NetworkLinkUp(USB_ETHERNET_BRIDGE_NAME)
}

func deleteUSBEthernetBridge() {
	//we ignore error results
	DeleteBridge(USB_ETHERNET_BRIDGE_NAME)
}

/*
Polls for presence of "usb0" / "usb1" till one of both is active or timeout is reached
*/

func pollForUSBEthernet(timeout time.Duration) error {
	for startTime := time.Now(); time.Since(startTime) < timeout; {
		if present := CheckInterfaceExistence("usb0"); present {
			return nil
		}
		if present := CheckInterfaceExistence("usb1"); present {
			return nil
		}

		//Take a breath
		time.Sleep(100 * time.Millisecond)
		fmt.Print(".")
	}
	return errors.New(fmt.Sprintf("timeout %v reached before usb0 or usb1 became ready", timeout))
}

// kernelModuleLoaded reports whether a module is currently loaded, by reading
// /proc/modules and matching the FIRST field of each line.
//
// Substring-matching the whole file is wrong: /proc/modules lists each module's
// dependants in a later column, so "libcomposite" also appears on the usb_f_hid
// line. That particular false positive happens to be harmless (if something
// depends on libcomposite then libcomposite is loaded), but the same pattern is
// not safe in general, and reading the field is no harder.
//
// /proc/modules is read directly rather than shelling out to lsmod: it is the
// same data without depending on kmod's binaries or its output formatting.
func kernelModuleLoaded(name string) (bool, error) {
	f, err := os.Open("/proc/modules")
	if err != nil {
		return false, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if i := strings.IndexByte(line, ' '); i > 0 {
			if line[:i] == name {
				return true, nil
			}
		}
	}
	return false, sc.Err()
}

// CheckLibComposite makes sure the libcomposite kernel module is available,
// loading it if necessary.
//
// HISTORY -- this function is why a freshly flashed device was dead on arrival.
// It used to end with:
//
//	err = exec.Command("modprobe", "libcomposite").Run()
//	if err == nil { log.Println("... libcomposite loaded") }
//	log.Println(err)
//	log.Panic(err)        // <- unconditional
//
// log.Panic panics whatever it is handed, so a SUCCESSFUL modprobe panicked
// with "<nil>". On a stock Raspberry Pi OS cold boot libcomposite is a
// loadable module that is not loaded yet, and the preceding `rmmod
// libcomposite` probe could never report "builtin" (rmmod on an absent module
// reports that it is not loaded), so execution reached that line every time.
// The panic happened inside NewService(), before Start(), with no recover()
// anywhere in the call path -- no gRPC listener, no web console, no access
// point, nothing.
//
// It was also deceptive to debug: the modprobe SUCCEEDS before the panic, so a
// manual `systemctl restart P4wnP1` finds the module already loaded, returns
// early, and the device looks healthy. Only cold boots failed, which matches
// the "AP does not come up after a fresh boot" reports upstream.
//
// The caller already degrades correctly when this returns an error (it sets
// Usable=false and carries on with the rest of the device working), so there
// was never a reason to panic here.
func CheckLibComposite() error {
	log.Println("Checking for libcomposite...")

	loaded, err := kernelModuleLoaded("libcomposite")
	if err != nil {
		return fmt.Errorf("could not read /proc/modules: %w", err)
	}
	if loaded {
		log.Println("... libcomposite already loaded")
		return nil
	}

	// modprobe exits 0 for a module that is built into the kernel, so this one
	// call covers both the loadable and the builtin case. No separate builtin
	// probe is needed, and the old rmmod-based one could not have worked.
	log.Println("... libcomposite not loaded, running modprobe")
	if out, mErr := exec.Command("modprobe", "libcomposite").CombinedOutput(); mErr != nil {
		return fmt.Errorf("modprobe libcomposite failed: %v (%s)",
			mErr, strings.TrimSpace(string(out)))
	}

	// Confirm rather than assume: on a kernel without the module at all,
	// modprobe can still succeed in configurations where it resolves to a
	// no-op, and USB gadget support would then silently not work.
	if loaded, err = kernelModuleLoaded("libcomposite"); err == nil && !loaded {
		// Builtin modules do not appear in /proc/modules. Treat a usable UDC
		// as proof that gadget support is present either way.
		if _, sErr := os.Stat("/sys/class/udc"); sErr != nil {
			return errors.New("libcomposite is neither loaded nor builtin, and no UDC is present; USB gadget mode is unavailable")
		}
		log.Println("... libcomposite not in /proc/modules but a UDC is present; assuming builtin")
		return nil
	}

	log.Println("... libcomposite loaded")
	return nil
}

func getUDCName() (string, error) {
	files, err := ioutil.ReadDir("/sys/class/udc")
	if err != nil {
		return "", errors.New("couldn't find working UDC driver")
	}
	if len(files) < 1 {
		return "", errors.New("couldn't find working UDC driver")
	}
	return files[0].Name(), nil

}

func (gm *UsbGadgetManager) ParseGadgetState(gadgetName string) (result *pb.GadgetSettings, err error) {
	err = nil
	result = &pb.GadgetSettings{}

	fmt.Println("ParseGadgetState before lock ...")
	//Don't parse while deploying
	gm.gadgetSettingsLock.Lock()
	defer gm.gadgetSettingsLock.Unlock()

	fmt.Println("ParseGadgetState beyond lock ...")

	gadgetDir := USB_GADGET_DIR_BASE + "/" + gadgetName

	//check if root exists, return error otherwise
	if _, err = os.Stat(gadgetDir); os.IsNotExist(err) {
		// Wraps the sentinel so callers can tell "this box cannot do USB
		// gadget at all" from "the service broke". Without it the RPC layer
		// had no way to classify this and answered HTTP 500 -- claiming an
		// internal fault -- on every board with no UDC bound, while the
		// equivalent WiFi condition correctly answered 503.
		err = fmt.Errorf("gadget %s doesn't exist: %w", gadgetName, ErrUsbNotUsable)
		result = nil
		return
	}

	//ToDo: check if enabled (UDC in functionfs is set to content of /sys/class/udc)

	if res, err := os.ReadFile(gadgetDir + "/idVendor"); err != nil {
		err1 := errors.New(fmt.Sprintf("gadget %s error reading Vid", gadgetName))
		return nil, err1
	} else {
		result.Vid = strings.TrimSuffix(string(res), "\n")
	}

	if res, err := os.ReadFile(gadgetDir + "/idProduct"); err != nil {
		err1 := errors.New(fmt.Sprintf("gadget %s error reading Pid", gadgetName))
		return nil, err1
	} else {
		result.Pid = strings.TrimSuffix(string(res), "\n")
	}

	if res, err := os.ReadFile(gadgetDir + "/strings/0x409/serialnumber"); err != nil {
		err1 := errors.New(fmt.Sprintf("gadget %s error reading Serial", gadgetName))
		return nil, err1
	} else {
		result.Serial = strings.TrimSuffix(string(res), "\n")
	}

	if res, err := os.ReadFile(gadgetDir + "/strings/0x409/manufacturer"); err != nil {
		err1 := errors.New(fmt.Sprintf("gadget %s error reading Manufacturer", gadgetName))
		return nil, err1
	} else {
		result.Manufacturer = strings.TrimSuffix(string(res), "\n")
	}

	if res, err := os.ReadFile(gadgetDir + "/strings/0x409/product"); err != nil {
		err1 := errors.New(fmt.Sprintf("gadget %s error reading Product", gadgetName))
		return nil, err1
	} else {
		result.Product = strings.TrimSuffix(string(res), "\n")
	}

	//Check enabled functions in configuration

	//USB RNDIS
	if _, err1 := os.Stat(gadgetDir + "/configs/c.1/rndis.usb0"); !os.IsNotExist(err1) {
		result.Use_RNDIS = true

		result.RndisSettings = &pb.GadgetSettingsEthernet{}

		if res, err := os.ReadFile(gadgetDir + "/functions/rndis.usb0/host_addr"); err != nil {
			err1 := errors.New(fmt.Sprintf("gadget %s error reading RNDIS host_addr", gadgetName))
			return nil, err1
		} else {
			result.RndisSettings.HostAddr = strings.TrimSuffix(string(res), "\000\n")
		}

		if res, err := os.ReadFile(gadgetDir + "/functions/rndis.usb0/dev_addr"); err != nil {
			err1 := errors.New(fmt.Sprintf("gadget %s error reading RNDIS dev_addr", gadgetName))
			return nil, err1
		} else {
			result.RndisSettings.DevAddr = strings.TrimSuffix(string(res), "\000\n")
		}
	} else {
		// we provide GadgetSettingsEthernet with default MAC adresses anyway, to have defaults in case RNDIS should be enabled
		result.RndisSettings = &pb.GadgetSettingsEthernet{
			HostAddr: DEFAULT_RNDIS_HOST_ADDR,
			DevAddr:  DEFAULT_RNDIS_DEV_ADDR,
		}
	}

	//USB CDC ECM
	if _, err1 := os.Stat(gadgetDir + "/configs/c.1/ecm.usb1"); !os.IsNotExist(err1) {
		result.Use_CDC_ECM = true

		result.CdcEcmSettings = &pb.GadgetSettingsEthernet{}

		if res, err := os.ReadFile(gadgetDir + "/functions/ecm.usb1/host_addr"); err != nil {
			err1 := errors.New(fmt.Sprintf("gadget %s error reading CDC ECM host_addr", gadgetName))
			return nil, err1
		} else {
			result.CdcEcmSettings.HostAddr = strings.TrimSuffix(string(res), "\000\n")
		}

		if res, err := os.ReadFile(gadgetDir + "/functions/ecm.usb1/dev_addr"); err != nil {
			err1 := errors.New(fmt.Sprintf("gadget %s error reading CDC ECM dev_addr", gadgetName))
			return nil, err1
		} else {
			result.CdcEcmSettings.DevAddr = strings.TrimSuffix(string(res), "\000\n")
		}

	} else {
		// we provide GadgetSettingsEthernet with default MAC adresses anyway, to have defaults in case CDC ECM should be enabled
		result.CdcEcmSettings = &pb.GadgetSettingsEthernet{
			HostAddr: DEFAULT_CDC_ECM_HOST_ADDR,
			DevAddr:  DEFAULT_CDC_ECM_DEV_ADDR,
		}
	}

	//USB serial
	if _, err1 := os.Stat(gadgetDir + "/configs/c.1/acm.GS0"); !os.IsNotExist(err1) {
		result.Use_SERIAL = true
	}

	//USB HID Keyboard
	if _, err1 := os.Stat(gadgetDir + "/configs/c.1/" + USB_FUNCTION_HID_KEYBOARD_name); !os.IsNotExist(err1) {
		result.Use_HID_KEYBOARD = true
	}

	//USB HID Mouse
	if _, err1 := os.Stat(gadgetDir + "/configs/c.1/" + USB_FUNCTION_HID_MOUSE_name); !os.IsNotExist(err1) {
		result.Use_HID_MOUSE = true
	}

	//USB HID Raw
	if _, err1 := os.Stat(gadgetDir + "/configs/c.1/" + USB_FUNCTION_HID_RAW_name); !os.IsNotExist(err1) {
		result.Use_HID_RAW = true
	}

	//USB Mass Storage
	if _, err1 := os.Stat(gadgetDir + "/configs/c.1/mass_storage.ms1"); !os.IsNotExist(err1) {
		result.Use_UMS = true
		result.UmsSettings = &pb.GadgetSettingsUMS{}

		//Check if running as CD-Rom
		if res, err := os.ReadFile(gadgetDir + "/functions/mass_storage.ms1/lun.0/cdrom"); err != nil {
			err1 := errors.New(fmt.Sprintf("gadget %s error reading USB Mass Storage cdrom emulation state", gadgetName))
			return nil, err1
		} else {
			if strings.HasPrefix(string(res), "1") {
				result.UmsSettings.Cdrom = true
			} //else branche unneeded, as false is default
		}

		//Check name of backing file
		if res, err := os.ReadFile(gadgetDir + "/functions/mass_storage.ms1/lun.0/file"); err != nil {
			err1 := errors.New(fmt.Sprintf("gadget %s error reading USB Mass Storage image file setting", gadgetName))
			return nil, err1
		} else {
			result.UmsSettings.File = umsReadBackName(string(res))
		}
	} else {
		result.UmsSettings = &pb.GadgetSettingsUMS{}
	}

	//check if UDC is set (Gadget enabled)
	udcName, _ := getUDCName()

	if res, err := os.ReadFile(gadgetDir + "/UDC"); err != nil {
		err1 := errors.New(fmt.Sprintf("gadget %s error reading UDC", gadgetName))
		return nil, err1
	} else {
		udcNameSet := strings.TrimSuffix(string(res), "\n")
		//log.Printf("UDC test: udcNameSet %s, udcName %s", udcNameSet, udcName)
		if udcName == udcNameSet {
			result.Enabled = true
		}
	}

	return

}

// umsBackingPath turns the image name the operator chose into the absolute
// path the kernel needs, and REFUSES anything that is not a plain image name.
//
// History, because both halves of this cost something on real hardware:
//
// The two callers used to disagree. DeployGadgetSettings prefixed the image
// directory; MountUMSFile wrote the caller's string unchanged. Since
// ListUmsImageFlashdrive and ListUmsImageCdrom both return BARE NAMES, the
// natural call -- pick a name from the list, mount it -- could only ever fail.
// One function now, so they cannot drift again.
//
// An empty name means "no media" and is passed through. It must NOT then be
// written to lun.0/file as an empty string: the kernel rejects a zero-length
// write to that attribute with EFAULT. Ejecting is done by writing "\n"
// (mountUMSInto); a freshly built function has nothing to eject.
//
// CONFINEMENT (2026-12-06). This used to honour an absolute path "for an image
// kept somewhere else", and joined a relative one without checking it stayed
// put. That made the USB disk a way out of every folder rule the console
// otherwise enforces (FSReadFile/FSWriteFile go through
// resolveAccessibleFolder): a signed-in console user could hand the attached
// host /etc/shadow, the boot partition or the whole SD card (/dev/mmcblk0),
// and a flash-drive LUN is READ-WRITE (lun.0/ro is 0). Now a name must be a
// single file name with the extension its listing RPC shows, and
// umsResolveImage checks the file behind it -- after following symlinks --
// is a regular file inside the image folder. To use an image from elsewhere,
// copy it into the folder.
func umsBackingPath(name string, cdrom bool) (string, error) {
	if name == "" {
		return "", nil
	}
	dir, exts := umsImageDir(cdrom)
	if strings.ContainsAny(name, "/\\\x00") || name == "." || name == ".." ||
		strings.HasPrefix(name, ".") {
		return "", fmt.Errorf("USB Mass Storage image %q is not allowed: give the name of an "+
			"image in %s, not a path", name, dir)
	}
	lower := strings.ToLower(name)
	okExt := false
	for _, e := range exts {
		if strings.HasSuffix(lower, e) {
			okExt = true
		}
	}
	if !okExt {
		kind := "a flash drive"
		if cdrom {
			kind = "a CD-ROM"
		}
		return "", fmt.Errorf("USB Mass Storage image %q is not allowed as %s: the name must "+
			"end in %s", name, kind, strings.Join(exts, " or "))
	}
	return filepath.Join(dir, name), nil
}

// umsImageDir is the folder and the extensions the listing RPCs use, so a
// name the console was shown is always one it may mount.
func umsImageDir(cdrom bool) (string, []string) {
	if cdrom {
		return umsCdromDir, []string{".iso"}
	}
	return umsFlashdriveDir, []string{".img", ".bin"}
}

// Variables, not the constants directly, so the tests can point the resolver
// at a temporary folder and plant symlinks and devices in it.
var (
	umsFlashdriveDir = common.PATH_IMAGE_FLASHDRIVE
	umsCdromDir      = common.PATH_IMAGE_CDROM
)

// umsResolveImage checks the file behind a path from umsBackingPath and
// returns its real location: it must exist, be a REGULAR file (not a block
// device, not a directory) and, with every symlink followed, still lie inside
// the image folder. A symlink in the folder pointing at /dev/mmcblk0 is the
// same escape as the absolute path was.
func umsResolveImage(path string, cdrom bool) (string, error) {
	dir, _ := umsImageDir(cdrom)
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("USB Mass Storage image folder %s cannot be used: %v", dir, err)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("USB Mass Storage image %q cannot be used: %v", filepath.Base(path), err)
	}
	if rel, rerr := filepath.Rel(realDir, real); rerr != nil || rel == "." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." || filepath.IsAbs(rel) {
		return "", fmt.Errorf("USB Mass Storage image %q is not allowed: it resolves outside %s",
			filepath.Base(path), dir)
	}
	fi, err := os.Stat(real)
	if err != nil {
		return "", fmt.Errorf("USB Mass Storage image %q cannot be used: %v", filepath.Base(path), err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("USB Mass Storage image %q is not allowed: it is not a regular file",
			filepath.Base(path))
	}
	return real, nil
}

func MountUMSFile(filename string, cdrom bool) error {
	// Resolve a bare name against the image directory.
	//
	// This used to write the caller's string straight into configfs, with no
	// directory at all. ListUmsImageFlashdrive and ListUmsImageCdrom return
	// BARE NAMES -- "test.bin" -- so the only natural way to call this was
	// guaranteed to fail: the kernel resolves the backing path itself and
	// returned ENOENT for a file that exists. DeployGadgetSettings got this
	// right and prefixed the directory; this did not, and the two have
	// disagreed since they were written.
	//
	// An absolute path is still honoured, for a caller mounting an image
	// from somewhere else.
	filename, err := umsBackingPath(filename, cdrom)
	if err != nil {
		return err
	}
	// An empty string is meaningful: it detaches the LUN. Anything else has
	// to exist inside the image folder, and saying so here beats the kernel's
	// bare ENOENT, which names the configfs attribute rather than the image.
	if filename != "" {
		if filename, err = umsResolveImage(filename, cdrom); err != nil {
			return err
		}
	}
	funcdir := USB_GADGET_DIR + "/functions/mass_storage.ms1"
	return mountUMSInto(writeAttr, funcdir+"/lun.0", filename, cdrom)
}

// writeAttr is how mountUMSInto reaches configfs. A variable so the sequence
// below can be tested: what matters is the ORDER of the writes, and a test
// against a temp directory can only see the final contents.
var writeAttr = func(path string, data []byte) error {
	return os.WriteFile(path, data, os.ModePerm)
}

// umsReadBackName turns the raw bytes of lun.N/file into the image name to
// report to the console and the panel.
//
// Two separate traps, both confirmed against a running device:
//
// TrimRight with a CUTSET, not TrimSuffix with one exact string. The attribute
// comes back with a trailing newline, and an empty LUN comes back as just that
// newline -- which TrimSuffix("\000\n") does not match, because the NUL is not
// there to be trimmed.
//
// An empty LUN must read back as EMPTY. filepath.Base("") is ".", so calling
// Base() unconditionally reported a drive with no media as holding an image
// named ".". That is exactly what the console showed after a successful eject,
// and "." is not a value anyone would read as "nothing".
func umsReadBackName(raw string) string {
	name := strings.TrimRight(raw, "\x00\n")
	if name == "" {
		return ""
	}
	return filepath.Base(name)
}

// mountUMSInto performs the eject-then-insert dance on one LUN.
func mountUMSInto(write func(string, []byte) error, lun, filename string, cdrom bool) error {

	// EJECT FIRST, ALWAYS -- and never with a zero-length write.
	//
	// Two separate kernel refusals were reachable here, and both were found by
	// driving a real device rather than by reading the code:
	//
	//   swapping a live image  -> EBUSY, "device or resource busy"
	//   ejecting (filename "") -> EFAULT, "bad address"
	//
	// EBUSY is the mass_storage gadget's contract: lun.0/file cannot be
	// rewritten while a backing file is attached. The host is holding a disk;
	// the kernel models that as "eject the medium, then insert the new one",
	// and writing the new path straight over the old one is simply not a
	// transition it offers. So this detaches first and then attaches.
	//
	// EFAULT is subtler and was the reason EJECT ITSELF never worked. Clearing
	// the attribute means writing an EMPTY value, and os.WriteFile with an
	// empty slice issues a ZERO-LENGTH write, which configfs rejects outright.
	// Every other attribute write in this file passes at least one byte --
	// "0", "1" -- which is why none of them ever hit this. A single newline is
	// the shell's own `echo "" > file`, and it is what the kernel's
	// store_file() parses back to the empty string.
	if err := write(lun+"/file", []byte("\n")); err != nil {
		// EBUSY here has exactly one cause and exactly one remedy, so say
		// both. The kernel's fsg_store_file() returns it when
		// prevent_medium_removal is set and the LUN is open -- that is, when
		// the ATTACHED HOST has locked the medium, which every operating
		// system does the moment it mounts the volume. A plain write cannot
		// clear it; forced_eject (below) can.
		//
		// The bare errno is actively misleading: "device or resource busy"
		// reads as a fault on the P4wnP1, and an operator will go looking for
		// a stuck process here rather than ejecting the drive on the machine
		// in front of them. Confirmed on hardware -- macOS held the lock
		// through `diskutil unmount`, and only `diskutil eject` released it.
		//
		// FORCED EJECT (2026-12-09). The console's Eject and image swap both
		// tell the operator, before they confirm, that the host loses the disk
		// at once and without an unmount. The plain write could never do that:
		// it is refused for exactly the disk a host has mounted, so Eject
		// failed in the ordinary case (reported from the device: mass storage
		// on, an image attached, Eject failed). The kernel offers the
		// operation the console promises: lun.N/forced_eject (Linux 5.18,
		// f_mass_storage) clears prevent_medium_removal and detaches the
		// backing file whatever the host thinks. The host then reads "medium
		// not present", as if the card were pulled from a reader. Only on a
		// kernel without the attribute does the old explanation stand.
		if errors.Is(err, syscall.EBUSY) {
			ferr := write(lun+"/forced_eject", []byte("1"))
			if ferr != nil {
				return fmt.Errorf("the attached host is holding the current image open, so it cannot be ejected "+
					"(and this kernel refused a forced eject: %v). "+
					"Eject or safely-remove the drive ON THE HOST first, then try again -- "+
					"unmounting the volume is not always enough, the host must release the device", ferr)
			}
		} else {
			return fmt.Errorf("ejecting the current USB Mass Storage image failed: %v", err)
		}
	}
	if filename == "" {
		return nil
	}

	// cdrom is a property of the LUN, not of the path, and MountUMSFile used
	// the flag ONLY to pick a directory. So a hot swap from a flashdrive to an
	// .iso left the LUN in disk mode presenting an ISO image: the host saw a
	// raw read-write volume where the operator asked for a CD-ROM. It is set
	// while the LUN is detached, which is the only time the kernel accepts it.
	cd := []byte("0")
	if cdrom {
		cd = []byte("1")
	}
	if err := write(lun+"/cdrom", cd); err != nil {
		return fmt.Errorf("setting USB Mass Storage cdrom emulation failed: %v", err)
	}

	if err := write(lun+"/file", []byte(filename)); err != nil {
		return fmt.Errorf("setting backing file %q for USB Mass Storage failed: %v", filename, err)
	}
	return nil
}

func (gm *UsbGadgetManager) DeployGadgetSettings(settings *pb.GadgetSettings) (err error) {
	if !gm.Usable {
		return ErrUsbNotUsable
	}

	//fmt.Println("DeployGadgetSettings before lock ...")

	//Lock, only one change at a time
	gm.gadgetSettingsLock.Lock()
	defer gm.gadgetSettingsLock.Unlock()
	//fmt.Println("DeployGadgetSettings beyond lock ...")

	if settings == nil {
		return errors.New("no gadget settings given")
	}
	err = ValidateGadgetSetting(settings)
	if err != nil {
		return
	}

	//Crash fix: abort HID controller before destorying gadget, to avoid crashes by attempting to close filedescriptors of non existent files
	if gm.hidCtl != nil {
		gm.hidCtl.Abort()
		// Forget it as soon as it is aborted. A deploy that fails below, or
		// one with the gadget disabled, never reaches the code that replaces
		// it, and an aborted controller left in place made HidScriptUsable
		// report HID as available when it was not.
		gm.hidCtl = nil
	}

	fmt.Println("... deconstruct old gadget")
	//ToDo: Former gadgets are destroyed without testing if there're changes, this should be aborted if GadgetSettingsState == GetDeployedGadgetSettings()
	gm.DestroyGadget(USB_GADGET_NAME)

	var usesUSBEthernet bool

	gadgetRoot := USB_GADGET_DIR_BASE

	//check if root exists, return error otherwise
	if _, err := os.Stat(gadgetRoot); os.IsNotExist(err) {
		return errors.New("configfs path for gadget doesn't exist")
	}

	//ToDo: check if UDC is present and usable

	//create gadget folder
	os.Mkdir(USB_GADGET_DIR, os.ModePerm)
	log.Printf("Creating composite gadget '%s'\nSettings:\n%+v", USB_GADGET_NAME, settings)

	//set vendor ID, product ID
	os.WriteFile(USB_GADGET_DIR+"/idVendor", []byte(settings.Vid), os.ModePerm)
	os.WriteFile(USB_GADGET_DIR+"/idProduct", []byte(settings.Pid), os.ModePerm)

	//set USB mode to 2.0 and device version to 1.0
	os.WriteFile(USB_GADGET_DIR+"/bcdUSB", []byte(USB_bcdUSB), os.ModePerm)
	os.WriteFile(USB_GADGET_DIR+"/bcdDevice", []byte(USB_bcdDevice), os.ModePerm)

	//composite class / subclass / proto (needs single configuration)
	os.WriteFile(USB_GADGET_DIR+"/bDeviceClass", []byte(USB_bDeviceClass), os.ModePerm)
	os.WriteFile(USB_GADGET_DIR+"/bDeviceSubClass", []byte(USB_bDeviceSubClass), os.ModePerm)
	os.WriteFile(USB_GADGET_DIR+"/bDeviceProtocol", []byte(USB_bDeviceProtocol), os.ModePerm)

	// set device descriptions
	os.Mkdir(USB_GADGET_DIR+"/strings/0x409", os.ModePerm) // English language strings
	os.WriteFile(USB_GADGET_DIR+"/strings/0x409/serialnumber", []byte(settings.Serial), os.ModePerm)
	os.WriteFile(USB_GADGET_DIR+"/strings/0x409/manufacturer", []byte(settings.Manufacturer), os.ModePerm)
	os.WriteFile(USB_GADGET_DIR+"/strings/0x409/product", []byte(settings.Product), os.ModePerm)

	// create configuration instance (only one, as multiple configs aren't valid for Windows composite devices)
	os.MkdirAll(USB_GADGET_DIR+"/configs/c.1/strings/0x409", os.ModePerm) // English language strings
	os.WriteFile(USB_GADGET_DIR+"/configs/c.1/strings/0x409/configuration", []byte("Config 1: Composite"), os.ModePerm)
	os.WriteFile(USB_GADGET_DIR+"/configs/c.1/MaxPower", []byte(USB_CONFIGURATION_MaxPower), os.ModePerm)
	os.WriteFile(USB_GADGET_DIR+"/configs/c.1/bmAttributes", []byte(USB_CONFIGURATION_bmAttributes), os.ModePerm)

	// RNDIS has to be the first interface on Composite device for Windows (first function initialized)
	if settings.Use_RNDIS {
		log.Printf("... creating USB RNDIS function")
		usesUSBEthernet = true
		os.Mkdir(USB_GADGET_DIR+"/functions/rndis.usb0", os.ModePerm) //create RNDIS function
		os.WriteFile(USB_GADGET_DIR+"/functions/rndis.usb0/host_addr", []byte(settings.RndisSettings.HostAddr), os.ModePerm)
		os.WriteFile(USB_GADGET_DIR+"/functions/rndis.usb0/dev_addr", []byte(settings.RndisSettings.DevAddr), os.ModePerm)

		/*
			add OS specific device descriptors to force Windows to load RNDIS drivers
			=============================================================================
			Witout this additional descriptors, most Windows system detect the RNDIS interface as "Serial COM port"
			To prevent this, the Microsoft specific OS descriptors are added in here
			!! Important:
			If the device already has been connected to the Windows System without providing the
			OS descriptor, Windows never asks again for them and thus never installs the RNDIS driver
			This behavior is driven by creation of an registry hive, the first time a device without
			OS descriptors is attached. The key is build like this:

			HKLM\SYSTEM\CurrentControlSet\Control\usbflags\[USB_VID+USB_PID+bcdRelease\osvc

			To allow Windows to read the OS descriptors again, the according registry hive has to be
			deleted manually or USB descriptor values have to be cahnged (f.e. USB_PID).
		*/

		//set OS descriptors for Windows
		os.WriteFile(USB_GADGET_DIR+"/os_desc/use", []byte(USB_FUNCTION_RNDIS_os_desc_use), os.ModePerm)
		os.WriteFile(USB_GADGET_DIR+"/os_desc/b_vendor_code", []byte(USB_FUNCTION_RNDIS_os_desc_b_vendor_code), os.ModePerm)
		os.WriteFile(USB_GADGET_DIR+"/os_desc/qw_sign", []byte(USB_FUNCTION_RNDIS_os_desc_qw_sign), os.ModePerm)
		os.WriteFile(USB_GADGET_DIR+"/functions/rndis.usb0/os_desc/interface.rndis/compatible_id", []byte(USB_FUNCTION_RNDIS_os_desc_interface_compatible_id), os.ModePerm)
		os.WriteFile(USB_GADGET_DIR+"/functions/rndis.usb0/os_desc/interface.rndis/sub_compatible_id", []byte(USB_FUNCTION_RNDIS_os_desc_interface_sub_compatible_id), os.ModePerm)

		//activate function by symlinking to config 1
		err := os.Symlink(USB_GADGET_DIR+"/functions/rndis.usb0", USB_GADGET_DIR+"/configs/c.1/rndis.usb0")
		if err != nil {
			log.Println(err)
		}

		// add config 1 to OS descriptors
		err = os.Symlink(USB_GADGET_DIR+"/configs/c.1", USB_GADGET_DIR+"/os_desc/c.1")
		if err != nil {
			log.Println(err)
		}
	}

	if settings.Use_CDC_ECM {
		log.Printf("... creating USB CDC ECM function")
		usesUSBEthernet = true
		os.Mkdir(USB_GADGET_DIR+"/functions/ecm.usb1", os.ModePerm) //create CDC ECM function
		os.WriteFile(USB_GADGET_DIR+"/functions/ecm.usb1/host_addr", []byte(settings.CdcEcmSettings.HostAddr), os.ModePerm)
		os.WriteFile(USB_GADGET_DIR+"/functions/ecm.usb1/dev_addr", []byte(settings.CdcEcmSettings.DevAddr), os.ModePerm)

		//activate function by symlinking to config 1
		err := os.Symlink(USB_GADGET_DIR+"/functions/ecm.usb1", USB_GADGET_DIR+"/configs/c.1/ecm.usb1")
		if err != nil {
			log.Println(err)
		}
	}

	if settings.Use_SERIAL {
		log.Printf("... creating USB serial function")
		os.Mkdir(USB_GADGET_DIR+"/functions/acm.GS0", os.ModePerm) //create ACM function

		//activate function by symlinking to config 1
		err := os.Symlink(USB_GADGET_DIR+"/functions/acm.GS0", USB_GADGET_DIR+"/configs/c.1/acm.GS0")
		if err != nil {
			log.Println(err)
		}

	}

	if settings.Use_HID_KEYBOARD {
		log.Printf("... creating USB HID Keyboard function")
		funcdir := USB_GADGET_DIR + "/functions/" + USB_FUNCTION_HID_KEYBOARD_name
		os.Mkdir(funcdir, os.ModePerm) //create HID function for keyboard

		os.WriteFile(funcdir+"/protocol", []byte(USB_FUNCTION_HID_KEYBOARD_protocol), os.ModePerm)
		os.WriteFile(funcdir+"/subclass", []byte(USB_FUNCTION_HID_KEYBOARD_subclass), os.ModePerm)
		os.WriteFile(funcdir+"/report_length", []byte(USB_FUNCTION_HID_KEYBOARD_report_length), os.ModePerm)
		os.WriteFile(funcdir+"/report_desc", []byte(USB_FUNCTION_HID_KEYBOARD_report_desc), os.ModePerm)

		err := os.Symlink(funcdir, USB_GADGET_DIR+"/configs/c.1/"+USB_FUNCTION_HID_KEYBOARD_name)
		if err != nil {
			log.Println(err)
		}
	}

	if settings.Use_HID_MOUSE {
		log.Printf("... creating USB HID Mouse function")
		funcdir := USB_GADGET_DIR + "/functions/" + USB_FUNCTION_HID_MOUSE_name
		os.Mkdir(funcdir, os.ModePerm) //create HID function for mouse

		os.WriteFile(funcdir+"/protocol", []byte(USB_FUNCTION_HID_MOUSE_protocol), os.ModePerm)
		os.WriteFile(funcdir+"/subclass", []byte(USB_FUNCTION_HID_MOUSE_subclass), os.ModePerm)
		os.WriteFile(funcdir+"/report_length", []byte(USB_FUNCTION_HID_MOUSE_report_length), os.ModePerm)
		os.WriteFile(funcdir+"/report_desc", []byte(USB_FUNCTION_HID_MOUSE_report_desc), os.ModePerm)

		err := os.Symlink(funcdir, USB_GADGET_DIR+"/configs/c.1/"+USB_FUNCTION_HID_MOUSE_name)
		if err != nil {
			log.Println(err)
		}
	}

	if settings.Use_HID_RAW {
		log.Printf("... creating USB HID Generic device function")
		funcdir := USB_GADGET_DIR + "/functions/" + USB_FUNCTION_HID_RAW_name
		os.Mkdir(funcdir, os.ModePerm) //create HID function for mouse

		os.WriteFile(funcdir+"/protocol", []byte(USB_FUNCTION_HID_RAW_protocol), os.ModePerm)
		os.WriteFile(funcdir+"/subclass", []byte(USB_FUNCTION_HID_RAW_subclass), os.ModePerm)
		os.WriteFile(funcdir+"/report_length", []byte(USB_FUNCTION_HID_RAW_report_length), os.ModePerm)
		os.WriteFile(funcdir+"/report_desc", []byte(USB_FUNCTION_HID_RAW_report_desc), os.ModePerm)

		err := os.Symlink(funcdir, USB_GADGET_DIR+"/configs/c.1/"+USB_FUNCTION_HID_RAW_name)
		if err != nil {
			log.Println(err)
		}
	}

	if settings.Use_UMS {
		log.Printf("... creating USB Mass Storage device function")
		funcdir := USB_GADGET_DIR + "/functions/mass_storage.ms1"
		os.Mkdir(funcdir, os.ModePerm) //create HID function for mouse

		os.WriteFile(funcdir+"/stall", []byte("1"), os.ModePerm) // Allow bulk Endpoints
		if settings.UmsSettings.Cdrom {
			os.WriteFile(funcdir+"/lun.0/cdrom", []byte("1"), os.ModePerm) // CD-Rom
		} else {
			os.WriteFile(funcdir+"/lun.0/cdrom", []byte("0"), os.ModePerm) // Writable flashdrive
		}

		os.WriteFile(funcdir+"/lun.0/ro", []byte("0"), os.ModePerm) // Don't restrict to read-only (is implied by cdrom=1 if needed, but causes issues on backend FS if enabled)

		// enable Force Unit Access (FUA) to make Windows write synchronously
		// this is slow, but unplugging the stick without unmounting works
		os.WriteFile(funcdir+"/lun.0/nofua", []byte("0"), os.ModePerm) // Don't restrict to read-only (is implied by cdrom=1 if needed, but causes issues on backend FS if enabled)

		//Provide the backing image
		//
		// The error here is CHECKED, which it was not. Every write in this
		// block used to discard its result, so a gadget whose storage could
		// not be attached was composed, bound, and reported as deployed --
		// the console said success and the host saw no disk. The read-back
		// then reported the backing file as "." , because filepath.Base("")
		// is ".", which is not a filename anyone would recognise as "empty".
		file, perr := umsBackingPath(settings.UmsSettings.File, settings.UmsSettings.Cdrom)
		if perr != nil {
			return perr
		}
		if file != "" {
			if file, perr = umsResolveImage(file, settings.UmsSettings.Cdrom); perr != nil {
				return perr
			}
			// Only write when there is something to write. An EMPTY string
			// here is not "attach no media" -- it is EFAULT. The kernel's
			// configfs store for lun.N/file rejects a zero-length write
			// outright, which a real Pi Zero W reported as
			//
			//   attaching USB Mass Storage image "" failed: write
			//   /sys/kernel/config/usb_gadget/mame82_gadget/functions/mass_storage.ms1/lun.0/file: bad address
			//
			// and the whole deploy reverted. Since defaults.go ships
			// UmsSettings.File as "", that made the ordinary case -- a
			// removable drive presented with no media in it -- impossible to
			// deploy at all. Mass storage could only ever be enabled with an
			// image already chosen.
			//
			// Nothing is lost by skipping it: this block runs while BUILDING
			// the function, whose LUN is empty the moment it is created, so
			// there is no media to detach.
			//
			// mountUMSInto already knew this and ejects by writing "\n" (see
			// its comment). The two paths disagreed because only the live-swap
			// one had ever been run on hardware against an empty image --
			// container tests cannot catch it, having no configfs at all.
			if werr := os.WriteFile(funcdir+"/lun.0/file", []byte(file), os.ModePerm); werr != nil {
				return fmt.Errorf("attaching USB Mass Storage image %q failed: %v", file, werr)
			}
		}

		err := os.Symlink(funcdir, USB_GADGET_DIR+"/configs/c.1/"+"mass_storage.ms1")
		if err != nil {
			log.Println(err)
		}
	}

	//clear device path for HID devices
	gm.State.DevicePath[USB_FUNCTION_HID_KEYBOARD_name] = ""
	gm.State.DevicePath[USB_FUNCTION_HID_MOUSE_name] = ""
	gm.State.DevicePath[USB_FUNCTION_HID_RAW_name] = ""

	//get UDC driver name and bind to gadget
	if settings.Enabled {
		udcName, err := getUDCName()
		if err != nil {
			return err
		}
		log.Printf("Enabeling gadget for UDC: %s\n", udcName)
		if err = os.WriteFile(USB_GADGET_DIR+"/UDC", []byte(udcName), os.ModePerm); err != nil {
			fmt.Println("... error enabling gadget:", err)
			return err
		}

		//update device path
		log.Println("Retrieving path to HID devices")
		if devPath, errF := enumDevicePath(USB_FUNCTION_HID_KEYBOARD_name); errF == nil {
			gm.State.DevicePath[USB_FUNCTION_HID_KEYBOARD_name] = devPath
		}
		if devPath, errF := enumDevicePath(USB_FUNCTION_HID_MOUSE_name); errF == nil {
			gm.State.DevicePath[USB_FUNCTION_HID_MOUSE_name] = devPath
		}
		if devPath, errF := enumDevicePath(USB_FUNCTION_HID_RAW_name); errF == nil {
			gm.State.DevicePath[USB_FUNCTION_HID_RAW_name] = devPath
		}

		//if Keyboard or Mouse are deployed, grab a HIDController Instance else set it to nil (the old HIDController object won't be destroyed)
		if settings.Use_HID_KEYBOARD || settings.Use_HID_MOUSE {
			devPathKeyboard := gm.State.DevicePath[USB_FUNCTION_HID_KEYBOARD_name]
			devPathMouse := gm.State.DevicePath[USB_FUNCTION_HID_MOUSE_name]

			//log.Printf("Starting HID controller (kbd %s, mouse %s)...\n", devPathKeyboard, devPathMouse)
			var errH error
			// NewHIDController returns (nil, err) on failure -- a missing or
			// unreadable keymap directory is enough. SetEventHandler used to be
			// called on the result BEFORE this error check, which dereferences
			// that nil. It is reachable at boot (DeployStoredMasterTemplate ->
			// DeployGadgetSettings) with no recover in the path, so a stored
			// startup loadout that enables HID took the whole appliance down.
			gm.hidCtl, errH = hid.NewHIDController(context.Background(), devPathKeyboard, common.PATH_KEYBOARD_LANGUAGE_MAPS, devPathMouse)
			if errH != nil {
				// Deliberately log-and-continue rather than returning the error.
				// Returning it triggers the revert path in rpc_server.go, which
				// would trade this panic for one there; and the rest of the USB
				// composition is still perfectly usable without HID.
				gm.hidCtl = nil
				log.Printf("ERROR: Couldn't bring up an instance of HIDController for keyboard: '%s', mouse: '%s' and mapping path '%s'\nReason: %v\n", devPathKeyboard, devPathMouse, common.PATH_KEYBOARD_LANGUAGE_MAPS, errH)
				log.Printf("       HID functions were requested but are NOT available. Everything else still comes up.")
			} else {
				gm.hidCtl.SetEventHandler(gm)
				log.Printf("HIDController for keyboard: '%s', mouse: '%s' and mapping path '%s' initialized\n", devPathKeyboard, devPathMouse, common.PATH_KEYBOARD_LANGUAGE_MAPS)
			}
		} else {
			if gm.hidCtl != nil {
				gm.hidCtl.Abort()
			}
			gm.hidCtl = nil
			log.Printf("HIDController for keyboard / mouse disabled\n")
		}
	}

	deleteUSBEthernetBridge() //delete former used bridge, if there's any
	//In case USB ethernet is uesd (RNDIS or CDC ECM), we add a bridge interface
	if usesUSBEthernet && settings.Enabled {
		//wait till "usb0" or "usb1" comes up
		err := pollForUSBEthernet(10 * time.Second)
		if err == nil {
			//add USBEthernet bridge including the usb interfaces
			log.Printf("... creating network bridge for USB ethernet devices")
			addUSBEthernetBridge()
			log.Printf("... checking for stored network interface settings for USB ethernet")
			//ReInitNetworkInterface(USB_ETHERNET_BRIDGE_NAME)
			if nim, err := gm.RootSvc.SubSysNetwork.GetManagedInterface(USB_ETHERNET_BRIDGE_NAME); err == nil {
				nim.ReDeploy()
			}

		} else {
			return err
		}

	}

	log.Printf("... done")
	return nil
}

func enumDevicePath(funcName string) (devPath string, err error) {
	//cat /sys/dev/char/$(cat /sys/kernel/config/usb_gadget/mame82_gadget/functions/hid.mouse/dev)/uevent | grep DEVNAME
	devfile := USB_GADGET_DIR + "/functions/" + funcName + "/dev"

	var udevNode string
	if res, err := os.ReadFile(devfile); err != nil {
		err1 := errors.New(fmt.Sprintf("Gadget error reading udevname for %s\n", funcName))
		return "", err1
	} else {
		udevNode = strings.TrimSuffix(string(res), "\n")
	}

	ueventPath := fmt.Sprintf("/sys/dev/char/%s/uevent", udevNode)
	if ueventContent, err := os.ReadFile(ueventPath); err != nil {
		err1 := errors.New(fmt.Sprintf("Gadget error reading uevent file '%s' for %s\n", ueventPath, funcName))
		return "", err1
	} else {

		strDevNameSub := rp_usbHidDevName.FindStringSubmatch(string(ueventContent))
		if len(strDevNameSub) > 1 {
			devPath = "/dev/" + strDevNameSub[1]
		}
	}

	return
}

func (gm *UsbGadgetManager) DestroyAllGadgets() error {

	//gadgetRoot := "./test"
	gadgetRoot := USB_GADGET_DIR_BASE

	//check if root exists, return error otherwise
	if _, err := os.Stat(gadgetRoot); os.IsNotExist(err) {
		return errors.New("configfs path for gadget doesn't exist")
	}

	gadgetDirs, err := ioutil.ReadDir(gadgetRoot)
	if err != nil {
		return errors.New("no gadgets")
	}

	for _, gadgetDirObj := range gadgetDirs {
		gadgetName := gadgetDirObj.Name()
		log.Println("Found gadget: " + gadgetName)

		err = gm.DestroyGadget(gadgetName)
		if err != nil {
			log.Println(err) //don't return, continue with next
		}
	}

	if gm.hidCtl != nil {
		gm.hidCtl.Abort()
	}
	gm.hidCtl = nil
	log.Printf("HIDController for keyboard / mouse disabled\n")

	return nil
}

func (gm *UsbGadgetManager) DestroyGadget(gadgetName string) error {

	gadgetDir := USB_GADGET_DIR_BASE + "/" + gadgetName

	//check if root exists, return error otherwise
	if _, err := os.Stat(USB_GADGET_DIR_BASE); os.IsNotExist(err) {
		return errors.New("Gadget " + gadgetName + " doesn't exist")
	}
	log.Println("Deconstructing gadget " + gadgetName + "...")

	//Assure gadget gets unbound from UDC
	os.WriteFile(gadgetDir+"/UDC", []byte("\x00"), os.ModePerm)

	//Iterate over configurations
	configDirs, _ := ioutil.ReadDir(gadgetDir + "/configs")
	for _, confDirObj := range configDirs {
		confName := confDirObj.Name()
		confDir := gadgetDir + "/configs/" + confName
		log.Println("Found config: " + confName)

		//find linked functions
		confContents, _ := ioutil.ReadDir(confDir)
		for _, function := range confContents {
			//Remove link from function to config
			if function.Mode()&os.ModeSymlink > 0 {
				log.Println("\tRemoving function " + function.Name() + " from config " + confName)
				os.Remove(confDir + "/" + function.Name())
			}
		}

		//find string directories in config
		stringsContents, _ := ioutil.ReadDir(confDir + "/strings")
		for _, str := range stringsContents {
			stringDir := str.Name()
			//Remove string from config
			log.Println("\tRemoving string dir '" + stringDir + "' from configuration")
			os.Remove(confDir + "/strings/" + stringDir)
		}

		//Check if there's an OS descriptor refering this config
		if _, err := os.Stat(gadgetDir + "/os_desc/" + confName); !os.IsNotExist(err) {
			log.Println("\tDeleting link to '" + confName + "' from gadgets OS descriptor")
			os.Remove(gadgetDir + "/os_desc/" + confName)
		}

		// remove config folder, finally
		log.Println("\tDeleting configuration '" + confName + "'")
		os.Remove(confDir)
	}

	// remove functions
	log.Println("Removing functions from '" + gadgetName + "'")
	os.RemoveAll(gadgetDir + "/functions/")

	//find string directories in gadget
	stringsContents, _ := ioutil.ReadDir(gadgetDir + "/strings")
	for _, str := range stringsContents {
		stringDir := str.Name()
		//Remove string from config
		log.Println("Removing string dir '" + stringDir + "' from " + gadgetName)
		os.Remove(gadgetDir + "/strings/" + stringDir)
	}

	//And now remove the gadget itself
	log.Println("Removing gadget " + gadgetName)
	os.Remove(gadgetDir)

	return nil
}
