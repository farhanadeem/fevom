package usb

import (
	"strings"
	"testing"
)

func TestTheFirmwareLockReads(t *testing.T) {
	p, err := parseFirmwareLock(firmwareLock)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.URL, "linux-firmware.git") || !strings.Contains(p.URL, "?h=") {
		t.Errorf("url %q", p.URL)
	}
	for _, name := range []string{"ath9k_htc/htc_9271-1.4.0.fw", "rt2870.bin"} {
		if f, ok := p.Files[name]; !ok || f.Size <= 0 {
			t.Errorf("%s: %+v %v", name, f, ok)
		}
	}
	for _, bad := range []string{
		"url http://example.com/%s",
		"firmware 0123 12 x.fw",
		"firmware " + strings.Repeat("a", 64) + " 12 ../x.fw",
		"firmware " + strings.Repeat("a", 64) + " 0 x.fw",
		"missing /etc/passwd",
		"nonsense",
	} {
		if _, err := parseFirmwareLock("url https://example.com/%s\n" + bad + "\n"); err == nil {
			t.Errorf("%q taken", bad)
		}
	}
}

func TestAFirmwareNameIsARelativePathUnderTheCache(t *testing.T) {
	for _, n := range []string{"rt2870.bin", "ath9k_htc/htc_9271-1.4.0.fw", "mediatek/WIFI_RAM_CODE_MT7961_1.bin", "rtl_nic/rtl8153a-2.fw"} {
		if err := checkFirmwareName(n); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
	for _, n := range []string{"", "/etc/passwd", "../x", "a/../b", "a//b", "a b", "a\nb", "./x", strings.Repeat("x", 256)} {
		if checkFirmwareName(n) == nil {
			t.Errorf("%q taken", n)
		}
	}
}
