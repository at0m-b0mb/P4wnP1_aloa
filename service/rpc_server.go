//go:build linux
// +build linux

package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/improbable-eng/grpc-web/go/grpcweb"
	"github.com/mame82/P4wnP1_aloa/common"
	"github.com/mame82/P4wnP1_aloa/common_web"
	pb "github.com/mame82/P4wnP1_aloa/proto"
	"github.com/mame82/P4wnP1_aloa/service/auth"
	"github.com/mame82/P4wnP1_aloa/service/bluetooth"
	"golang.org/x/net/context"
	"golang.org/x/net/netutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var (
	rpcErrNoHid = errors.New("HIDScript engine disabled, as current USB configuration has mouse and keyboard disable")
)

const (
	cSTORE_PREFIX_WIFI_SETTINGS               = "ws_"
	cSTORE_PREFIX_USB_SETTINGS                = "usbs_"
	cSTORE_PREFIX_ETHERNET_INTERFACE_SETTINGS = "eis_"
	cSTORE_PREFIX_TRIGGER_ACTION_SET          = "tas_"
	cSTORE_PREFIX_BLUETOOTH_SETTINGS          = "bt_"
	cSTORE_PREFIX_MASTER_TEMPLATE             = "master_"
	cSTORE_STARTUP_MASTER_TEMPLATE            = "startup_master"
)

func NewRpcServerService(root *Service) *server {
	return &server{
		rootSvc: root,
	}
}

type server struct {
	rootSvc *Service

	listenAddrGrpc string
	listenAddrWeb  string

	// stopAPISocket closes the unix-socket listener (api_socket.go) and
	// removes the socket. Nil when the socket could not be made.
	stopAPISocket func()
}

// listImages lists a UMS image folder, treating an ABSENT folder as empty.
//
// # WHY ABSENT IS NOT AN ERROR HERE
//
// These two folders hold disk images the operator supplies. Having none is a
// completely ordinary state, and so is the folder not existing -- dist/ums
// ships with content and install.sh copies it, but a hand-installed device, a
// restored backup, or an operator who tidied up can all leave it gone.
//
// It used to return the raw ioutil.ReadDir error, which the bridge classifies
// as an internal server error. So the console's Storage page answered a
// perfectly normal "you have no disk images" with HTTP 500 and the text
// "open /usr/local/P4wnP1/ums/flashdrive: no such file or directory". Found
// by browsing every page of the console against the real service binary; the
// smoke test already asserts missing hardware reports 503 rather than 500,
// and this is the same principle one layer down.
//
// Logged rather than silent, so a genuinely broken install is still
// discoverable in the journal instead of looking like an empty library.
//
// ONCE, THOUGH. The line was unconditional, and these two RPCs are called
// every time the console's Storage page is opened -- so a device with no ums
// folder, which is the ordinary state this function exists to accept, wrote
// two journal lines per visit. Two SD-card writes for a non-error, and the
// line meant to flag a broken install buried in navigation noise, which is
// the opposite of discoverable. The latch below reports each folder once per
// episode: it is cleared by a successful listing, so a folder that is removed
// after having been read is reported again, and nothing else can un-latch it.
func listImages(dir string, exts ...string) ([]string, error) {
	names, err := ListFilesOfFolder(dir, exts...)
	if err != nil {
		if os.IsNotExist(err) {
			if _, logged := umsMissingLogged.LoadOrStore(dir, struct{}{}); !logged {
				log.Printf("UMS: image folder %s does not exist; reporting no images", dir)
			}
			return []string{}, nil
		}
		return nil, err
	}
	umsMissingLogged.Delete(dir)
	return names, nil
}

// umsMissingLogged holds the folders whose absence has already been reported.
// A sync.Map because the two listing RPCs are served on separate gRPC
// goroutines and can both find the same folder gone at the same moment.
var umsMissingLogged sync.Map

func (s *server) ListUmsImageFlashdrive(ctx context.Context, e *pb.Empty) (sa *pb.StringMessageArray, err error) {
	sa = &pb.StringMessageArray{}
	dir, exts := umsImageDir(false)
	scripts, err := listImages(dir, exts...)
	if err != nil {
		return sa, err
	}
	sa.MsgArray = scripts
	return
}

func (s *server) ListUmsImageCdrom(ctx context.Context, e *pb.Empty) (sa *pb.StringMessageArray, err error) {
	sa = &pb.StringMessageArray{}
	dir, exts := umsImageDir(true)
	scripts, err := listImages(dir, exts...)
	if err != nil {
		return sa, err
	}
	sa.MsgArray = scripts
	return
}

func (s *server) GetStartupMasterTemplate(ctx context.Context, e *pb.Empty) (msg *pb.StringMessage, err error) {
	msg = &pb.StringMessage{}
	err = s.rootSvc.SubSysDataStore.Get(cSTORE_STARTUP_MASTER_TEMPLATE, msg)
	fmt.Printf("Retrieved startup MasterTemplate name '%s'\n", msg.Msg)
	return
}

func (s *server) SetStartupMasterTemplate(ctx context.Context, msg *pb.StringMessage) (e *pb.Empty, err error) {
	fmt.Printf("Setting startup MasterTemplate name to '%s'\n", msg.Msg)
	e = &pb.Empty{}
	err = s.rootSvc.SubSysDataStore.Put(cSTORE_STARTUP_MASTER_TEMPLATE, msg, true)
	return
}

func (s *server) Shutdown(context.Context, *pb.Empty) (e *pb.Empty, err error) {
	e = &pb.Empty{}
	s.rootSvc.Shutdown()
	return
}

func (s *server) Reboot(context.Context, *pb.Empty) (e *pb.Empty, err error) {
	e = &pb.Empty{}
	s.rootSvc.Reboot()
	return
}

func (s *server) DeployTriggerActionSetUpdate(ctx context.Context, updateTas *pb.TriggerActionSet) (resultingTas *pb.TriggerActionSet, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_TRIGGER_ACTIONS))
	for _, updateTa := range updateTas.TriggerActions {
		// try to find the trigger action to update by ID
		fmt.Printf("Updating TriggerAction %d ...\n", updateTa.Id)
		if s.rootSvc.SubSysTriggerActions.UpdateTriggerAction(updateTa, false) != nil {
			fmt.Printf("Updating TriggerAction %d failed: %v\n", updateTa.Id, err)
			// coudln't find the given action, return with error
			return &s.rootSvc.SubSysTriggerActions.registeredTriggerActions, errors.New(fmt.Sprintf("Couldn't find trigger action with id %d", updateTa.Id))
		}
		fmt.Printf("Updating TriggerAction %d succeeded\n", updateTa.Id)
	}

	resultingTas = &s.rootSvc.SubSysTriggerActions.registeredTriggerActions
	return
}

func (s *server) GetAvailableGpios(context.Context, *pb.Empty) (res *pb.StringMessageArray, err error) {
	res = &pb.StringMessageArray{}
	res.MsgArray, err = s.rootSvc.SubSysGpio.GetAvailableGpioNames()
	return
}

// errSubsystemSkipped marks a subsystem that was not attempted because the
// hardware is not on this board. Wrapped, so the real reason still prints.
var errSubsystemSkipped = errors.New("subsystem not present")

// deployOutcome is what one subsystem's deploy meant. Three values, because
// two were not enough: see PartialDeployError.Succeeded.
type deployOutcome int

const (
	outcomeOK deployOutcome = iota
	outcomeSkipped
	outcomeFailed
)

// classifyDeploy turns a subsystem's error into one of the three outcomes.
func classifyDeploy(err error) deployOutcome {
	switch {
	case errors.Is(err, errSubsystemSkipped):
		return outcomeSkipped
	case err != nil:
		return outcomeFailed
	default:
		return outcomeOK
	}
}

// bluetoothDeployErr maps a Bluetooth deploy result to what it MEANS.
//
// Extracted so it can be tested. It was inline, and it returned nil for "no
// controller on this board" -- which `try` counted as a success, which made
// NothingDeployed() unreachable on a Pi Zero W, which made the whole
// fallback inert. A test that pins only the counting type cannot catch that;
// the defect is in this mapping, so this mapping is what has to be pinned.
func bluetoothDeployErr(e error) error {
	if e == bluetooth.ErrBtSvcNotAvailable {
		return fmt.Errorf("%w: %v", errSubsystemSkipped, e)
	}
	return e
}

// PartialDeployError reports that a master template WAS applied but that some
// of its subsystems failed. It is a distinct type so that callers can tell it
// apart from a failure to LOAD the template, which is a different situation
// calling for a different response.
//
// DeployMasterTemplate is deliberately best-effort per subsystem (see below),
// so "one subsystem failed" and "the template could not be loaded at all" are
// very different outcomes. The boot path could not tell them apart, because
// both arrived as a bare error, and it responded to either by registering the
// hardcoded fallback startup script.
//
// That script re-deploys USB, networking and the WiFi access point from values
// written into it years ago -- so a single failing subsystem silently UNDID
// every subsystem that had just come up correctly. On this fork it is how a
// device whose Bluetooth was not ready at sysinit ended up broadcasting the
// old 32-byte emoji SSID instead of the one in its own database, which in turn
// is why the panel could not build a scan-to-join QR for it.
//
// Observed on real hardware: DeployStoredBluetoothSettings("startup") returns
// a bare BlueZ "Failed" this early in boot, which is not ErrBtSvcNotAvailable
// and so was counted as a template failure.
type PartialDeployError struct {
	// Failures names each subsystem that did not come up, with its error.
	Failures []string
	// Skipped counts subsystems that were not attempted because the hardware
	// is not on this board. A skip is NOT a success, and conflating the two
	// is how the first version of this fix came to do nothing at all.
	Skipped int
	// Succeeded counts the subsystems that DID come up.
	//
	// WITHOUT THIS THE TYPE CANNOT ANSWER THE QUESTION IT EXISTS FOR.
	//
	// The first version carried Failures alone, and the boot path decided by
	// error TYPE: any *PartialDeployError meant "something is up, keep it".
	// But this error is built whenever len(failures) > 0, so "six of seven
	// succeeded" and "NONE of seven succeeded" were the same value, and both
	// suppressed the fallback. A device that deployed nothing therefore got
	// no fallback either -- no USB gadget, no DHCP, no access point, and
	// nothing that retries. Recovery meant pulling the SD card.
	//
	// That state is reachable on this appliance. datastore.Restore copies
	// keys one at a time in sorted order, each in its own synced
	// transaction, and runs ONLY when the database directory does not yet
	// exist -- so it never re-runs. The sort order in the shipped init.db is
	// master_startup, startup_master, tas_startup, usbs_startup,
	// ws_startup. Pull the power during the first-boot restore -- and the
	// normal way to switch this device off is to pull it out of a USB port
	// -- and you permanently keep the master template and the reflex set
	// while losing the USB and WiFi settings it names. Every hardware
	// subsystem then fails, the reflex deploy succeeds because it touches no
	// hardware, and the old code called that "partially deployed".
	//
	// AND THEN IT STILL DID NOT WORK, for a second reason. The Bluetooth
	// step returns nil to mean "no controller on this board, skip it", and
	// `try` counted every nil as a success. On a Pi Zero W the controller is
	// never up this early -- the service starts before sysinit.target -- so
	// Succeeded was at least 1 on EVERY boot of the shipped image, and
	// NothingDeployed() could not become true. The fallback this type exists
	// to trigger was unreachable on the only hardware it ships for.
	//
	// The evidence was in the journal the whole time, two lines apart:
	//
	//	master template: no Bluetooth on this board, skipping
	//	master template: bluetooth startup ok
	//
	// A skip now goes through errSubsystemSkipped and lands in Skipped.
	Succeeded int
	// Attempted counts the subsystems the template named.
	Attempted int
	// LinksAttempted and LinksUp count only the subsystems that can carry a
	// LINK to the device: the USB gadget and the WiFi radio.
	//
	// SUCCEEDED CANNOT ANSWER "CAN AN OPERATOR STILL REACH THIS DEVICE".
	//
	// It counts any of seven unrelated things, so "a DHCP server came up on
	// wlan0" or "the reflex set loaded" is enough to make Succeeded nonzero
	// on a boot where nothing an operator can connect to came up at all.
	// Concretely: a startup USB template with use_UMS whose backing image
	// is no longer on disk -- routine, see umsBackingPath and the empty
	// disk-image library -- fails, and if the WiFi template fails too
	// (no wlan0, a radio still rfkill'd at sysinit) the device boots with
	// Succeeded in the single digits, the fallback suppressed, nothing
	// presented to the attached host and no access point. Recovery means
	// pulling the SD card.
	//
	// A skipped link does not exist: only Bluetooth can skip, and Bluetooth
	// is not a link.
	LinksAttempted int
	LinksUp        int
}

func (e *PartialDeployError) Error() string {
	if e.Attempted == 0 {
		return "master template named no subsystems, so nothing was deployed"
	}
	skipped := ""
	if e.Skipped > 0 {
		skipped = fmt.Sprintf(", %d skipped", e.Skipped)
	}
	link := ""
	if e.NoLinkDeployed() {
		link = ", NO LINK -- neither the USB gadget nor the WiFi radio came up"
	}
	why := strings.Join(e.Failures, "; ")
	if why == "" {
		why = "nothing reported a failure and nothing came up"
	}
	return fmt.Sprintf("master template partially deployed (%d of %d subsystems up%s%s) -- %s",
		e.Succeeded, e.Attempted, skipped, link, why)
}

// NothingDeployed reports that every subsystem the template named failed.
func (e *PartialDeployError) NothingDeployed() bool { return e.Succeeded == 0 }

// NoLinkDeployed reports that the template named at least one subsystem that
// can carry a link -- the USB gadget or the WiFi radio -- and that none of
// them came up.
//
// This is the question the boot fallback actually has to answer, and
// NothingDeployed() cannot: see the note on LinksAttempted. It is guarded on
// LinksAttempted > 0 so that an error carrying no link counts at all -- a
// hand-built value in a test, or one from a future caller -- reports false
// and leaves the decision to NothingDeployed() rather than inventing an
// answer. Both counters are set in one place, DeployMasterTemplate's try(),
// so a real deploy cannot omit them.
func (e *PartialDeployError) NoLinkDeployed() bool {
	return e.LinksAttempted > 0 && e.LinksUp == 0
}

func (s *server) DeployMasterTemplate(ctx context.Context, mt *pb.MasterTemplate) (e *pb.Empty, err error) {
	e = &pb.Empty{}

	// BEST EFFORT, AND USB FIRST.
	//
	// This used to deploy five subsystems in order -- reflexes, network,
	// Bluetooth, USB, WiFi -- and `return` on the first failure. USB was
	// fourth. So anything earlier going wrong left the device with no USB
	// gadget at all, which on this appliance is the only link most operators
	// have to it.
	//
	// The Bluetooth step was worse than that. Its error went into a LOCAL
	// variable btErr, and the failure branch then ran a bare `return`, which
	// returns the NAMED return value err -- still nil from the previous
	// successful step. So a Bluetooth failure reported SUCCESS and silently
	// skipped USB and WiFi. On a Pi Zero W, whose Bluetooth is frequently
	// not up when this runs, that is a device that boots, says everything is
	// fine, and presents nothing to the host. It cost a whole evening of
	// chasing a "USB bug" that was a Bluetooth bug wearing a nil error.
	//
	// Now: every subsystem is attempted whatever the others did, USB goes
	// first because it is the lifeline, and the errors are collected and
	// returned together. A boot-time template should bring up as much as it
	// can and say what it could not -- not stop at the first obstacle and
	// leave the operator with a brick.
	var failures []string
	succeeded, skipped, attempted := 0, 0, 0
	// Counted separately, because "how many subsystems came up" and "can an
	// operator still reach this device" are different questions and the boot
	// fallback needs the second one. See PartialDeployError.LinksAttempted.
	linksAttempted, linksUp := 0, 0
	// THREE outcomes, not two. A subsystem whose hardware is absent is
	// neither a failure nor a success, and counting it as either breaks a
	// caller: as a failure it would trigger the destructive fallback on
	// every boot of a board with no Bluetooth, and as a SUCCESS -- which is
	// what it used to be -- it makes "nothing deployed" unreachable and the
	// fallback inert. See the note on PartialDeployError.Succeeded.
	//
	// link says this subsystem can carry a link to the device -- the USB
	// gadget or the WiFi radio. Named at the call site rather than guessed
	// from `what`, which carries the operator's template name.
	try := func(what string, link bool, fn func() error) {
		attempted++
		if link {
			linksAttempted++
		}
		err := fn()
		switch classifyDeploy(err) {
		case outcomeSkipped:
			skipped++
			log.Printf("master template: %s skipped -- %v", what, errors.Unwrap(err))
		case outcomeFailed:
			log.Printf("master template: %s FAILED: %v", what, err)
			failures = append(failures, fmt.Sprintf("%s: %v", what, err))
		default:
			succeeded++
			if link {
				linksUp++
			}
			log.Printf("master template: %s ok", what)
		}
	}

	if len(mt.TemplateNameUsb) > 0 {
		try("USB "+mt.TemplateNameUsb, true, func() error {
			_, e := s.DeployStoredUSBSettings(ctx, &pb.StringMessage{Msg: mt.TemplateNameUsb})
			return e
		})
	}
	if len(mt.TemplateNameTriggerActions) > 0 {
		try("reflexes "+mt.TemplateNameTriggerActions, false, func() error {
			_, e := s.DeployStoredTriggerActionSetReplace(ctx, &pb.StringMessage{Msg: mt.TemplateNameTriggerActions})
			return e
		})
	}
	// Who holds the radio, asked once, and only for the service's own startup
	// deploy. See wifi_os_held.go.
	osHoldsWifi, osWhy := false, ""
	if isBootDeploy(ctx) {
		osHoldsWifi, osWhy = probeNetworkManagerHoldsWifi(WIFI_ETHERNET_IFACE_NAME)
	}

	for _, nnw := range mt.TemplateNamesNetwork {
		name := nnw
		// The access point's DHCP server goes with the access point: on an
		// interface the OS holds it would serve the operator's own LAN.
		if osHoldsWifi {
			if eis, gerr := s.GetStoredEthernetInterfaceSettings(ctx, &pb.StringMessage{Msg: name}); gerr == nil && eis.Name == WIFI_ETHERNET_IFACE_NAME {
				log.Printf("master template: network %s left alone -- %s", name, osWhy)
				continue
			}
		}
		try("network "+name, false, func() error {
			_, e := s.DeployStoredEthernetInterfaceSettings(ctx, &pb.StringMessage{Msg: name})
			return e
		})
	}
	if len(mt.TemplateNameBluetooth) > 0 {
		try("bluetooth "+mt.TemplateNameBluetooth, false, func() error {
			_, e := s.DeployStoredBluetoothSettings(ctx, &pb.StringMessage{Msg: mt.TemplateNameBluetooth})
			// No Bluetooth hardware is a fact about the board, not a
			// failure of the template.
			// Skipped, NOT deployed. Returning nil here counted it as a
			// success for two releases and made the fallback inert.
			return bluetoothDeployErr(e)
		})
	}
	if len(mt.TemplateNameWifi) > 0 && osHoldsWifi {
		// Skipped, and counted as a link that is UP: the radio carries the
		// network the OS joined, which is a way in. The fallback script
		// exists to make a device reachable and could only fight the OS for
		// this radio (it leaves wlan0 alone too, for the same reason), so a
		// failed USB gadget beside it is reported, not "repaired" -- the rule
		// startupNeedsFallback already applies to one link up, one down.
		attempted++
		skipped++
		linksAttempted++
		linksUp++
		log.Printf("master template: wifi %s left alone -- %s", mt.TemplateNameWifi, osWhy)
		// Configured, not deployed: GetWiFiState still has to report the
		// access point's name and key, because the panel's join code and its
		// sharing hotspot both take them from there. Left empty, the hotspot
		// had nothing to broadcast.
		if ws, gerr := s.GetStoredWifiSettings(ctx, &pb.StringMessage{Msg: mt.TemplateNameWifi}); gerr != nil {
			log.Printf("master template: could not read wifi %s to record it: %v", mt.TemplateNameWifi, gerr)
		} else if s.rootSvc.SubSysWifi != nil {
			s.rootSvc.SubSysWifi.AdoptSettings(ws)
		}
	} else if len(mt.TemplateNameWifi) > 0 {
		try("wifi "+mt.TemplateNameWifi, true, func() error {
			_, e := s.DeployStoredWifiSettings(ctx, &pb.StringMessage{Msg: mt.TemplateNameWifi})
			return e
		})
	}

	// A deploy where NOTHING came up is reported even when nothing strictly
	// "failed" -- every subsystem skipped is still a device with nothing on
	// it, and the caller needs to hear that so the fallback can run.
	//
	// INCLUDING A TEMPLATE THAT NAMES NOTHING. With every name empty no
	// `try` runs, attempted and succeeded are both 0, nothing fails -- and
	// this used to return nil, so the journal read "master template
	// deployed successfully" for a device that booted with no USB gadget,
	// no DHCP and no access point, with the fallback suppressed because a
	// nil error needs no fallback. The guard was `attempted > 0 &&
	// succeeded == 0`, which is the one state the counting could not
	// express. The console refuses to store such a loadout and so does
	// StoreMasterTemplate now, but the service accepts a deploy from any
	// authenticated caller, so it is reported here as what it is.
	if len(failures) > 0 || succeeded == 0 {
		err = &PartialDeployError{
			Failures: failures, Succeeded: succeeded,
			Skipped: skipped, Attempted: attempted,
			LinksAttempted: linksAttempted, LinksUp: linksUp,
		}
		return e, err
	}

	fmt.Println("... master template deployed successfully")
	return
}

// masterTemplateNamesNothing reports that a loadout names no stored template
// for any subsystem -- counting only non-empty names, because an empty string
// in the network list is a name of nothing too.
func masterTemplateNamesNothing(mt *pb.MasterTemplate) bool {
	if mt == nil {
		return true
	}
	for _, n := range mt.TemplateNamesNetwork {
		if len(n) > 0 {
			return false
		}
	}
	return len(mt.TemplateNameUsb) == 0 &&
		len(mt.TemplateNameWifi) == 0 &&
		len(mt.TemplateNameBluetooth) == 0 &&
		len(mt.TemplateNameTriggerActions) == 0
}

func (s *server) StoreMasterTemplate(ctx context.Context, r *pb.RequestMasterTemplateStorage) (e *pb.Empty, err error) {
	e = &pb.Empty{}

	// REFUSED, rather than stored as a configuration that configures
	// nothing. Such a loadout sits in the list looking like one, and set as
	// the boot loadout it brings up no USB gadget, no DHCP and no access
	// point. The console's own editor refuses it client-side; this is the
	// same rule on the side that cannot be bypassed.
	if masterTemplateNamesNothing(r.Template) {
		return e, errors.New("this loadout names no templates, so deploying it would " +
			"configure nothing -- name at least one subsystem")
	}

	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_STORED_GLOBAL_SETTINGS_LIST))
	err = s.rootSvc.SubSysDataStore.Put(cSTORE_PREFIX_MASTER_TEMPLATE+r.TemplateName, r.Template, true)
	return

}

func (s *server) GetStoredMasterTemplate(ctx context.Context, templateName *pb.StringMessage) (result *pb.MasterTemplate, err error) {
	result = &pb.MasterTemplate{}
	err = s.rootSvc.SubSysDataStore.Get(cSTORE_PREFIX_MASTER_TEMPLATE+templateName.Msg, result)
	return
}

func (s *server) DeployStoredMasterTemplate(ctx context.Context, templateName *pb.StringMessage) (re *pb.MasterTemplate, err error) {
	re, err = s.GetStoredMasterTemplate(ctx, templateName)
	if err != nil {
		return
	}
	_, err = s.DeployMasterTemplate(ctx, re)
	return
}

func (s *server) DeleteStoredMasterTemplate(ctx context.Context, templateName *pb.StringMessage) (e *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_STORED_GLOBAL_SETTINGS_LIST))
	e = &pb.Empty{}
	err = s.rootSvc.SubSysDataStore.Delete(cSTORE_PREFIX_MASTER_TEMPLATE + templateName.Msg)
	return
}

func (s *server) ListStoredMasterTemplate(ctx context.Context, e *pb.Empty) (sa *pb.StringMessageArray, err error) {
	sa = &pb.StringMessageArray{}
	res, err := s.rootSvc.SubSysDataStore.KeysPrefix(cSTORE_PREFIX_MASTER_TEMPLATE, true)
	if err != nil {
		return sa, err
	}
	sa.MsgArray = res
	return
}

func (s *server) WaitTriggerGroupReceive(rpcCtx context.Context, triggerGR *pb.TriggerGroupReceive) (e *pb.Empty, err error) {
	e = &pb.Empty{}
	triggerVal := triggerGR.Value
	triggerGroupName := triggerGR.GroupName

	//register a proper event listener
	evtRcv := s.rootSvc.SubSysEvent.RegisterReceiver(common_web.EVT_TRIGGER)
	defer evtRcv.Cancel()

Outer:
	for {
		select {
		case evt := <-evtRcv.EventQueue:
			// avoid consuming empty messages, because channel is closed
			if evt == nil {
				break Outer // abort loop on "nil" event, as this indicates the EventQueue channel has been closed
			}
			// check if received trigger event applies to TriggerGroupReceive
			if ttEvt := common_web.EvtTriggerType(evt.Values[0].GetTint64()); ttEvt == common_web.TRIGGER_EVT_TYPE_GROUP_RECEIVE {
				evGroupName, evValue, err := DeconstructEventTriggerGroupReceive(evt)
				if err != nil {
					continue // error parsing as groupReceiveEvent --> ignore
				}
				//check if group matches
				if evGroupName != triggerGroupName {
					continue // don't handle on group mismatch, but return without error
				}
				// check if received value matches
				if evValue != triggerVal {
					continue // don't handle on value mismatch, but return without error
				}

				//consume remaining events (shouldn't be necessary)
				//for len(evtRcv.EventQueue) > 0 { <- evtRcv.EventQueue }

				// if here, we have a hit and exit the loop without error
				break Outer
			}
		case <-evtRcv.Ctx.Done():
			// evvent Receiver cancelled or unregistered
			err = errors.New("EventListener for WaitTriggerGroupReceive aborted")
			break Outer
		case <-rpcCtx.Done():
			// evvent Receiver cancelled or unregistered
			err = errors.New("RPC call to WaitTriggerGroupReceive aborted")
			break Outer
		}
	}

	/*
		if err != nil {
			fmt.Println("Aborted")
		}
	*/
	return
}

func (s *server) FireActionGroupSend(ctx context.Context, gs *pb.ActionGroupSend) (e *pb.Empty, err error) {
	e = &pb.Empty{}
	s.rootSvc.SubSysEvent.Emit(ConstructEventTriggerGroupReceive(gs.GroupName, gs.Value))
	return
}

func (s *server) DeployBluetoothSettings(ctx context.Context, settings *pb.BluetoothSettings) (resultSettings *pb.BluetoothSettings, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_BLUETOOTH))
	//Overwrite default settings, in case the bluetooth sub system comes up later
	// (validated there: nothing half-formed is stored for the startup
	// goroutine to trip over later)
	if err = s.rootSvc.SubSysBluetooth.ReplaceDefaultSettings(settings); err != nil {
		return &pb.BluetoothSettings{}, err
	}

	as := settings.As
	ci := settings.Ci
	resultSettings = &pb.BluetoothSettings{}
	resultSettings.Ci, err = s.DeployBluetoothControllerInformation(ctx, ci)
	if err != nil {
		resultSettings.As, _ = s.GetBluetoothAgentSettings(ctx, &pb.Empty{})
		return
	}
	resultSettings.As, err = s.DeployBluetoothAgentSettings(ctx, as)
	return
}

func (s *server) StoreBluetoothSettings(ctx context.Context, req *pb.BluetoothRequestSettingsStorage) (e *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_STORED_BLUETOOTH_SETTINGS_LIST))
	e = &pb.Empty{}
	err = s.rootSvc.SubSysDataStore.Put(cSTORE_PREFIX_BLUETOOTH_SETTINGS+req.TemplateName, req.Settings, true)
	return
}

func (s *server) GetStoredBluetoothSettings(ctx context.Context, templateName *pb.StringMessage) (result *pb.BluetoothSettings, err error) {
	result = &pb.BluetoothSettings{}
	err = s.rootSvc.SubSysDataStore.Get(cSTORE_PREFIX_BLUETOOTH_SETTINGS+templateName.Msg, result)
	return
}

func (s *server) DeployStoredBluetoothSettings(ctx context.Context, templateName *pb.StringMessage) (e *pb.BluetoothSettings, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_BLUETOOTH))
	bts, err := s.GetStoredBluetoothSettings(ctx, templateName)
	if err != nil {
		return bts, err
	}
	return s.DeployBluetoothSettings(ctx, bts)
}

func (s *server) DeleteStoredBluetoothSettings(ctx context.Context, templateName *pb.StringMessage) (e *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_STORED_BLUETOOTH_SETTINGS_LIST))
	e = &pb.Empty{}
	err = s.rootSvc.SubSysDataStore.Delete(cSTORE_PREFIX_BLUETOOTH_SETTINGS + templateName.Msg)
	return
}

func (s *server) StoreDeployedBluetoothSettings(ctx context.Context, templateName *pb.StringMessage) (e *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_STORED_BLUETOOTH_SETTINGS_LIST))
	e = &pb.Empty{}
	currentSettings := &pb.BluetoothSettings{}
	currentSettings.Ci, err = s.GetBluetoothControllerInformation(ctx, e)
	if err != nil {
		return e, err
	}
	currentSettings.As, err = s.GetBluetoothAgentSettings(ctx, e)
	if err != nil {
		return e, err
	}

	return s.StoreBluetoothSettings(ctx, &pb.BluetoothRequestSettingsStorage{
		Settings:     currentSettings,
		TemplateName: templateName.Msg,
	})
}

func (s *server) ListStoredBluetoothSettings(ctx context.Context, e *pb.Empty) (sa *pb.StringMessageArray, err error) {
	sa = &pb.StringMessageArray{}
	res, err := s.rootSvc.SubSysDataStore.KeysPrefix(cSTORE_PREFIX_BLUETOOTH_SETTINGS, true)
	if err != nil {
		return sa, err
	}
	sa.MsgArray = res
	return
}

func (s *server) DeleteStoredUSBSettings(ctx context.Context, name *pb.StringMessage) (e *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_STORED_USB_SETTINGS_LIST))
	e = &pb.Empty{}
	err = s.rootSvc.SubSysDataStore.Delete(cSTORE_PREFIX_USB_SETTINGS + name.Msg)
	return
}

func (s *server) DeleteStoredWifiSettings(ctx context.Context, name *pb.StringMessage) (e *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_STORED_WIFI_SETTINGS_LIST))
	e = &pb.Empty{}
	err = s.rootSvc.SubSysDataStore.Delete(cSTORE_PREFIX_WIFI_SETTINGS + name.Msg)
	return
}

func (s *server) DeleteStoredEthernetInterfaceSettings(ctx context.Context, name *pb.StringMessage) (e *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_STORED_ETHERNET_INTERFACE_SETTINGS_LIST))
	e = &pb.Empty{}
	err = s.rootSvc.SubSysDataStore.Delete(cSTORE_PREFIX_ETHERNET_INTERFACE_SETTINGS + name.Msg)
	return
}

func (s *server) DeleteStoredTriggerActionSet(ctx context.Context, name *pb.StringMessage) (e *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_STORED_TRIGGER_ACTION_SETS_LIST))
	e = &pb.Empty{}
	err = s.rootSvc.SubSysDataStore.Delete(cSTORE_PREFIX_TRIGGER_ACTION_SET + name.Msg)
	return
}

func (s *server) DBBackup(ctx context.Context, filename *pb.StringMessage) (e *pb.Empty, err error) {
	e = &pb.Empty{}
	fname := filename.Msg
	ext := filepath.Ext(fname)
	if lext := strings.ToLower(ext); lext != ".db" {
		fname = fname + ".db"
	}

	// The filename came straight off the wire and was concatenated onto the
	// backup directory, so "../../../etc/whatever.db" wrote wherever it liked
	// -- and a symlink in the backup directory sent an ordinary-looking name
	// anywhere at all. Route it through the same containment as every other
	// file RPC, which resolves symlinks rather than only cleaning the string.
	safePath, err := safeJoinUnderBase(common.PATH_DATA_STORE_BACKUP, fname)
	if err != nil {
		return e, err
	}
	err = s.rootSvc.SubSysDataStore.Backup(safePath)
	return
}

func (s *server) DBRestore(ctx context.Context, filename *pb.StringMessage) (e *pb.Empty, err error) {
	fmt.Println("DB restore: ", filename.Msg)
	e = &pb.Empty{}
	fname := filename.Msg
	ext := filepath.Ext(fname)
	if lext := strings.ToLower(ext); lext != ".db" {
		fname = fname + ".db"
	}
	// Same containment as DBBackup: the name came off the wire, and
	// "../../somewhere/x.db" or a symlink in the backup folder used to load
	// any file the root service could read. And only a regular file -- a FIFO
	// planted under that name makes the open block forever, holding the RPC.
	safePath, err := safeJoinUnderBase(common.PATH_DATA_STORE_BACKUP, fname)
	if err != nil {
		return e, err
	}
	if fi, serr := os.Stat(safePath); serr != nil {
		return e, serr
	} else if !fi.Mode().IsRegular() {
		return e, fmt.Errorf("backup %q is not a regular file", filename.Msg)
	}
	err = s.rootSvc.SubSysDataStore.Restore(safePath, true)
	return
}

func (s *server) ListStoredDBBackups(ctx context.Context, e *pb.Empty) (ma *pb.StringMessageArray, err error) {
	ma = &pb.StringMessageArray{}
	scripts, err := ListFilesOfFolder(common.PATH_DATA_STORE_BACKUP, ".db")
	if err != nil {
		return ma, err
	}
	ma.MsgArray = scripts
	return
}

func (s *server) GetBluetoothAgentSettings(ctx context.Context, e *pb.Empty) (as *pb.BluetoothAgentSettings, err error) {
	return s.rootSvc.SubSysBluetooth.GetBluetoothAgentSettings()
}

func (s *server) DeployBluetoothAgentSettings(ctx context.Context, src *pb.BluetoothAgentSettings) (res *pb.BluetoothAgentSettings, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_BLUETOOTH))
	return s.rootSvc.SubSysBluetooth.DeployBluetoothAgentSettings(src)
}

// Unused, Server services are deployed via BluetoothControllerInformation
func (s *server) SetBluetoothNetworkService(ctx context.Context, btNwSvc *pb.BluetoothNetworkService) (e *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_BLUETOOTH))
	e = &pb.Empty{}
	err = s.rootSvc.SubSysBluetooth.DeployBluetoothNetworkService(btNwSvc)
	return
}

func (s *server) DeployBluetoothControllerInformation(ctx context.Context, newBtCiRpc *pb.BluetoothControllerInformation) (updateBtCiRpc *pb.BluetoothControllerInformation, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_BLUETOOTH))
	return s.rootSvc.SubSysBluetooth.DeployBluetoothControllerInformation(newBtCiRpc)
}

func (s *server) GetBluetoothControllerInformation(ctx context.Context, e *pb.Empty) (res *pb.BluetoothControllerInformation, err error) {
	res = &pb.BluetoothControllerInformation{}
	return s.rootSvc.SubSysBluetooth.GetControllerInformation()
}

func (s *server) StoreUSBSettings(ctx context.Context, r *pb.USBRequestSettingsStorage) (e *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_STORED_USB_SETTINGS_LIST))
	e = &pb.Empty{}
	err = s.rootSvc.SubSysDataStore.Put(cSTORE_PREFIX_USB_SETTINGS+r.TemplateName, r.Settings, true)
	return
}

func (s *server) GetStoredUSBSettings(ctx context.Context, m *pb.StringMessage) (gs *pb.GadgetSettings, err error) {
	gs = &pb.GadgetSettings{}
	err = s.rootSvc.SubSysDataStore.Get(cSTORE_PREFIX_USB_SETTINGS+m.Msg, gs)
	return
}

func (s *server) DeployStoredUSBSettings(ctx context.Context, m *pb.StringMessage) (st *pb.GadgetSettings, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_USB))
	ws, err := s.GetStoredUSBSettings(ctx, m)
	if err != nil {
		return &pb.GadgetSettings{}, err
	}
	st, err = s.DeployGadgetSetting(ctx, ws)
	return
}

// hardwareUnavailable classifies an error that means "this hardware is not
// present or not configured" as codes.Unavailable rather than letting it
// become codes.Unknown and, over HTTP, a 500.
//
// A 500 asserts that the SERVICE is broken. On a board with no USB device
// controller bound, no WiFi adapter or no Bluetooth controller -- which is a
// normal, supported state for this device -- the service is working perfectly
// and the hardware simply is not there. Reporting that as an internal fault
// misleads an operator reading logs and misleads anything that retries on 5xx.
//
// Everything that is NOT one of these sentinels is passed through untouched,
// so a genuine bug still surfaces as one. That distinction is the whole point;
// a blanket conversion would be worse than the original problem.
func hardwareUnavailable(err error) error {
	if err == nil {
		return nil
	}
	for _, sentinel := range []error{
		ErrUsbNotUsable,
		ErrHidNotUsable,
		bluetooth.ErrBtSvcNotAvailable,
	} {
		if errors.Is(err, sentinel) {
			return status.Error(codes.Unavailable, err.Error())
		}
	}
	return err
}

// usbStatus is the USB-specific spelling, kept for call-site readability.
func usbStatus(err error) error { return hardwareUnavailable(err) }

func (s *server) StoreDeployedUSBSettings(ctx context.Context, m *pb.StringMessage) (e *pb.Empty, err error) {
	gstate, err := s.rootSvc.SubSysUSB.ParseGadgetState(USB_GADGET_NAME)
	if err != nil {
		return &pb.Empty{}, usbStatus(err)
	}

	return s.StoreUSBSettings(ctx, &pb.USBRequestSettingsStorage{
		Settings:     gstate,
		TemplateName: m.Msg,
	})
}

func (s *server) ListStoredUSBSettings(ctx context.Context, e *pb.Empty) (sa *pb.StringMessageArray, err error) {
	sa = &pb.StringMessageArray{}
	res, err := s.rootSvc.SubSysDataStore.KeysPrefix(cSTORE_PREFIX_USB_SETTINGS, true)
	if err != nil {
		return sa, err
	}
	sa.MsgArray = res
	return
}

func (s *server) ListStoredHIDScripts(context.Context, *pb.Empty) (sa *pb.StringMessageArray, err error) {
	sa = &pb.StringMessageArray{}
	scripts, err := ListFilesOfFolder(common.PATH_HID_SCRIPTS, ".js", ".javascript")
	if err != nil {
		return sa, err
	}
	sa.MsgArray = scripts
	return
}

func (s *server) ListStoredBashScripts(context.Context, *pb.Empty) (sa *pb.StringMessageArray, err error) {
	sa = &pb.StringMessageArray{}
	scripts, err := ListFilesOfFolder(common.PATH_BASH_SCRIPTS, ".sh", ".bash")
	if err != nil {
		return sa, err
	}
	sa.MsgArray = scripts
	return
}

func (s *server) DeployStoredTriggerActionSetReplace(ctx context.Context, msg *pb.StringMessage) (tas *pb.TriggerActionSet, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_TRIGGER_ACTIONS))
	// load set from store
	tas = &pb.TriggerActionSet{}
	err = s.rootSvc.SubSysDataStore.Get(cSTORE_PREFIX_TRIGGER_ACTION_SET+msg.Msg, tas)
	if err != nil {
		return
	}

	return s.DeployTriggerActionSetReplace(ctx, tas)
}

func (s *server) DeployStoredTriggerActionSetAdd(ctx context.Context, msg *pb.StringMessage) (tas *pb.TriggerActionSet, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_TRIGGER_ACTIONS))
	// load set from store
	tas = &pb.TriggerActionSet{}
	err = s.rootSvc.SubSysDataStore.Get(cSTORE_PREFIX_TRIGGER_ACTION_SET+msg.Msg, tas)
	if err != nil {
		return
	}

	return s.DeployTriggerActionSetAdd(ctx, tas)
}

func (s *server) StoreTriggerActionSet(ctx context.Context, set *pb.TriggerActionSet) (e *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_STORED_TRIGGER_ACTION_SETS_LIST))
	e = &pb.Empty{}
	err = s.rootSvc.SubSysDataStore.Put(cSTORE_PREFIX_TRIGGER_ACTION_SET+set.Name, set, true)
	return
}

func (s *server) ListStoredTriggerActionSets(ctx context.Context, e *pb.Empty) (tas *pb.StringMessageArray, err error) {
	tas = &pb.StringMessageArray{}
	res, err := s.rootSvc.SubSysDataStore.KeysPrefix(cSTORE_PREFIX_TRIGGER_ACTION_SET, true)
	if err != nil {
		return tas, err
	}
	tas.MsgArray = res
	return
}

func (s *server) GetDeployedTriggerActionSet(context.Context, *pb.Empty) (*pb.TriggerActionSet, error) {
	return s.rootSvc.SubSysTriggerActions.GetCurrentTriggerActionSet(), nil
}

func (s *server) DeployTriggerActionSetReplace(ctx context.Context, tas *pb.TriggerActionSet) (resTas *pb.TriggerActionSet, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_TRIGGER_ACTIONS))
	// Clear old set, but keep immutables
	s.rootSvc.SubSysTriggerActions.ClearTriggerActions(true)
	// Add the new set
	_, err = s.DeployTriggerActionSetAdd(ctx, tas)
	if err != nil {
		return s.rootSvc.SubSysTriggerActions.GetCurrentTriggerActionSet(), err
	}
	return s.GetDeployedTriggerActionSet(ctx, &pb.Empty{})
}

func (s *server) DeployTriggerActionSetAdd(ctx context.Context, tas *pb.TriggerActionSet) (resTas *pb.TriggerActionSet, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_TRIGGER_ACTIONS))
	addedTA := make([]*pb.TriggerAction, 0)
	for _, ta := range tas.TriggerActions {
		// we don't allow adding immutable settings via RPC call
		if !ta.Immutable {
			added, err := s.rootSvc.SubSysTriggerActions.AddTriggerAction(ta)
			if err != nil {
				return s.rootSvc.SubSysTriggerActions.GetCurrentTriggerActionSet(), err
			}
			addedTA = append(addedTA, added)
		}
	}

	resTas = &pb.TriggerActionSet{TriggerActions: addedTA, Name: "Added TriggerActions"}
	return
}

func (s *server) DeployTriggerActionSetRemove(ctx context.Context, removeTas *pb.TriggerActionSet) (removedTas *pb.TriggerActionSet, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_TRIGGER_ACTIONS))
	removedOnes := make([]*pb.TriggerAction, 0)
	for _, removeTa := range removeTas.TriggerActions {
		removed, err := s.rootSvc.SubSysTriggerActions.RemoveTriggerAction(removeTa)
		if err != nil {
			return s.rootSvc.SubSysTriggerActions.GetCurrentTriggerActionSet(), err
		}
		removedOnes = append(removedOnes, removed)
	}

	removedTas = &pb.TriggerActionSet{TriggerActions: removedOnes, Name: "removed TriggerActions"}
	return
}

func (s *server) Start() error {
	return nil
}

func (s *server) Stop() error {
	return nil
}

func (s *server) StoreDeployedWifiSettings(ctx context.Context, m *pb.StringMessage) (e *pb.Empty, err error) {
	//defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_STORED_WIFI_SETTINGS_LIST))
	cur := wifiCurrentSettings(s)
	if cur == nil {
		// There is nothing deployed to store. Without this the nil travelled
		// into the datastore and surfaced as "proto: Marshal called with nil",
		// which tells an operator nothing. Says the real reason instead.
		return &pb.Empty{}, status.Error(codes.Unavailable,
			"there are no deployed WiFi settings to store; "+errWifiUnavailable)
	}
	return s.StoreWifiSettings(ctx, &pb.WifiRequestSettingsStorage{
		Settings:     cur,
		TemplateName: m.Msg,
	})
}

func (s *server) DeployStoredWifiSettings(ctx context.Context, m *pb.StringMessage) (st *pb.WiFiState, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_WIFI))
	ws, err := s.GetStoredWifiSettings(ctx, m)
	if err != nil {
		return &pb.WiFiState{}, err
	}
	return s.DeployWiFiSettings(ctx, ws)
}

func (s *server) StoreWifiSettings(ctx context.Context, r *pb.WifiRequestSettingsStorage) (e *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_STORED_WIFI_SETTINGS_LIST))
	e = &pb.Empty{}
	err = s.rootSvc.SubSysDataStore.Put(cSTORE_PREFIX_WIFI_SETTINGS+r.TemplateName, r.Settings, true)
	return
}

func (s *server) GetStoredWifiSettings(ctx context.Context, m *pb.StringMessage) (ws *pb.WiFiSettings, err error) {
	ws = &pb.WiFiSettings{}
	err = s.rootSvc.SubSysDataStore.Get(cSTORE_PREFIX_WIFI_SETTINGS+m.Msg, ws)
	return
}

func (s *server) ListStoredWifiSettings(ctx context.Context, e *pb.Empty) (sa *pb.StringMessageArray, err error) {
	sa = &pb.StringMessageArray{}
	res, err := s.rootSvc.SubSysDataStore.KeysPrefix(cSTORE_PREFIX_WIFI_SETTINGS, true)
	if err != nil {
		return sa, err
	}
	sa.MsgArray = res
	return
}

func (s *server) DeployWiFiSettings(ctx context.Context, wset *pb.WiFiSettings) (wstate *pb.WiFiState, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_WIFI))
	if s.rootSvc.SubSysWifi == nil {
		return nil, status.Error(codes.Unavailable, errWifiUnavailable)
	}
	return s.rootSvc.SubSysWifi.DeploySettings(wset)
}

func (s *server) GetWiFiState(ctx context.Context, empty *pb.Empty) (wstate *pb.WiFiState, err error) {
	// Update state before transmitting back
	if s.rootSvc.SubSysWifi == nil {
		return nil, status.Error(codes.Unavailable, errWifiUnavailable)
	}
	return s.rootSvc.SubSysWifi.StateSnapshot(), nil
}

// ListenWiFiStateChanges was never implemented and its body was
// `panic("implement me")`. grpc-go does not recover panics raised inside a
// handler, so any authenticated caller -- and, once the JSON API landed, any
// HTTP client that could reach /api/v1/rpc/ListenWiFiStateChanges -- could
// take the entire service down with a single request. An honest Unimplemented
// is the correct answer until it is written.
func (s *server) ListenWiFiStateChanges(ctx context.Context, empty *pb.Empty) (wstate *pb.WiFiState, err error) {
	return nil, status.Error(codes.Unimplemented, "ListenWiFiStateChanges is not implemented; poll GetWiFiState or subscribe to the event stream instead")
}

func (s *server) EchoRequest(ctx context.Context, req *pb.StringMessage) (resp *pb.StringMessage, err error) {
	return &pb.StringMessage{Msg: req.Msg}, nil
}

func (s *server) EventListen(eReq *pb.EventRequest, eStream pb.P4WNP1_EventListenServer) (err error) {
	//ToDo: check dependency from state (EvMgr initialized)
	// The browser event stream only displays events, so it is the one receiver
	// that may lose them rather than stall the dispatcher for everything else.
	rcv := s.rootSvc.SubSysEvent.RegisterReceiverDroppable(eReq.ListenType)

	for {
		select {
		case ev := <-rcv.EventQueue:
			//fmt.Printf("Event dequed to send: %+v\n", ev)

			//send Event to stream
			err = eStream.Send(ev)
			if err != nil {
				rcv.Cancel()
				log.Println(err)
				return err
			}

		case <-eStream.Context().Done():
			fmt.Println("Receiver aborted ...")
			rcv.Cancel()
			return errors.New("Event listening request aborted")
		case <-rcv.Ctx.Done():
			return errors.New("Service stopped event manager")
		}
	}
}

// resolveAccessibleFolder maps a (folder, filename) pair from a gRPC file IO
// request to a path-traversal-safe absolute path and the permission bits to
// use. Returns an error if the filename escapes the chosen folder.
func resolveAccessibleFolder(folder pb.AccessibleFolder, filename string) (string, os.FileMode, error) {
	var base string
	var perm os.FileMode
	switch folder {
	case pb.AccessibleFolder_TMP:
		// 0600, not os.ModePerm (0777). /tmp is world-writable and shared, and
		// this is the folder the web console writes a HIDScript into before
		// asking the service to RUN it as root -- so 0777 gave any local
		// account a window to rewrite a pending script between the write and
		// the execution. The contents are sensitive too: a script frequently
		// contains whatever it is about to type into the host.
		base, perm = "/tmp", 0600
	case pb.AccessibleFolder_BASH_SCRIPTS:
		base, perm = common.PATH_BASH_SCRIPTS, 0700
	case pb.AccessibleFolder_HID_SCRIPTS:
		base, perm = common.PATH_HID_SCRIPTS, 0600
	default:
		return "", 0, errors.New("unknown folder")
	}
	safe, err := safeJoinUnderBase(base, filename)
	if err != nil {
		return "", 0, err
	}
	return safe, perm, nil
}

func (s *server) FSWriteFile(ctx context.Context, req *pb.WriteFileRequest) (empty *pb.Empty, err error) {
	filePath, perm, err := resolveAccessibleFolder(req.Folder, req.Filename)
	if err != nil {
		return &pb.Empty{}, err
	}
	return &pb.Empty{}, common.WriteFile(filePath, req.MustNotExist, req.Append, req.Data, perm)
}

func (s *server) FSReadFile(ctx context.Context, req *pb.ReadFileRequest) (resp *pb.ReadFileResponse, err error) {
	filePath, perm, err := resolveAccessibleFolder(req.Folder, req.Filename)
	if err != nil {
		return nil, err
	}

	// req.Len is an int64 straight off the wire. Allocating it unchecked is a
	// remote kill switch: one malformed request from any token holder asks for
	// a multi-gigabyte slice on a 512MB device.
	//
	// Note what this does and does not mitigate. A huge-but-representable
	// length is not a catchable panic -- it is a runtime out-of-memory fatal
	// throw, or the OOM killer -- and recover() cannot intercept either. The
	// bounds check below IS the mitigation; the panic-recovery interceptor
	// added alongside it does not help here.
	//
	// Len == 0 is left legal on purpose: a zero-length read returning
	// ReadCount 0 is the end-of-file sentinel the client download loop keys on,
	// so rejecting it would break file downloads.
	if req.Len < 0 {
		return nil, status.Errorf(codes.InvalidArgument, "negative read length %d", req.Len)
	}
	if req.Len > maxReadChunk {
		return nil, status.Errorf(codes.InvalidArgument,
			"read length %d exceeds the %d byte limit", req.Len, maxReadChunk)
	}
	if req.Start < 0 {
		return nil, status.Errorf(codes.InvalidArgument, "negative read offset %d", req.Start)
	}

	chunk := make([]byte, req.Len)
	n, err := common.ReadFile(filePath, req.Start, chunk, perm)
	if err == io.EOF {
		err = nil
	} //we ignore eof error, as eof is indicated by n = 0
	if err != nil {
		return nil, err
	}
	resp = &pb.ReadFileResponse{ReadCount: int64(n), Data: chunk[:n]}
	return
}

func (s *server) FSGetFileInfo(ctx context.Context, req *pb.FileInfoRequest) (resp *pb.FileInfoResponse, err error) {
	// FSGetFileInfo previously accepted any absolute path. Restrict to the
	// same directories the read/write RPCs allow, plus /tmp for HIDScript
	// temp files created by the CLI client.
	safePath, err := safePathInAllowlist(req.Path,
		common.PATH_ROOT, "/tmp")
	if err != nil {
		return &pb.FileInfoResponse{}, err
	}
	fi, err := os.Stat(safePath)
	resp = &pb.FileInfoResponse{}
	if err != nil {
		return
	}
	resp.Name = fi.Name()
	resp.IsDir = fi.IsDir()
	resp.Mode = uint32(fi.Mode())
	resp.ModTime = fi.ModTime().Unix()
	resp.Size = fi.Size()
	return
}

func (s *server) FSCreateTempDirOrFile(ctx context.Context, req *pb.TempDirOrFileRequest) (resp *pb.TempDirOrFileResponse, err error) {
	resp = &pb.TempDirOrFileResponse{}
	// req.Dir used to go straight to MkdirTemp/CreateTemp, so a console
	// session could create root-owned files and folders anywhere. Confine it
	// to the folders the other file RPCs can reach. Empty means /tmp, which is
	// what both the web console and the CLI send (and what os.TempDir gave
	// before, the service running with no TMPDIR set).
	dir := req.Dir
	if dir == "" {
		dir = "/tmp"
	}
	dir, err = safePathInAllowlist(dir, "/tmp", common.PATH_HID_SCRIPTS, common.PATH_BASH_SCRIPTS)
	if err != nil {
		return resp, err
	}
	if req.OnlyFolder {
		name, err := os.MkdirTemp(dir, req.Prefix)
		if err != nil {
			return resp, err
		}
		resp.ResultPath = name
		return resp, err
	} else {
		var f *os.File
		f, err = os.CreateTemp(dir, req.Prefix)
		if err != nil {
			return resp, err
		}
		defer f.Close()
		resp.ResultPath = f.Name()
		return resp, err
	}
}

func (s *server) HIDGetRunningJobState(ctx context.Context, req *pb.HIDScriptJob) (res *pb.HIDRunningJobStateResult, err error) {
	targetJob, err := s.rootSvc.SubSysUSB.HidScriptGetBackgroundJobByID(int(req.Id))
	if err != nil {
		return nil, err
	}

	vmID, _ := targetJob.GetVMId() // ignore error, as VM ID would be -1 in error case

	//try to convert source to string
	source, ok := targetJob.Source.(string)
	if !ok {
		source = "Couldn't retrieve job's script source"
	}

	return &pb.HIDRunningJobStateResult{
		Id:     int64(targetJob.Id),
		VmId:   int64(vmID),
		Source: source,
	}, nil

}

func (s *server) HIDGetRunningScriptJobs(ctx context.Context, rEmpty *pb.Empty) (jobs *pb.HIDScriptJobList, err error) {
	retJobs, err := s.rootSvc.SubSysUSB.HidScriptGetAllRunningBackgroundJobs()
	if err != nil {
		return nil, err
	}
	jobs = &pb.HIDScriptJobList{}
	for _, aJob := range retJobs {
		jobs.Ids = append(jobs.Ids, uint32(aJob.Id))
	}
	return
}

func (s *server) HIDCancelAllScriptJobs(ctx context.Context, rEmpty *pb.Empty) (empty *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_HID))
	err = s.rootSvc.SubSysUSB.HidScriptCancelAllRunningBackgroundJobs()
	return
}

func (s *server) HIDCancelScriptJob(ctx context.Context, sJob *pb.HIDScriptJob) (empty *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_HID))
	empty = &pb.Empty{}
	job, err := s.rootSvc.SubSysUSB.HidScriptGetBackgroundJobByID(int(sJob.Id))
	if err != nil {
		return empty, err
	}

	job.Cancel()
	return
}

func (s *server) HIDRunScript(ctx context.Context, scriptReq *pb.HIDScriptRequest) (scriptRes *pb.HIDScriptResult, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_HID))
	err = s.rootSvc.SubSysUSB.HidScriptUsable()
	if err != nil {
		return
	}

	safePath, err := safePathInAllowlist(scriptReq.ScriptPath, common.PATH_HID_SCRIPTS, "/tmp")
	if err != nil {
		return nil, errors.New(fmt.Sprintf("HIDScript path rejected: %v", err))
	}
	scriptFile, err := os.ReadFile(safePath)
	if err != nil {
		return nil, errors.New(fmt.Sprintf("Couldn't load HIDScript '%s': %v\n", safePath, err))
	}

	if scriptReq.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Second*time.Duration(scriptReq.TimeoutSeconds))
		defer cancel()
	}

	val, err := s.rootSvc.SubSysUSB.HidScriptRun(ctx, string(scriptFile))
	if err != nil {
		return nil, err
	}

	if jsonVal, err := json.Marshal(val); err == nil {
		scriptRes = &pb.HIDScriptResult{
			IsFinished: true,
			Job:        &pb.HIDScriptJob{Id: 0},
			ResultJson: string(jsonVal),
		}
		return scriptRes, nil
	} else {
		return nil, errors.New(fmt.Sprintf("Script seems to have succeeded but result couldn't be converted to JSON: %v\n", err))
	}

}

func (s *server) HIDRunScriptJob(ctx context.Context, scriptReq *pb.HIDScriptRequest) (rJob *pb.HIDScriptJob, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_HID))
	err = s.rootSvc.SubSysUSB.HidScriptUsable()
	if err != nil {
		return
	}

	safePath, err := safePathInAllowlist(scriptReq.ScriptPath, common.PATH_HID_SCRIPTS, "/tmp")
	if err != nil {
		return nil, errors.New(fmt.Sprintf("HIDScript path rejected: %v", err))
	}
	scriptFile, err := os.ReadFile(safePath)
	if err != nil {
		return nil, errors.New(fmt.Sprintf("Couldn't load HIDScript '%s': %v\n", safePath, err))
	}

	//Note: Don't use the gRPC context, it would cancel after this call and thus interrupt the job immediately
	jobCtx := context.Background()
	if scriptReq.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		jobCtx, cancel = context.WithTimeout(jobCtx, time.Second*time.Duration(scriptReq.TimeoutSeconds))
		// The job runs asynchronously so we can't defer cancel(). Instead
		// release the timer as soon as the context is done -- either by the
		// timeout firing or by an external cancel. Prevents the timer leak
		// that go vet -lostcancel would flag.
		go func() {
			<-jobCtx.Done()
			cancel()
		}()
	}
	job, err := s.rootSvc.SubSysUSB.HidScriptStartBackground(jobCtx, string(scriptFile))
	if err != nil {
		return nil, err
	}

	rJob = &pb.HIDScriptJob{
		Id: uint32(job.Id),
	}
	return rJob, nil
}

func (s *server) HIDGetScriptJobResult(ctx context.Context, sJob *pb.HIDScriptJob) (scriptRes *pb.HIDScriptResult, err error) {
	// Try to find script
	job, err := s.rootSvc.SubSysUSB.HidScriptGetBackgroundJobByID(int(sJob.Id))
	if err != nil {
		return nil, err
	}

	val, err := s.rootSvc.SubSysUSB.HidScriptWaitBackgroundJobResult(ctx, job)
	if err != nil {
		return nil, err
	}
	jsonVal, err := json.Marshal(val)
	if err != nil {
		return nil, errors.New(fmt.Sprintf("Script seems to have succeeded but result couldn't be converted to JSON: %v\n", err))
	}
	scriptRes = &pb.HIDScriptResult{
		IsFinished: true,
		Job:        &pb.HIDScriptJob{Id: 0},
		ResultJson: string(jsonVal),
	}
	return scriptRes, nil
}

func (s *server) GetDeployedEthernetInterfaceSettings(ctx context.Context, req *pb.StringMessage) (resp *pb.EthernetInterfaceSettings, err error) {
	if mi, err := s.rootSvc.SubSysNetwork.GetManagedInterface(req.Msg); err == nil {
		return mi.GetState().CurrentSettings, nil
	} else {
		return nil, errors.New(fmt.Sprintf("No stored (or used) settings for ethernet interface '%s'", req.Msg))
	}
	/*
		if settings,exist := ServiceState.StoredNetworkSettings[req.Msg]; exist && settings.SettingsInUse {
			return settings, nil
		} else {
			return nil, errors.New(fmt.Sprintf("No stored (or used) settings for ethernet interface '%s'", req.Msg))
		}
	*/
}

func (s *server) GetAllDeployedEthernetInterfaceSettings(ctx context.Context, empty *pb.Empty) (resp *pb.DeployedEthernetInterfaceSettings, err error) {
	miList := s.rootSvc.SubSysNetwork.GetManagedInterfaceNames()
	deployed := make([]*pb.EthernetInterfaceSettings, len(miList))
	for idx, name := range miList {
		mi, err := s.rootSvc.SubSysNetwork.GetManagedInterface(name)
		if err != nil {
			return nil, err
		}
		deployed[idx] = mi.GetState().CurrentSettings
	}
	resp = &pb.DeployedEthernetInterfaceSettings{
		List: deployed,
	}
	return resp, nil
}

func (s *server) DeployEthernetInterfaceSettings(ctx context.Context, es *pb.EthernetInterfaceSettings) (empty *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_NETWORK))
	log.Printf("Trying to deploy ethernet interface settings %v\n", es)

	empty = &pb.Empty{}
	iname := es.Name
	nim, err := s.rootSvc.SubSysNetwork.GetManagedInterface(iname)
	if err != nil {
		return empty, err
	}

	err = nim.DeploySettings(es)
	if err != nil {
		log.Printf("Error deploying ethernet interface settings %v\n", err)
	}
	return
}

func (s *server) StoreEthernetInterfaceSettings(ctx context.Context, req *pb.EthernetRequestSettingsStorage) (empty *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_STORED_ETHERNET_INTERFACE_SETTINGS_LIST))
	empty = &pb.Empty{}
	ifName := req.Settings.Name
	storageKey := cSTORE_PREFIX_ETHERNET_INTERFACE_SETTINGS + ifName + "_" + req.TemplateName
	err = s.rootSvc.SubSysDataStore.Put(storageKey, req.Settings, true)
	return
}

func (s *server) GetStoredEthernetInterfaceSettings(ctx context.Context, m *pb.StringMessage) (eis *pb.EthernetInterfaceSettings, err error) {
	eis = &pb.EthernetInterfaceSettings{}
	err = s.rootSvc.SubSysDataStore.Get(cSTORE_PREFIX_ETHERNET_INTERFACE_SETTINGS+m.Msg, eis)
	return
}

func (s *server) DeployStoredEthernetInterfaceSettings(ctx context.Context, msg *pb.StringMessage) (empty *pb.Empty, err error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_HID))
	eis, err := s.GetStoredEthernetInterfaceSettings(ctx, msg)
	if err != nil {
		return empty, err
	}
	return s.DeployEthernetInterfaceSettings(ctx, eis)
}

func (s *server) ListStoredEthernetInterfaceSettings(ctx context.Context, empty *pb.Empty) (messages *pb.StringMessageArray, err error) {
	messages = &pb.StringMessageArray{}
	res, err := s.rootSvc.SubSysDataStore.KeysPrefix(cSTORE_PREFIX_ETHERNET_INTERFACE_SETTINGS, true)
	if err != nil {
		return messages, err
	}
	messages.MsgArray = res
	return
}

func (s *server) MountUMSFile(ctx context.Context, gsu *pb.GadgetSettingsUMS) (*pb.Empty, error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_USB))
	log.Printf("Trying to mount iamge `%s` to UMS ...", gsu.File)
	err := MountUMSFile(gsu.File, gsu.Cdrom)
	return nil, err
}

func (s *server) GetDeployedGadgetSetting(ctx context.Context, e *pb.Empty) (gs *pb.GadgetSettings, err error) {
	log.Printf("Called get deployed gadget settings\n")
	gs, err = s.rootSvc.SubSysUSB.ParseGadgetState(USB_GADGET_NAME)

	if err != nil {
		log.Printf("Error parsing current gadget config: %v", err)
		err = usbStatus(err)
		return
	}

	gs.DevPathHidKeyboard, gs.DevPathHidMouse, gs.DevPathHidRaw = s.rootSvc.SubSysUSB.HidDevicePaths()

	return
}

func (s *server) DeployGadgetSetting(ctx context.Context, newGs *pb.GadgetSettings) (gs *pb.GadgetSettings, err error) {
	log.Printf("Called DeployGadgetSettings\n")
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_USB))
	gs_backup, errBackup := s.rootSvc.SubSysUSB.ParseGadgetState(USB_GADGET_NAME)

	errg := s.rootSvc.SubSysUSB.DeployGadgetSettings(newGs)
	err = nil
	if errg != nil {
		// Revert only to settings that were actually read. With no gadget
		// deployed (or an unreadable one) the backup is nil, and deploying
		// nil was a nil dereference -- reachable at boot through
		// DeployStoredMasterTemplate, where nothing recovers it.
		if gs_backup == nil {
			log.Printf("Deploying new gadget settings failed and there is nothing to revert to (%v)", errBackup)
			err = usbStatus(fmt.Errorf("Deploying new gadget settings failed: %w", errg))
		} else {
			err = usbStatus(fmt.Errorf("Deploying new gadget settings failed, reverted to old ones: %w", errg))
			if errRevert := s.rootSvc.SubSysUSB.DeployGadgetSettings(gs_backup); errRevert != nil {
				log.Printf("Reverting to the previous gadget settings failed too: %v", errRevert)
			}
		}
	}

	gs, _ = s.rootSvc.SubSysUSB.ParseGadgetState(USB_GADGET_NAME) //Return settings from deployed gadget
	return
}

func (s *server) GetLEDSettings(context.Context, *pb.Empty) (res *pb.LEDSettings, err error) {
	//	res, err = ServiceState.Led.GetLed()
	state := s.rootSvc.SubSysLed.GetState()
	res = &pb.LEDSettings{
		BlinkCount: *state.BlinkCount,
	}
	log.Printf("GetLEDSettings, result: %+v", res)
	return
}

func (s *server) SetLEDSettings(ctx context.Context, ls *pb.LEDSettings) (*pb.Empty, error) {
	defer s.rootSvc.SubSysEvent.Emit(ConstructEventNotifyStateChange(common_web.STATE_CHANGE_EVT_TYPE_LED))
	log.Printf("SetLEDSettings %+v", ls)
	s.rootSvc.SubSysLed.DeploySettings(ls)
	return &pb.Empty{}, nil
}

/*
func StartRpcServer(host string, port string) {
	listen_address := host + ":" + port
	//Open TCP listener
	log.Printf("P4wnP1 RPC server listening on " + listen_address)
	lis, err := net.Listen("tcp", listen_address)
	if err != nil {
		log.Fatalf("failed to listen: %v", err)
	}

	//Create gRPC Server
	s := grpc.NewServer()
	pb.RegisterP4WNP1Server(s, &server{})
	if err := s.Serve(lis); err != nil {
		log.Fatalf("Failed to serve: %v", err)
	}
}
*/

func folderReader(fn http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/") {
			// Use contents of index.html for directory, if present.
			req.URL.Path = path.Join(req.URL.Path, "index.html")
		}
		fn.ServeHTTP(w, req)
	}
}

/*
func StartRpcWebServer(host string, port string) {
	//Create gRPC Server
	s := grpc.NewServer()
	pb.RegisterP4WNP1Server(s, &server{})

	//grpc_web_srv := grpcweb.WrapServer(s, grpcweb.WithWebsockets(true)) //Wrap server to improbable grpc-web with websockets
	grpc_web_srv := grpcweb.WrapServer(s) //Wrap server to improbable grpc-web with websockets

	http_handler := func(resp http.ResponseWriter, req *http.Request) {
		grpc_web_srv.ServeHTTP(resp, req)
	}

	listen_address := host + ":" + port
	http_srv := &http.Server{
		Addr: listen_address,
		Handler: http.HandlerFunc(http_handler),
		//ReadHeaderTimeout: 5*time.Second,
		//IdleTimeout: 120*time.Second,
	}


	//Open TCP listener
	log.Printf("P4wnP1 gRPC-web server listening on " + listen_address)
	log.Fatal(http_srv.ListenAndServe())
}
*/

// errWifiUnavailable is returned by the WiFi RPCs when the subsystem failed to
// initialise (no wlan0 on this board, or hostapd/wpa_supplicant missing).
// maxReadChunk caps a single FSReadFile allocation. The largest thing anyone
// legitimately reads through this API is a HIDScript or a template; 8MiB is
// generous for both and small enough to be harmless on a 512MB Pi Zero W.
const maxReadChunk = 8 << 20

const errWifiUnavailable = "the WiFi subsystem is unavailable on this device"

// wifiCurrentSettings returns the deployed WiFi settings, or nil when the
// subsystem is unavailable, so callers building a composite message do not
// nil-dereference.
func wifiCurrentSettings(s *server) *pb.WiFiSettings {
	if s.rootSvc.SubSysWifi == nil || s.rootSvc.SubSysWifi.State == nil {
		return nil
	}
	return s.rootSvc.SubSysWifi.State.CurrentSettings
}

func (srv *server) StartRpcServerAndWeb(host string, gRPCPort string, webPort string, absWebRoot string) {
	//ToDo: Return servers/TCP listener to allow closing from caller
	listen_address_grpc := host + ":" + gRPCPort
	listen_address_web := host + ":" + webPort

	authMgr := srv.rootSvc.SubSysAuth // populated by NewService()

	// gRPC server with auth interceptors. EVERY RPC requires a valid
	// bearer token in metadata. There is no exempt-method list -- there
	// are no RPCs that should be reachable without auth. (The HTTP
	// /api/auth/login endpoint is what callers use to obtain a token.)
	// Interceptor order matters: recovery is OUTERMOST so it also covers a
	// panic raised inside the auth interceptor itself. grpc-go does not
	// recover handler panics on its own, so without this any panic anywhere in
	// a handler takes down the whole process -- and this device is an
	// appliance, so that means it stops being reachable at all.
	s := grpc.NewServer(
		grpc.ChainUnaryInterceptor(
			recoveryUnaryInterceptor,
			auth.UnaryInterceptor(authMgr),
		),
		grpc.ChainStreamInterceptor(
			recoveryStreamInterceptor,
			auth.StreamInterceptor(authMgr),
		),
		// Bound what ONE connection can ask for, before it has proved anything.
		//
		// The listener is on 0.0.0.0:50051 (service.go), so it is reachable
		// from the USB link and from the device's own access point, and
		// grpc-go v1.38 leaves MaxConcurrentStreams at its default of
		// math.MaxUint32 -- effectively unlimited. A single unauthenticated
		// peer could therefore open streams until the board ran out of
		// goroutines and memory, on hardware with 512MB and one core that is
		// also running hostapd, dnsmasq and the USB gadget.
		//
		// 64 is far above anything the console or the CLI does (the console
		// holds ONE event stream) and far below what it takes to hurt a Pi
		// Zero.
		grpc.MaxConcurrentStreams(64),

		// And bound how long one connection may sit there.
		//
		// Without these a peer can hold a connection open forever, which also
		// matters for revocation: a gRPC stream authenticates once at open, so
		// an age limit is the backstop that forces a re-auth even if the
		// per-stream check below were ever removed. Keepalive probes also
		// reclaim connections from a client that vanished without a FIN, which
		// on a radio link is the normal way clients leave.
		grpc.KeepaliveParams(keepalive.ServerParameters{
			MaxConnectionIdle: 15 * time.Minute,
			MaxConnectionAge:  2 * time.Hour,
			// Grace, so an in-flight call is not cut off mid-answer when the
			// age limit lands.
			MaxConnectionAgeGrace: 30 * time.Second,
			Time:                  2 * time.Minute,
			Timeout:               20 * time.Second,
		}),
		// Refuse clients that ping more often than they are allowed to; an
		// unauthenticated peer should not be able to make the server work by
		// pinging it in a loop.
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             1 * time.Minute,
			PermitWithoutStream: false,
		}),
	)
	pb.RegisterP4WNP1Server(s, srv)

	//Open TCP listener
	lis, err := net.Listen("tcp", listen_address_grpc)
	if err != nil {
		log.Fatalf("failed to listen: %v", err)
	}
	// Cap simultaneous connections. MaxConcurrentStreams bounds one
	// connection; this bounds how many a peer may open (conn_limits.go).
	lis = netutil.LimitListener(lis, maxGRPCConns)

	// run gRPC server in go routine
	go func() {
		if err := s.Serve(lis); err != nil {
			log.Fatalf("Failed to serve: %v", err)
		}
	}()
	log.Printf("P4wnP1 gRPC server listening on %s", listen_address_grpc)

	//Wrap the server into a gRPC-web server
	// The library default is originFunc = allow-everything with
	// AllowCredentials:true, which answers CORS preflights from any website.
	// Every shipped client is same-origin, so deny cross-origin outright.
	// NO WEBSOCKETS. This used to pass grpcweb.WithWebsockets(true), and the
	// combination was a pre-authentication denial of service:
	//
	//   * The router dispatched on the Sec-Websocket-Protocol header BEFORE
	//     any auth or origin check.
	//   * WithOriginFunc governs the HTTP/CORS check, NOT the websocket one.
	//     WithWebsocketOriginFunc was never passed, so the library default
	//     applied: `parsedUrl.Host == req.Host`, which compares two headers
	//     the caller writes. `Host: anything` + `Origin: http://anything`
	//     always passes.
	//   * gorilla's Upgrade calls netConn.SetDeadline(time.Time{}) on the
	//     hijacked socket, so the ReadHeaderTimeout and IdleTimeout set below
	//     stop applying, and handleWebSocket then blocks in ReadMessage with
	//     no read limit (gorilla's readLimit defaults to unlimited).
	//
	// So an anonymous peer could park goroutines and file descriptors forever,
	// or stream an unbounded first frame into the heap of a root process that
	// drives HID injection, DHCP and hostapd. No token, no password, no victim.
	//
	// It is deleted rather than fixed because NOTHING SPEAKS IT. The websocket
	// transport existed for the GopherJS client, which is documented below as
	// non-functional, and the current console uses fetch and SSE against
	// /api/v1. Keeping it would mean passing a real WithWebsocketOriginFunc
	// and forking the wrapper to get a handshake timeout and a read limit,
	// because upstream exposes no hook for either -- all that to keep a
	// transport with no consumer.
	grpc_web_srv := grpcweb.WrapServer(s,
		grpcweb.WithOriginFunc(func(string) bool { return false }),
	)

	// HTTP auth handler -- serves /api/auth/login + whoami + changepw +
	// logout + health. These bypass the gRPC interceptor entirely; the
	// handler itself enforces token requirements for the operations that
	// need them.
	authHTTPHandler := auth.HTTPHandler(authMgr)

	// JSON API (see rest_api.go). This is what the modern web client talks to.
	// It is a peer of the gRPC-web surface, not a replacement: the CLI still
	// uses gRPC directly. Build failure here is non-fatal -- the device should
	// still boot and be reachable over gRPC/CLI even if the JSON face is
	// broken, because that is the operator's route to fixing it.
	apiHandler, apiErr := NewAPIHandler(srv, authMgr)
	if apiErr != nil {
		log.Printf("WARNING: JSON API unavailable: %v", apiErr)
	}

	// Master HTTP router. Four buckets, in order:
	//   1. /api/auth/* -> auth HTTP handler (login, whoami, changepw, health)
	//   2. /api/v1/*   -> JSON API (rest_api.go); what the web client uses
	//   3. gRPC / gRPC-web (Content-Type or websocket header) -> grpc_web_srv
	//   4. everything else -> static files from the web root
	//
	// The static file server is intentionally unauthenticated: the SPA
	// needs to load BEFORE the user can log in. JS code in the SPA is
	// responsible for redirecting to /login when /api/auth/whoami 401s.
	// The auth endpoints mint and revoke credentials, so they get the same
	// browser-origin guard as the RPC surface. Without it /api/auth/login was
	// the one credential-handling endpoint on the device with no Host or
	// Origin check at all.
	guardedAuthHandler := GuardBrowserOrigin(authHTTPHandler)

	// HTML MUST NOT BE CACHED, and everything else may be.
	//
	// The console busts its own cache with ?v=N on every script and
	// stylesheet in app/index.html. That scheme only works if the HTML
	// CARRYING the version is always refetched -- and nothing here set a
	// Cache-Control header, so browsers cached index.html heuristically off
	// Last-Modified and went on requesting the old ?v= for hours.
	//
	// The effect is that a device upgrade does not reach anyone who has
	// visited before. I hit it myself: deployed a new app.js, bumped the
	// version, reloaded, and the browser cheerfully fetched ?v=18 from the
	// page it already had. A console that cannot be updated in the field is
	// a bad console, and the failure is invisible -- it looks like the
	// change simply did not work.
	//
	// So: no-cache on HTML (revalidate every time, cheap -- it is 4KB on a
	// link to a device in your hand), and leave the versioned assets alone
	// so they still cache properly.
	rawFileServer := http.FileServer(noListingFS{http.Dir(absWebRoot)})
	fileServer := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setConsoleSecurityHeaders(w.Header())
		p := r.URL.Path
		if p == "" || strings.HasSuffix(p, "/") || strings.HasSuffix(p, ".html") {
			w.Header().Set("Cache-Control", "no-cache, must-revalidate")
		}
		rawFileServer.ServeHTTP(w, r)
	})
	http_handler := func(resp http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, auth.HTTPPrefix) {
			guardedAuthHandler.ServeHTTP(resp, req)
			return
		}
		if apiHandler != nil && strings.HasPrefix(req.URL.Path, APIPrefix) {
			apiHandler.ServeHTTP(resp, req)
			return
		}
		// No Sec-Websocket-Protocol clause: see the WrapServer call above.
		// A websocket upgrade now falls through to the file server and 404s.
		if strings.Contains(req.Header.Get("Content-Type"), "application/grpc") ||
			req.Method == "OPTIONS" {
			grpc_web_srv.ServeHTTP(resp, req)
			return
		}
		// The operator console lives under /app/. Send the bare root there
		// rather than serving its index.html from "/", because the page loads
		// its CSS and JS with relative paths -- served from "/" those would
		// resolve to /css/... and 404.
		//
		// There is nothing else to serve from the root any more. The legacy
		// GopherJS client used to sit at /index.html, non-functional -- it
		// predates the auth layer and never sends a bearer token, so every
		// RPC it made returned Unauthenticated -- and it dragged 29MB of
		// CodeMirror, FontAwesome and Vue along with it. All of it is gone,
		// which is why this redirect is now the only thing standing between
		// "/" and a 404.
		if req.URL.Path == "/" {
			http.Redirect(resp, req, "/app/", http.StatusFound)
			return
		}
		fileServer.ServeHTTP(resp, req)
	}

	//Setup our HTTP server
	//
	// Everything is wrapped in RecoverHandler. The JSON bridge calls service
	// methods directly by reflection, so the gRPC interceptor chain does NOT
	// run for requests arriving over /api/v1/ -- without this, a panic in any
	// RPC reached from the web console ends the process.
	//
	// withRequestReadDeadline is outermost: every request, whatever it turns
	// out to be, gets a read deadline on its connection before any handler
	// runs, and only an authenticated long-lived route lifts it. See
	// conn_limits.go for why ReadHeaderTimeout alone left a pre-auth peer
	// able to hold a socket forever.
	http_srv := &http.Server{
		Addr:              listen_address_web, //listen on port 80 with webservice
		Handler:           withRequestReadDeadline(RecoverHandler(http.HandlerFunc(http_handler))),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	lis_web, err := net.Listen("tcp", listen_address_web)
	if err != nil {
		log.Fatalf("failed to listen: %v", err)
	}
	lis_web = netutil.LimitListener(lis_web, maxHTTPConns)

	go func() {
		if err_http := http_srv.Serve(lis_web); err_http != nil {
			log.Fatal(err_http)
		}
	}()
	log.Printf("P4wnP1 gRPC-web server listening on %s", http_srv.Addr)

	// The same JSON API on a unix socket in a directory only root can write,
	// so a caller on this device can tell this service from whatever else
	// might be holding port 8000 while it is down. See api_socket.go.
	//
	// Not fatal: the console and the CLI do not need it, and a device that
	// stays down because of it would be a worse fault than the one it fixes.
	if stop, err := startAPISocket(apiSocketPath, apiHandler); err != nil {
		log.Printf("WARNING: API socket unavailable: %v", err)
		log.Printf("WARNING: the CardputerZero panel and the hotspot helper reach this service only through that socket")
	} else {
		srv.stopAPISocket = stop
		log.Printf("P4wnP1 JSON API listening on unix socket %s", apiSocketPath)
	}
}

// consoleCSP is the console's whole policy: everything from the device itself,
// no inline script (the theme bootstrap is its own file for that reason), no
// framing. 'unsafe-inline' for styles only, because ui.js's h() sets style
// attributes; blob: images for the live panel screen.
const consoleCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' blob: data:; font-src 'self'; connect-src 'self'; object-src 'none'; " +
	"base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// setConsoleSecurityHeaders hardens every static console response. The console
// drives a root service (HID injection, gadget deploys, Wi-Fi), so a framed
// copy under a decoy page is a real clickjacking target, and a future
// injection sink should meet a policy rather than a blank page.
func setConsoleSecurityHeaders(h http.Header) {
	h.Set("Content-Security-Policy", consoleCSP)
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
}

// noListingFS serves files and directories that have an index.html, and
// nothing else: http.FileServer otherwise lists any directory's contents.
type noListingFS struct{ fs http.FileSystem }

func (n noListingFS) Open(name string) (http.File, error) {
	f, err := n.fs.Open(name)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if st.IsDir() {
		idx, err := n.fs.Open(strings.TrimSuffix(name, "/") + "/index.html")
		if err != nil {
			f.Close()
			return nil, os.ErrNotExist
		}
		idx.Close()
	}
	return f, nil
}
