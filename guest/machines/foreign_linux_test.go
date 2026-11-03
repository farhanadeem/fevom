package machines

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAnotherProductsMachineIsMadeAFevMachine(t *testing.T) {
	cfg := []byte(`{"version":1,"host_uid":501,"subvolumes":[],"record":{"name":"ubuntu","image":{"arch":"arm64","distro":"ubuntu","variant":"default","version":"resolute"},"config":{"default_username":"ada"}}}`)
	a, foreign, err := foreignConfig(cfg)
	if err != nil || !foreign || a.Name != "ubuntu" || a.Image.Release != "resolute" || a.User.Name != "ada" || a.User.UID != 501 {
		t.Fatalf("%+v %v %v", a, foreign, err)
	}
	if err := checkImageRef(a.Image); err != nil {
		t.Error(err)
	}
	if _, foreign, _ := foreignConfig([]byte(`{"version":1,"name":"dev","image":{}}`)); foreign {
		t.Error("fev's own config entry read as another product's")
	}
	if _, _, err := foreignConfig([]byte(`{"version":1,"record":{},"subvolumes":[{"path":"/var/lib/docker"}]}`)); err == nil {
		t.Error("nested subvolumes taken")
	}

	root := t.TempDir()
	mk := func(p string) { os.MkdirAll(filepath.Join(root, p), 0o755) }
	ln := func(target, p string) {
		mk(filepath.Dir(p))
		if err := os.Symlink(target, filepath.Join(root, p)); err != nil {
			t.Fatal(err)
		}
	}
	file := func(p, data string) {
		mk(filepath.Dir(p))
		os.WriteFile(filepath.Join(root, p), []byte(data), 0o644)
	}
	mk("opt/prod-guest")
	mk("run")
	mk("usr/bin")
	file("usr/bin/true", "")
	ln("/opt/prod-guest/etc/profile.sh", "etc/profile.d/prod.sh")
	ln("/opt/prod-guest/bin/mac", "usr/local/bin/mac")
	ln("../../../opt/prod-guest/bin/prodctl", "usr/local/bin/prodctl")
	ln("/opt/prod-guest/etc/resolv.conf", "etc/resolv.conf")
	ln("/usr/bin/true", "usr/local/bin/mine")
	ln("/proc/self/mounts", "etc/mtab")
	ln("../run/nowhere", "etc/runlink")
	ln("/dev/null", "etc/systemd/system/systemd-resolved.service")
	file("etc/systemd/system/systemd-resolved.service.d/override.conf", "[Service]\nWatchdogSec=0\n")
	file("usr/lib/systemd/system/systemd-resolved.service", "[Unit]\nDescription=resolver\n\n[Install]\nWantedBy=sysinit.target\nAlias=dbus-org.freedesktop.resolve1.service\n")
	said, err := foreignFixups(root)
	if err != nil {
		t.Fatal(err)
	}
	gone := func(p string) bool {
		_, err := os.Lstat(filepath.Join(root, p))
		return os.IsNotExist(err)
	}
	for _, p := range []string{"etc/profile.d/prod.sh", "usr/local/bin/mac", "usr/local/bin/prodctl", "opt/prod-guest", "etc/systemd/system/systemd-resolved.service.d"} {
		if !gone(p) {
			t.Errorf("%s is left", p)
		}
	}
	for _, p := range []string{"usr/local/bin/mine", "etc/mtab", "etc/runlink", "opt"} {
		if gone(p) {
			t.Errorf("%s was taken", p)
		}
	}
	for link, want := range map[string]string{
		"etc/resolv.conf": "../run/systemd/resolve/stub-resolv.conf",
		"etc/systemd/system/sysinit.target.wants/systemd-resolved.service": "/usr/lib/systemd/system/systemd-resolved.service",
		"etc/systemd/system/dbus-org.freedesktop.resolve1.service":         "/usr/lib/systemd/system/systemd-resolved.service",
	} {
		if got, err := os.Readlink(filepath.Join(root, link)); err != nil || got != want {
			t.Errorf("%s: %q %v", link, got, err)
		}
	}
	if j := strings.Join(said, "\n"); !strings.Contains(j, "removed the empty folder /opt/prod-guest") || !strings.Contains(j, "unmasked systemd-resolved.service") {
		t.Errorf("said:\n%s", j)
	}
	if again, err := foreignFixups(root); err != nil || len(again) != 0 {
		t.Errorf("again: %q %v", again, err)
	}
}

func TestAHostileArchivesFixupsStayInsideTheRoot(t *testing.T) {
	top := t.TempDir()
	outside := filepath.Join(top, "outside")
	victim := filepath.Join(outside, "victim", "important.conf")
	os.MkdirAll(filepath.Dir(victim), 0o755)
	os.WriteFile(victim, []byte("keep"), 0o644)
	os.MkdirAll(filepath.Join(outside, "bin"), 0o755)
	os.Symlink("/opt/prod-guest/bin/x", filepath.Join(outside, "bin", "x"))
	os.MkdirAll(filepath.Join(outside, "etc", "systemd", "system", "systemd-resolved.service.d"), 0o755)
	os.Symlink("/dev/null", filepath.Join(outside, "etc", "systemd", "system", "systemd-resolved.service"))
	os.MkdirAll(filepath.Join(outside, "lib", "systemd", "system"), 0o755)
	os.WriteFile(filepath.Join(outside, "lib", "systemd", "system", "systemd-resolved.service"), []byte("[Install]\nWantedBy=multi-user.target\n"), 0o644)
	os.MkdirAll(filepath.Join(outside, "opt", "prod-guest"), 0o755)
	snapshot := func() string {
		var b strings.Builder
		filepath.Walk(outside, func(p string, fi os.FileInfo, err error) error {
			if err == nil {
				l, _ := os.Readlink(p)
				fmt.Fprintf(&b, "%s %v %s\n", p, fi.Mode(), l)
			}
			return nil
		})
		return b.String()
	}
	before := snapshot()

	newRoot := func(t *testing.T) (string, func(string, string), func(string, string)) {
		root := filepath.Join(t.TempDir(), "root")
		mk := func(p string) { os.MkdirAll(filepath.Join(root, p), 0o755) }
		mk("usr/bin")
		mk("run")
		ln := func(target, p string) {
			mk(filepath.Dir(p))
			if err := os.Symlink(target, filepath.Join(root, p)); err != nil {
				t.Fatal(err)
			}
		}
		file := func(p, data string) {
			mk(filepath.Dir(p))
			os.WriteFile(filepath.Join(root, p), []byte(data), 0o644)
		}
		return root, ln, file
	}
	for _, c := range []struct {
		name    string
		make    func(ln, file func(string, string))
		refused bool
	}{
		{"an Alias with ..", func(ln, file func(string, string)) {
			ln("/dev/null", "etc/systemd/system/systemd-resolved.service")
			file("usr/lib/systemd/system/systemd-resolved.service", "[Install]\nAlias=../../../../../../../../.."+victim+"\n")
		}, true},
		{"a WantedBy with ..", func(ln, file func(string, string)) {
			ln("/dev/null", "etc/systemd/system/systemd-resolved.service")
			file("usr/lib/systemd/system/systemd-resolved.service", "[Install]\nWantedBy=../../../../../../../.."+outside+"/made\n")
		}, true},
		{"an absolute link out for a folder", func(ln, file func(string, string)) {
			ln(outside+"/bin", "usr/local/bin")
			ln(outside+"/etc", "etc")
			ln(outside+"/lib", "lib")
			ln(outside+"/opt", "opt")
		}, false},
		{"a link out through ..", func(ln, file func(string, string)) {
			ln("../../../../../../../.."+outside+"/etc", "etc")
			ln("../../../../../../../.."+outside+"/lib", "lib")
		}, false},
		{"the drop-ins a link out", func(ln, file func(string, string)) {
			ln("/dev/null", "etc/systemd/system/systemd-resolved.service")
			ln(outside+"/victim", "etc/systemd/system/systemd-resolved.service.d")
			file("usr/lib/systemd/system/systemd-resolved.service", "[Install]\nWantedBy=multi-user.target\n")
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, ln, file := newRoot(t)
			c.make(ln, file)
			_, err := foreignFixups(root)
			if c.refused && err == nil {
				t.Error("taken")
			}
			if after := snapshot(); after != before {
				t.Fatalf("outside the root changed:\n%s\nwas\n%s", after, before)
			}
		})
	}
}
