package usb

import (
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

//go:embed firmware.lock
var firmwareLock string

type firmwareFile struct {
	SHA256 string
	Size   int64
	From   string
}

type firmwarePins struct {
	URL     string
	Files   map[string]firmwareFile
	Missing map[string]bool
}

func parseFirmwareLock(text string) (firmwarePins, error) {
	p := firmwarePins{Files: map[string]firmwareFile{}, Missing: map[string]bool{}}
	for i, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) == 0:
		case strings.HasPrefix(f[0], "#"):
		case f[0] == "missing" && len(f) == 2 && checkFirmwareName(f[1]) == nil:
			p.Missing[f[1]] = true
		case f[0] == "url" && len(f) == 2 && strings.Count(f[1], "%s") == 1 && strings.HasPrefix(f[1], "https://"):
			p.URL = f[1]
		case f[0] == "firmware" && (len(f) == 4 || len(f) == 5):
			size, err := strconv.ParseInt(f[2], 10, 64)
			if len(f[1]) != 64 || err != nil || size <= 0 || checkFirmwareName(f[3]) != nil {
				return p, fmt.Errorf("firmware.lock line %d: %q", i+1, line)
			}
			file := firmwareFile{SHA256: f[1], Size: size, From: f[3]}
			if len(f) == 5 {
				if checkFirmwareName(f[4]) != nil {
					return p, fmt.Errorf("firmware.lock line %d: %q", i+1, line)
				}
				file.From = f[4]
			}
			p.Files[f[3]] = file
		default:
			return p, fmt.Errorf("firmware.lock line %d: %q", i+1, line)
		}
	}
	if p.URL == "" {
		return p, errors.New("firmware.lock: no url line")
	}
	return p, nil
}

const maxFirmware = 32 << 20

func checkFirmwareName(name string) error {
	if name == "" || len(name) > 255 || strings.HasPrefix(name, "/") {
		return fmt.Errorf("firmware %q: not a relative path of at most 255 bytes", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("firmware %q: an empty, . or .. part", name)
		}
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._-+/,@", c)) {
			return fmt.Errorf("firmware %q: %q is not a letter, digit or one of ._-+/,@", name, c)
		}
	}
	return nil
}
