package usb

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAFirmwareRequestIsAnsweredFromLinuxFirmware(t *testing.T) {
	file := []byte(strings.Repeat("fw", 3000))
	sum := sha256.Sum256(file)
	var fetches atomic.Int32
	served := file
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		if r.URL.Path != "/ath9k_htc/htc_9271-1.4.0.fw" {
			http.NotFound(w, r)
			return
		}
		w.Write(served)
	}))
	defer srv.Close()
	sys, proc, cache := t.TempDir(), t.TempDir(), t.TempDir()
	for _, p := range []string{filepath.Join(sys, "module/firmware_class/parameters/path"), filepath.Join(proc, "sys/kernel/firmware_config/force_sysfs_fallback")} {
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, nil, 0o644)
	}
	lock := fmt.Sprintf("url https://example.com/%%s\nfirmware %s %d ath9k_htc/htc_9271-1.4.0.fw\nfirmware %s 4 other.fw\nmissing gone.fw\n",
		hex.EncodeToString(sum[:]), len(file), strings.Repeat("0", 64))
	m := NewManager(Options{
		Sys: sys, Proc: proc, Machines: func() []Machine { return nil },
		FirmwareDir: func() (string, error) { return cache, nil }, FirmwareURL: srv.URL + "/%s", FirmwareLock: lock,
	})
	m.enableFirmware()
	if b, _ := os.ReadFile(filepath.Join(proc, "sys/kernel/firmware_config/force_sysfs_fallback")); string(b) != "1" {
		t.Errorf("the fallback: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(sys, "module/firmware_class/parameters/path")); string(b) != cache {
		t.Errorf("firmware_class's path: %q", b)
	}
	request := func(name string) (string, []byte) {
		dev := "/devices/platform/vhci_hcd.0/usb3/3-1/3-1:1.0/firmware/" + strings.ReplaceAll(name, "/", "!")
		dir := filepath.Join(sys, dev)
		os.MkdirAll(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "loading"), nil, 0o644)
		os.WriteFile(filepath.Join(dir, "data"), nil, 0o644)
		m.serveFirmware(dev, name)
		loading, _ := os.ReadFile(filepath.Join(dir, "loading"))
		data, _ := os.ReadFile(filepath.Join(dir, "data"))
		return string(loading), data
	}
	for i := 0; i < 2; i++ {
		loading, data := request("ath9k_htc/htc_9271-1.4.0.fw")
		if loading != "0" || string(data) != string(file) {
			t.Fatalf("request %d: loading %q, %d bytes", i+1, loading, len(data))
		}
	}
	if fetches.Load() != 1 {
		t.Errorf("%d fetches for two requests", fetches.Load())
	}
	for _, name := range []string{"other.fw", "gone.fw", "unpinned.fw", "../etc/passwd"} {
		if loading, _ := request(name); loading != "-1" {
			t.Errorf("%s: loading %q", name, loading)
		}
	}
	os.Remove(filepath.Join(cache, "ath9k_htc/htc_9271-1.4.0.fw"))
	served = []byte("not the pinned file")
	if loading, _ := request("ath9k_htc/htc_9271-1.4.0.fw"); loading != "-1" {
		t.Errorf("a file not the pinned one: loading %q", loading)
	}
}
