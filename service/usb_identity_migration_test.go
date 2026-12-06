//go:build linux
// +build linux

package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/golang/protobuf/proto"

	"github.com/mame82/P4wnP1_aloa/common_web"
	pb "github.com/mame82/P4wnP1_aloa/proto"
	"github.com/mame82/P4wnP1_aloa/service/datastore"
)

const (
	oldMfr  = common_web.LEGACY_USB_MANUFACTURER
	oldProd = common_web.LEGACY_USB_PRODUCT
	newMfr  = common_web.DEFAULT_USB_MANUFACTURER
	newProd = common_web.DEFAULT_USB_PRODUCT
)

// A fresh, empty store. The directory is created FIRST: Open only restores an
// init backup into a path that does not exist yet, and there is none to give.
func emptyUSBStore(t *testing.T) *datastore.Store {
	t.Helper()
	work := filepath.Join(t.TempDir(), "store")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := datastore.Open(work, "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// A store restored from a shipped database, the way first boot does it. The
// path must NOT exist yet, or nothing is restored and every check here would
// pass by finding nothing.
func restoredUSBStore(t *testing.T, backup string) *datastore.Store {
	t.Helper()
	if _, err := os.Stat(backup); err != nil {
		t.Fatalf("missing database %s: %v", backup, err)
	}
	s, err := datastore.Open(filepath.Join(t.TempDir(), "db"), backup)
	if err != nil {
		t.Fatalf("restoring %s: %v", backup, err)
	}
	t.Cleanup(s.Close)
	return s
}

func storedUSBTemplate(t *testing.T, s USBTemplateStore, name string) *pb.GadgetSettings {
	t.Helper()
	gs := &pb.GadgetSettings{}
	if err := s.Get(cSTORE_PREFIX_USB_SETTINGS+name, gs); err != nil {
		t.Fatalf("reading USB template %q: %v", name, err)
	}
	return gs
}

// The template a device built before the change holds: the old default
// gadget, network functions on, every identifier at its default.
func legacyStartupTemplate() *pb.GadgetSettings {
	gs := GetDefaultGadgetSettings()
	gs.Enabled = true
	gs.Use_RNDIS = true
	gs.Use_CDC_ECM = true
	gs.Manufacturer = oldMfr
	gs.Product = oldProd
	return &gs
}

// countingStore counts writes, so a test can prove the migration did not
// re-encode a template it had no business touching.
type countingStore struct {
	*datastore.Store
	puts []string
}

func (c *countingStore) Put(key string, value interface{}, allowOverwrite bool) error {
	c.puts = append(c.puts, key)
	return c.Store.Put(key, value, allowOverwrite)
}

// THE RULE. Both strings, exactly, or nothing.
func TestAdoptCurrentUSBIdentityTakesOnlyTheUntouchedPair(t *testing.T) {
	for _, c := range []struct {
		name, mfr, prod string
		want            bool
	}{
		{"both inherited defaults", oldMfr, oldProd, true},
		{"operator changed the manufacturer", "ACME Corp", oldProd, false},
		{"operator changed the product", oldMfr, "USB Keyboard", false},
		{"operator changed both", "Logitech", "USB Receiver", false},
		{"different case is a choice, not the default", "mame82", "p4wnp1 by mame82", false},
		{"trailing space is a choice, not the default", oldMfr + " ", oldProd, false},
		{"leading space is a choice, not the default", oldMfr, " " + oldProd, false},
		{"already current", newMfr, newProd, false},
		{"half migrated by hand", newMfr, oldProd, false},
		{"empty", "", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			gs := legacyStartupTemplate()
			gs.Manufacturer, gs.Product = c.mfr, c.prod
			before := proto.Clone(gs).(*pb.GadgetSettings)

			if got := adoptCurrentUSBIdentity(gs); got != c.want {
				t.Fatalf("adoptCurrentUSBIdentity(%q, %q) = %v, want %v", c.mfr, c.prod, got, c.want)
			}
			want := before
			if c.want {
				want = proto.Clone(before).(*pb.GadgetSettings)
				want.Manufacturer, want.Product = newMfr, newProd
			}
			// Everything else -- VID, PID, serial, functions, MACs -- must be
			// exactly as it was, migrated or not.
			if !proto.Equal(gs, want) {
				t.Errorf("template after migration:\n  got  %v\n  want %v", gs, want)
			}
		})
	}
	if adoptCurrentUSBIdentity(nil) {
		t.Error("a nil template was reported as migrated")
	}
}

// A real store holding what a device can actually have: the inherited
// templates, and ones an operator edited. Only the inherited pairs move.
func TestMigrateLegacyUSBIdentityLeavesOperatorTemplatesAlone(t *testing.T) {
	s := &countingStore{Store: emptyUSBStore(t)}

	keyboard := legacyStartupTemplate() // strings inherited, IDs changed by the operator
	keyboard.Use_RNDIS, keyboard.Use_CDC_ECM, keyboard.Use_HID_KEYBOARD = false, false, true
	keyboard.Vid, keyboard.Pid, keyboard.Serial = "0x046d", "0xc31c", "operator-serial"

	seeded := map[string]*pb.GadgetSettings{
		"startup":      legacyStartupTemplate(),
		"lab_keyboard": keyboard,
	}
	untouched := map[string][2]string{
		"custom_manufacturer": {"ACME Corp", oldProd},
		"custom_product":      {oldMfr, "USB Keyboard"},
		"lowercase":           {"mame82", "p4wnp1 by mame82"},
		"trailing_space":      {oldMfr + " ", oldProd},
		"already_current":     {newMfr, newProd},
		"empty_strings":       {"", ""},
	}
	for name, pair := range untouched {
		gs := legacyStartupTemplate()
		gs.Manufacturer, gs.Product = pair[0], pair[1]
		seeded[name] = gs
	}
	for name, gs := range seeded {
		if err := s.Store.Put(cSTORE_PREFIX_USB_SETTINGS+name, gs, true); err != nil {
			t.Fatalf("seeding %q: %v", name, err)
		}
	}
	// Not a USB template, and it carries the old name too -- as the access
	// point's published PSK, which the PSK guard needs to keep recognising.
	wifi := &pb.WiFiSettings{Ap_BSS: &pb.WiFiBSSCfg{SSID: "P4wnP1", PSK: "MaMe82-P4wnP1"}}
	if err := s.Store.Put(cSTORE_PREFIX_WIFI_SETTINGS+"startup", wifi, true); err != nil {
		t.Fatal(err)
	}

	migrated, err := MigrateLegacyUSBIdentity(s)
	if err != nil {
		t.Fatalf("MigrateLegacyUSBIdentity: %v", err)
	}
	if want := []string{"lab_keyboard", "startup"}; !reflect.DeepEqual(migrated, want) {
		t.Errorf("migrated %q, want %q", migrated, want)
	}
	if want := []string{cSTORE_PREFIX_USB_SETTINGS + "lab_keyboard", cSTORE_PREFIX_USB_SETTINGS + "startup"}; !reflect.DeepEqual(s.puts, want) {
		t.Errorf("wrote %q; a template that did not match must not be rewritten at all, want %q", s.puts, want)
	}

	for name, before := range seeded {
		got := storedUSBTemplate(t, s, name)
		want := proto.Clone(before).(*pb.GadgetSettings)
		if name == "startup" || name == "lab_keyboard" {
			want.Manufacturer, want.Product = newMfr, newProd
		}
		if !proto.Equal(got, want) {
			t.Errorf("template %q after migration:\n  got  %v\n  want %v", name, got, want)
		}
	}
	// The operator's IDs on a migrated template are theirs, not defaults.
	if got := storedUSBTemplate(t, s, "lab_keyboard"); got.Vid != "0x046d" || got.Pid != "0xc31c" || got.Serial != "operator-serial" {
		t.Errorf("the migration changed an operator's identifiers: %v", got)
	}

	gotWifi := &pb.WiFiSettings{}
	if err := s.Store.Get(cSTORE_PREFIX_WIFI_SETTINGS+"startup", gotWifi); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(gotWifi, wifi) {
		t.Errorf("a WiFi template changed: %v", gotWifi)
	}

	// Every start runs it, so the second run must find nothing to do.
	s.puts = nil
	again, err := MigrateLegacyUSBIdentity(s)
	if err != nil || len(again) != 0 || len(s.puts) != 0 {
		t.Errorf("second run: migrated %q, wrote %q, err %v; want nothing at all", again, s.puts, err)
	}
}

// failingStore refuses to read or write chosen keys.
type failingStore struct {
	*datastore.Store
	failGet, failPut string
}

func (f *failingStore) Get(key string, target interface{}) error {
	if key == f.failGet {
		return errors.New("simulated read failure")
	}
	return f.Store.Get(key, target)
}

func (f *failingStore) Put(key string, value interface{}, allowOverwrite bool) error {
	if key == f.failPut {
		return errors.New("simulated write failure")
	}
	return f.Store.Put(key, value, allowOverwrite)
}

// One template that cannot be handled must neither stop the others nor pass
// in silence -- and must be left exactly as it was.
func TestMigrateLegacyUSBIdentityReportsWhatItSkipped(t *testing.T) {
	inner := emptyUSBStore(t)
	for _, name := range []string{"a_unreadable", "b_unwritable", "c_fine"} {
		if err := inner.Put(cSTORE_PREFIX_USB_SETTINGS+name, legacyStartupTemplate(), true); err != nil {
			t.Fatal(err)
		}
	}
	s := &failingStore{Store: inner,
		failGet: cSTORE_PREFIX_USB_SETTINGS + "a_unreadable",
		failPut: cSTORE_PREFIX_USB_SETTINGS + "b_unwritable"}

	migrated, err := MigrateLegacyUSBIdentity(s)
	if !reflect.DeepEqual(migrated, []string{"c_fine"}) {
		t.Errorf("migrated %q, want only the template that could be handled", migrated)
	}
	if err == nil {
		t.Fatal("two templates were skipped and the error was nil")
	}
	for _, name := range []string{"a_unreadable", "b_unwritable"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("the error does not name %q: %v", name, err)
		}
		if got := storedUSBTemplate(t, inner, name); got.Manufacturer != oldMfr || got.Product != oldProd {
			t.Errorf("skipped template %q changed anyway: %v", name, got)
		}
	}
}

// THE UPGRADE THAT ACTUALLY HAPPENS: a device that was set up from the
// database every release up to v0.9.2 shipped. testdata/init-v0.9.2.db is
// that file, byte for byte, and its hash is pinned so it cannot quietly
// become something else.
const v092InitDBSHA256 = "ca426cb8ad59c987b362f20e06c342a99901c150770c6b2011e88e9a8ca48e13"

func TestMigrationConvertsAV092Device(t *testing.T) {
	fixture := filepath.Join("testdata", "init-v0.9.2.db")
	b, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != v092InitDBSHA256 {
		t.Fatalf("%s is not the database v0.9.2 shipped (sha256 %x)", fixture, sum)
	}
	s := restoredUSBStore(t, fixture)

	names, err := s.KeysPrefix(cSTORE_PREFIX_USB_SETTINGS, true)
	if err != nil || len(names) == 0 {
		t.Fatalf("the v0.9.2 database lists no USB templates (%v); this test would pass anything", err)
	}
	before := map[string]*pb.GadgetSettings{}
	for _, n := range names {
		before[n] = storedUSBTemplate(t, s, n)
		if before[n].Manufacturer != oldMfr || before[n].Product != oldProd {
			t.Fatalf("v0.9.2 template %q is not the inherited pair: %v", n, before[n])
		}
	}

	migrated, err := MigrateLegacyUSBIdentity(s)
	if err != nil {
		t.Fatalf("MigrateLegacyUSBIdentity: %v", err)
	}
	if !reflect.DeepEqual(migrated, names) {
		t.Errorf("migrated %q of the v0.9.2 templates %q", migrated, names)
	}
	for _, n := range names {
		want := proto.Clone(before[n]).(*pb.GadgetSettings)
		want.Manufacturer, want.Product = newMfr, newProd
		if got := storedUSBTemplate(t, s, n); !proto.Equal(got, want) {
			t.Errorf("v0.9.2 template %q after migration:\n  got  %v\n  want %v", n, got, want)
		}
	}
}

// The database a new device starts from must already be migrated -- the
// service and tools/initdb run the same function, so anything else means the
// file was not regenerated -- and must keep the identifiers detection rules
// match.
func TestShippedDatabaseCarriesTheCurrentUSBIdentity(t *testing.T) {
	src := filepath.Join("..", "dist", "db", "init.db")
	s := restoredUSBStore(t, src)

	names, err := s.KeysPrefix(cSTORE_PREFIX_USB_SETTINGS, true)
	if err != nil || len(names) == 0 {
		t.Fatalf("the shipped database lists no USB templates (%v); this test would pass anything", err)
	}
	for _, n := range names {
		gs := storedUSBTemplate(t, s, n)
		if gs.Manufacturer != newMfr || gs.Product != newProd {
			t.Errorf("shipped USB template %q reports %q / %q, want %q / %q -- regenerate with tools/initdb -usb-identity",
				n, gs.Manufacturer, gs.Product, newMfr, newProd)
		}
	}
	startup := storedUSBTemplate(t, s, "startup")
	if startup.Vid != "0x1d6b" || startup.Pid != "0x1347" || startup.Serial != "deadbeef1337" {
		t.Errorf("the shipped startup template changed identifiers detection rules match: vid %s pid %s serial %s",
			startup.Vid, startup.Pid, startup.Serial)
	}

	// A badger backup carries superseded versions too, so a regenerated file
	// can still hold the old strings although no device would read them.
	// tools/initdb writes live values only; this holds it to that.
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(oldProd)) {
		t.Errorf("%s still contains %q as bytes (a superseded version); regenerate with tools/initdb", src, oldProd)
	}
}

// What the service defaults to, what the fallback script deploys and what the
// CLI's help promises must name the same identity -- and the identifiers
// detection rules match must not move with it.
func TestUSBIdentityDefaultsAgreeEverywhere(t *testing.T) {
	gs := GetDefaultGadgetSettings()
	if gs.Manufacturer != newMfr || gs.Product != newProd {
		t.Errorf("GetDefaultGadgetSettings reports %q / %q, want %q / %q", gs.Manufacturer, gs.Product, newMfr, newProd)
	}
	if gs.Vid != "0x1d6b" || gs.Pid != "0x1347" || gs.Serial != "deadbeef1337" {
		t.Errorf("default identifiers changed: vid %s pid %s serial %s", gs.Vid, gs.Pid, gs.Serial)
	}
	if !strings.Contains(newProd, "P4wnP1") {
		t.Errorf("the product name %q dropped \"P4wnP1\", which detection rules match", newProd)
	}

	script := filepath.Join("..", "dist", "scripts", "servicestart.sh")
	b, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`usb set .*--manufacturer "([^"]*)".*--product "([^"]*)"`).FindSubmatch(b)
	if m == nil {
		t.Fatalf("no `usb set --manufacturer ... --product ...` line in %s; the pattern has stopped matching, so this check cannot fail", script)
	}
	if string(m[1]) != newMfr || string(m[2]) != newProd {
		t.Errorf("%s deploys %q / %q, want %q / %q", script, m[1], m[2], newMfr, newProd)
	}
}
