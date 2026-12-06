//go:build linux
// +build linux

package service

import (
	"fmt"
	"strings"

	"github.com/mame82/P4wnP1_aloa/common_web"
	pb "github.com/mame82/P4wnP1_aloa/proto"
)

// THE DEFAULT IS NOT WHAT A DEVICE PRESENTS -- THE STORED TEMPLATE IS.
//
// The USB identity's defaults changed (common_web/usb_identity.go): the
// manufacturer string now names this fork's maintainer instead of MaMe82, and
// the product is "P4wnP1 A.L.O.A." instead of "P4wnP1 by MaMe82". Changing
// GetDefaultGadgetSettings alone would change nothing a host sees on any
// device that already exists. First boot restores dist/db/init.db into the
// datastore, the startup master template deploys usbs_startup out of it, and
// that stored copy carries whatever the database said on the day the device
// was set up. The WiFi SSID fell into the same gap once (see tools/initdb).
//
// So the service migrates the stored templates itself, once per start, before
// the startup template deploys. The rule is narrow on purpose:
//
//   - a template is rewritten only when BOTH strings still equal the old
//     defaults EXACTLY. One string changed, a different case, a trailing
//     space: that is an operator's choice, and it is left alone;
//   - only those two strings change. VID, PID, serial, functions and MAC
//     addresses are never touched -- detection rules match the IDs;
//   - a template that does not match is not rewritten at all, not even
//     re-encoded, so a migration cannot disturb what it does not own.
//
// It is idempotent: the second start finds nothing left to do.

// USBTemplateStore is the part of the datastore the migration uses.
// *datastore.Store satisfies it; tests wrap it to count writes.
type USBTemplateStore interface {
	KeysPrefix(prefix string, trimPrefix bool) ([]string, error)
	Get(key string, target interface{}) error
	Put(key string, value interface{}, allowOverwrite bool) error
}

// adoptCurrentUSBIdentity moves gs to the current default manufacturer and
// product if, and only if, it still carries the legacy pair exactly. It
// reports whether it changed anything.
func adoptCurrentUSBIdentity(gs *pb.GadgetSettings) bool {
	if gs == nil ||
		gs.Manufacturer != common_web.LEGACY_USB_MANUFACTURER ||
		gs.Product != common_web.LEGACY_USB_PRODUCT {
		return false
	}
	gs.Manufacturer = common_web.DEFAULT_USB_MANUFACTURER
	gs.Product = common_web.DEFAULT_USB_PRODUCT
	return true
}

// MigrateLegacyUSBIdentity applies adoptCurrentUSBIdentity to every stored USB
// template and returns the names of the ones it rewrote. A template that cannot
// be read or written is named in the error and skipped; the others still
// migrate. tools/initdb runs this same function over the shipped database, so
// a fresh device and an upgraded one end up with the same strings.
func MigrateLegacyUSBIdentity(store USBTemplateStore) (migrated []string, err error) {
	names, err := store.KeysPrefix(cSTORE_PREFIX_USB_SETTINGS, true)
	if err != nil {
		return nil, fmt.Errorf("listing the stored USB templates: %v", err)
	}
	var failures []string
	for _, name := range names {
		key := cSTORE_PREFIX_USB_SETTINGS + name
		gs := &pb.GadgetSettings{}
		if gErr := store.Get(key, gs); gErr != nil {
			failures = append(failures, fmt.Sprintf("%q could not be read (%v)", name, gErr))
			continue
		}
		if !adoptCurrentUSBIdentity(gs) {
			continue
		}
		if pErr := store.Put(key, gs, true); pErr != nil {
			failures = append(failures, fmt.Sprintf("%q could not be written (%v)", name, pErr))
			continue
		}
		migrated = append(migrated, name)
	}
	if len(failures) > 0 {
		err = fmt.Errorf("USB identity migration skipped %d template(s): %s",
			len(failures), strings.Join(failures, "; "))
	}
	return migrated, err
}

// migrateStoredUSBIdentity is the start-up call: it runs the migration and
// says what it did. Never fatal -- a template it could not migrate still
// deploys exactly as before, which is strictly better than no USB at all.
func migrateStoredUSBIdentity(store USBTemplateStore) {
	migrated, err := MigrateLegacyUSBIdentity(store)
	for _, name := range migrated {
		fmt.Printf("USB template '%s': manufacturer/product %q / %q -> %q / %q (the inherited defaults; anything an operator changed is left alone)\n",
			name, common_web.LEGACY_USB_MANUFACTURER, common_web.LEGACY_USB_PRODUCT,
			common_web.DEFAULT_USB_MANUFACTURER, common_web.DEFAULT_USB_PRODUCT)
	}
	if err != nil {
		fmt.Printf("WARNING: %v\n", err)
	}
}
