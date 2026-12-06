//go:build linux
// +build linux

package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mame82/P4wnP1_aloa/common"
	pb "github.com/mame82/P4wnP1_aloa/proto"
)

// The two paths into USB Mass Storage disagreed about whose job it was to
// turn a name into a path.
//
// DeployGadgetSettings prefixed the image directory. MountUMSFile wrote the
// caller's string straight into configfs. ListUmsImageFlashdrive and
// ListUmsImageCdrom both return BARE NAMES, so the obvious sequence -- list
// the images, mount one -- could only fail, and failed in the least helpful
// way available: the kernel resolves the backing path itself, so the error
// came back as ENOENT against the configfs attribute, naming
// /sys/kernel/config/.../lun.0/file rather than the image that was missing.
//
// Caught on real hardware. Mass storage deployed, the device reported
// success, and no disk appeared on the host.
func TestUMSBackingPath(t *testing.T) {
	for _, c := range []struct {
		name  string
		cdrom bool
		want  string
	}{
		// The case that was broken: a bare name from the listing RPCs.
		{"test.bin", false, common.PATH_IMAGE_FLASHDRIVE + "/test.bin"},
		{"test.img", false, common.PATH_IMAGE_FLASHDRIVE + "/test.img"},
		{"test.iso", true, common.PATH_IMAGE_CDROM + "/test.iso"},
		{"UPPER.ISO", true, common.PATH_IMAGE_CDROM + "/UPPER.ISO"},

		// Empty is meaningful and must pass through untouched: it means "no
		// media". Prefixing it would produce the directory path, which the
		// kernel cannot open as a backing file.
		{"", false, ""},
		{"", true, ""},
	} {
		got, err := umsBackingPath(c.name, c.cdrom)
		if err != nil || got != c.want {
			t.Errorf("umsBackingPath(%q, cdrom=%v) = %q, %v; want %q",
				c.name, c.cdrom, got, err, c.want)
		}
	}
}

// The USB disk is READ-WRITE to whatever computer it is plugged into. Before
// 2026-12-06 an absolute path or a ../ walk was honoured, so a console user
// could hand the host /etc/shadow or the SD card itself, past every folder
// rule FSReadFile and FSWriteFile enforce. Each of these must be refused.
func TestUMSBackingPathRefusesEscapes(t *testing.T) {
	for _, c := range []struct {
		name  string
		cdrom bool
	}{
		{"/etc/shadow", false},
		{"/dev/mmcblk0", false},
		{"/srv/images/payload.img", false},
		{"/srv/images/payload.iso", true},
		{"../../../../etc/shadow.img", false},
		{"../flashdrive/x.iso", true},
		{"sub/inner.img", false},
		{`..\x.img`, false},
		{"a\x00.img", false},
		{".", false},
		{"..", true},
		{".hidden.img", false},
		// Wrong extension for the kind: the listing would never show it.
		{"notes.txt", false},
		{"disk.iso", false},
		{"disk.img", true},
		{"shadow", false},
	} {
		if got, err := umsBackingPath(c.name, c.cdrom); err == nil {
			t.Errorf("umsBackingPath(%q, cdrom=%v) = %q with no error; it must be refused",
				c.name, c.cdrom, got)
		}
	}
}

// Whatever else changes, a bare name must not reach the kernel unresolved --
// that is the specific failure, and it is silent.
func TestUMSBareNameIsAlwaysResolved(t *testing.T) {
	for _, c := range []struct {
		n     string
		cdrom bool
	}{{"a.bin", false}, {"deeply.named.file.img", false}, {"image.iso", true}} {
		got, err := umsBackingPath(c.n, c.cdrom)
		if err != nil {
			t.Fatalf("umsBackingPath(%q) refused a plain name: %v", c.n, err)
		}
		if got == c.n || !filepath.IsAbs(got) {
			t.Errorf("umsBackingPath(%q, cdrom=%v) = %q, which is not an absolute path "+
				"inside the image folder", c.n, c.cdrom, got)
		}
	}
}

// The two image directories must stay distinct, or a cdrom image would be
// looked for among the flashdrives.
func TestUMSDirectoriesDiffer(t *testing.T) {
	if common.PATH_IMAGE_CDROM == common.PATH_IMAGE_FLASHDRIVE {
		t.Fatal("the cdrom and flashdrive image directories are the same path")
	}
	a, _ := umsBackingPath("x.img", false)
	b, _ := umsBackingPath("x.iso", true)
	if filepath.Dir(a) == filepath.Dir(b) {
		t.Error("cdrom and flashdrive images resolve into the same folder")
	}
}

// withImageDirs points the resolver at temporary folders for one test.
func withImageDirs(t *testing.T) (flash, cdrom string) {
	t.Helper()
	root := t.TempDir()
	flash = filepath.Join(root, "ums", "flashdrive")
	cdrom = filepath.Join(root, "ums", "cdrom")
	for _, d := range []string{flash, cdrom} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	oldF, oldC := umsFlashdriveDir, umsCdromDir
	umsFlashdriveDir, umsCdromDir = flash, cdrom
	t.Cleanup(func() { umsFlashdriveDir, umsCdromDir = oldF, oldC })
	return flash, cdrom
}

// A plain name is only the first gate. A SYMLINK inside the image folder
// pointing at the SD card is the same escape as the absolute path was, so the
// file behind the name is checked with every link followed.
func TestUMSResolveImage(t *testing.T) {
	flash, cdrom := withImageDirs(t)
	outside := filepath.Join(filepath.Dir(filepath.Dir(flash)), "secret.img")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(flash, "good.img"), []byte("x"), 0644))
	must(os.WriteFile(filepath.Join(cdrom, "good.iso"), []byte("x"), 0644))
	must(os.WriteFile(outside, []byte("secret"), 0644))
	must(os.Mkdir(filepath.Join(flash, "dir.img"), 0755))
	must(os.Symlink(outside, filepath.Join(flash, "escape.img")))
	must(os.Symlink("/dev/null", filepath.Join(flash, "device.img")))
	must(os.Symlink(filepath.Join(flash, "good.img"), filepath.Join(flash, "inside.img")))
	must(os.Symlink(filepath.Join(flash, "good.img"), filepath.Join(cdrom, "cross.iso")))

	resolve := func(name string, isCD bool) (string, error) {
		p, err := umsBackingPath(name, isCD)
		if err != nil {
			return "", err
		}
		return umsResolveImage(p, isCD)
	}

	for _, ok := range []struct {
		name string
		cd   bool
	}{{"good.img", false}, {"good.iso", true}, {"inside.img", false}} {
		if _, err := resolve(ok.name, ok.cd); err != nil {
			t.Errorf("%s: refused a real image in the folder: %v", ok.name, err)
		}
	}
	for _, bad := range []struct {
		name, why string
		cd        bool
	}{
		{"escape.img", "symlink out of the folder", false},
		{"device.img", "symlink to a device", false},
		{"dir.img", "a directory", false},
		{"missing.img", "a file that does not exist", false},
		{"cross.iso", "a CD-ROM name resolving into the flash-drive folder", true},
	} {
		if got, err := resolve(bad.name, bad.cd); err == nil {
			t.Errorf("%s (%s) resolved to %q; it must be refused", bad.name, bad.why, got)
		} else if strings.Contains(err.Error(), outside) {
			t.Errorf("%s: the error names the outside target %q; it should not", bad.name, outside)
		}
	}
}

// A bad name must be refused by validation, BEFORE DeployGadgetSettings tears
// the running gadget down: a deploy that fails halfway leaves the host with
// no USB functions at all, which on a CardputerZero can be the only link in.
func TestUMSBadNameFailsValidation(t *testing.T) {
	gs := GetDefaultGadgetSettings()
	gs.Use_UMS = true
	gs.UmsSettings = &pb.GadgetSettingsUMS{File: "/dev/mmcblk0"}
	if err := ValidateGadgetSetting(&gs); err == nil {
		t.Fatal("ValidateGadgetSetting accepted a mass-storage image of /dev/mmcblk0")
	}
}

// A name that passes the name rules but has no usable file behind it must be
// refused by validation too: missing, a symlink out of the folder, or not a
// regular file. The file check used to run only after the old gadget had been
// destroyed, so the host lost every USB function over a typo.
func TestUMSBadImageFailsValidation(t *testing.T) {
	flash, _ := withImageDirs(t)
	outside := filepath.Join(filepath.Dir(filepath.Dir(flash)), "secret.img")
	if err := os.WriteFile(outside, []byte("secret"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(flash, "good.img"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(flash, "escape.img")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(flash, "dir.img"), 0755); err != nil {
		t.Fatal(err)
	}
	gs := GetDefaultGadgetSettings()
	gs.Use_UMS = true
	for _, bad := range []string{"missing.img", "escape.img", "dir.img"} {
		gs.UmsSettings = &pb.GadgetSettingsUMS{File: bad}
		if err := ValidateGadgetSetting(&gs); err == nil {
			t.Errorf("ValidateGadgetSetting accepted mass-storage image %q", bad)
		}
	}
	for _, ok := range []string{"good.img", ""} {
		gs.UmsSettings = &pb.GadgetSettingsUMS{File: ok}
		if err := ValidateGadgetSetting(&gs); err != nil {
			t.Errorf("ValidateGadgetSetting refused image %q: %v", ok, err)
		}
	}
}
