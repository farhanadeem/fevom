package usb

import (
	"sort"

	"fev/proto/hidfwd"
)

type KeyDevice struct {
	ID         string
	RegistryID uint64
	Info       hidfwd.Info
}

func sortKeys(keys []KeyDevice) {
	sort.Slice(keys, func(i, j int) bool { return keys[i].ID < keys[j].ID })
}
