package auth

// PanelTokenPath is where the service writes the credential the CardputerZero
// panel uses. The panel's root handoff copies it (not LocalTokenPath) into each
// sudo-group user's ~/.config/p4wnp1_panel/token.
const PanelTokenPath = "/run/p4wnp1/panel.token"

// PanelUsername names the panel's sessions. Reserved like LocalUsername.
const PanelUsername = "panel"

// Why the panel gets its own, narrower credential:
//
// The panel runs as the desktop user, so its token sits in that user's home,
// readable by every program running as them -- a store app, a browser, a
// script. It used to be a copy of the local-script token, which can do
// everything the console can: write a file into the bash-scripts folder, add a
// trigger that runs it, fire the trigger. That made "readable by the desktop
// user" equal "root without a password", and the sudo password the panel asks
// for before installing the engine protected nothing afterwards.
//
// A panel session is an ordinary session (same minting, expiry, revocation,
// listing) whose calls are limited to panelMethods: the RPCs the panel itself
// makes, none of which writes a file, stores a trigger or template, or runs
// bash. Everything else -- the event stream, the panel mirror, the session
// list, the method list, gRPC streams -- is refused.
var panelMethods = map[string]bool{
	// reading state
	"GetAllDeployedEthernetInterfaceSettings": true,
	"GetBluetoothControllerInformation":       true,
	"GetDeployedGadgetSetting":                true,
	"GetDeployedTriggerActionSet":             true,
	"GetStartupMasterTemplate":                true,
	"GetWiFiState":                            true,
	"HIDGetRunningJobState":                   true,
	"HIDGetRunningScriptJobs":                 true,
	"ListStoredBashScripts":                   true,
	"ListStoredBluetoothSettings":             true,
	"ListStoredDBBackups":                     true,
	"ListStoredEthernetInterfaceSettings":     true,
	"ListStoredHIDScripts":                    true,
	"ListStoredMasterTemplate":                true,
	"ListStoredTriggerActionSets":             true,
	"ListStoredUSBSettings":                   true,
	"ListStoredWifiSettings":                  true,
	"ListUmsImageCdrom":                       true,
	"ListUmsImageFlashdrive":                  true,
	// applying what is already stored on the device (stored by root)
	"DeployGadgetSetting":                   true, // UMS images confined to bare names
	"DeployStoredBluetoothSettings":         true,
	"DeployStoredEthernetInterfaceSettings": true,
	"DeployStoredMasterTemplate":            true,
	"DeployStoredTriggerActionSets":         true,
	"DeployStoredUSBSettings":               true,
	"DeployStoredWifiSettings":              true,
	"DeleteStoredBluetoothSettings":         true,
	"DeleteStoredEthernetInterfaceSettings": true,
	"DeleteStoredMasterTemplate":            true,
	"DeleteStoredTriggerActionSets":         true,
	"DeleteStoredWifiSettings":              true,
	"SetStartupMasterTemplate":              true,
	"DBBackup":                              true,
	"DBRestore":                             true, // a stored backup, by name
	// payloads: stored HID scripts only (paths confined by safePathInAllowlist)
	"HIDRunScriptJob":        true,
	"HIDCancelAllScriptJobs": true,
	// the device itself
	"SetLEDSettings": true,
	"Reboot":         true,
	"Shutdown":       true,
}

// PanelMayCall reports whether a panel session may call the named RPC.
func PanelMayCall(method string) bool { return panelMethods[method] }

// IsPanel reports whether this is a panel session.
func (s *Session) IsPanel() bool { return s != nil && s.Username == PanelUsername }

// ProvisionPanelToken mints a panel session and writes its token to path
// (0600, directory 0700), revoking the one it replaces.
func (m *Manager) ProvisionPanelToken(path string) error {
	m.panel.mu.Lock()
	defer m.panel.mu.Unlock()
	return m.provisionCredLocked(&m.panel, PanelUsername, path)
}

// KeepPanelTokenFresh re-provisions the panel token every half TTL.
func (m *Manager) KeepPanelTokenFresh(path string, stop <-chan struct{}) {
	m.keepFresh(func() error { return m.ProvisionPanelToken(path) }, stop)
}

// RemovePanelToken revokes the panel session and deletes its file.
func (m *Manager) RemovePanelToken() error { return m.removeCred(&m.panel) }
