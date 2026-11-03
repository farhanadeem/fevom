package usb

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const firmwareBound = 45 * time.Second

func (m *Manager) enableFirmware() {
	if m.o.FirmwareDir == nil {
		return
	}
	dir, err := m.o.FirmwareDir()
	if err != nil {
		m.o.Logf("usb: no firmware cache (%v): a device's firmware is not fetched", err)
		return
	}
	m.mu.Lock()
	m.firmwareDir = dir
	m.mu.Unlock()
	if err := os.WriteFile(filepath.Join(m.o.Sys, "module/firmware_class/parameters/path"), []byte(dir), 0); err != nil {
		m.o.Logf("usb: firmware_class's path: %v", err)
	}
	if err := os.WriteFile(filepath.Join(m.proc(), "sys/kernel/firmware_config/force_sysfs_fallback"), []byte("1"), 0); err != nil {
		m.o.Logf("usb: the firmware fallback: %v: a device's firmware is not fetched", err)
	}
}

func (m *Manager) proc() string {
	if m.o.Proc != "" {
		return m.o.Proc
	}
	return "/proc"
}

func (m *Manager) firmwareEvent(ev map[string]string) {
	if ev["SUBSYSTEM"] != "firmware" || ev["ACTION"] != "add" || ev["DEVPATH"] == "" {
		return
	}
	go m.serveFirmware(ev["DEVPATH"], ev["FIRMWARE"])
}

func (m *Manager) serveFirmware(devpath, name string) {
	dir := filepath.Join(m.o.Sys, filepath.Clean("/"+devpath))
	data, err := m.firmware(name)
	if err == nil {
		err = loadFirmware(dir, data)
	}
	if err != nil {
		m.o.Logf("usb: firmware %s: %v", name, err)
		os.WriteFile(filepath.Join(dir, "loading"), []byte("-1"), 0)
		return
	}
	m.o.Logf("usb: firmware %s given to its driver (%d bytes)", name, len(data))
}

func loadFirmware(dir string, data []byte) error {
	if err := os.WriteFile(filepath.Join(dir, "loading"), []byte("1"), 0); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "data"), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "loading"), []byte("0"), 0)
}

func (m *Manager) firmware(name string) ([]byte, error) {
	if err := checkFirmwareName(name); err != nil {
		return nil, err
	}
	pins, err := parseFirmwareLock(m.lock())
	if err != nil {
		return nil, err
	}
	pin, ok := pins.Files[name]
	switch {
	case pins.Missing[name]:
		return nil, errors.New("linux-firmware has no such file")
	case !ok:
		return nil, errors.New("not a file this kernel's drivers name (guest/usb/firmware.lock)")
	}
	m.fetch.Lock()
	defer m.fetch.Unlock()
	m.mu.Lock()
	cache := m.firmwareDir
	m.mu.Unlock()
	if cache == "" {
		return nil, errors.New("no firmware cache")
	}
	path := filepath.Join(cache, name)
	if b, err := os.ReadFile(path); err == nil && pin.matches(b) {
		return b, nil
	}
	url := m.o.FirmwareURL
	if url == "" {
		url = pins.URL
	}
	src := fmt.Sprintf(url, pin.From)
	ctx, cancel := context.WithTimeout(context.Background(), firmwareBound)
	defer cancel()
	b, err := fetchFirmware(ctx, src, pin)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	tmp := path + ".part"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return nil, err
	}
	m.o.Logf("usb: firmware %s fetched from %s", name, strings.SplitN(src, "?", 2)[0])
	return b, nil
}

func (m *Manager) lock() string {
	if m.o.FirmwareLock != "" {
		return m.o.FirmwareLock
	}
	return firmwareLock
}

func (f firmwareFile) matches(b []byte) bool {
	sum := sha256.Sum256(b)
	return int64(len(b)) == f.Size && hex.EncodeToString(sum[:]) == f.SHA256
}

func fetchFirmware(ctx context.Context, src string, pin firmwareFile) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("the fetch: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the fetch: %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, min(pin.Size, maxFirmware)+1))
	if err != nil {
		return nil, fmt.Errorf("the fetch: %w", err)
	}
	if !pin.matches(b) {
		return nil, fmt.Errorf("the file fetched (%d bytes) is not the one pinned (%d bytes, sha256 %.16s)", len(b), pin.Size, pin.SHA256)
	}
	return b, nil
}
