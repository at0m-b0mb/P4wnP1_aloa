package common_web

// The names this device gives a USB host by default: the manufacturer and
// product strings of its device descriptor. A Mac shows the product in System
// Information and as the name of the USB network adapter; Windows and Linux
// show both in their device lists and logs.
//
// What a host reads there is who MADE the device it has plugged in. P4wnP1
// itself is MaMe82's work, credited as such in the README, the source headers
// and the changelog. This fork is maintained by at0m-b0mb, so the
// manufacturer string names the maintainer and the product name says what the
// device is without claiming authorship for anyone.
//
// Deliberately NOT changed with them: VID:PID 0x1d6b:0x1347, the serial number
// deadbeef1337 and the word "P4wnP1" in the product name. Detection rules for
// this device match those, and a defender's rule silently going blind is not a
// side effect a rename gets to have.
//
// The service and the CLI both read these, so the default a host sees and the
// one `P4wnP1_cli usb set --help` prints cannot drift apart.
const (
	DEFAULT_USB_MANUFACTURER = "at0m-b0mb"
	DEFAULT_USB_PRODUCT      = "P4wnP1 A.L.O.A."
)

// The defaults every device shipped with before this fork changed them. Kept
// for one purpose: recognising a stored USB template that still carries them
// untouched, so the service can move it to the current ones at start (see
// service/usb_identity_migration.go). Nothing should DEPLOY these.
const (
	LEGACY_USB_MANUFACTURER = "MaMe82"
	LEGACY_USB_PRODUCT      = "P4wnP1 by MaMe82"
)
