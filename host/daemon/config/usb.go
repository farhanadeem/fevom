package config

import (
	"fmt"

	api "fev/proto/daemon"
	"fev/proto/relay"
)

const MaxUSBRemembered = 64

func init() {
	checks[api.KeyUSBRemembered] = checkUSBRemembered
}

func checkUSBRemembered(v any) (any, error) {
	list := v.([]string)
	if len(list) > MaxUSBRemembered {
		return nil, fmt.Errorf("holds at most %d devices", MaxUSBRemembered)
	}
	out := []string{}
	seen := map[string]bool{}
	for _, s := range list {
		r, err := api.ParseUSBRemembered(s)
		if err != nil {
			return nil, err
		}
		if r.Machine != "" {
			if err := relay.CheckMachineName(r.Machine); err != nil {
				return nil, err
			}
		}
		id := r
		id.Machine = ""
		if seen[id.String()] {
			return nil, fmt.Errorf("names %s twice", id)
		}
		seen[id.String()] = true
		out = append(out, r.String())
	}
	return out, nil
}
