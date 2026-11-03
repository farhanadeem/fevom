package docker

import (
	"time"

	"fev/host/docker/engine"
)

var LongLived = time.Second

func ends(e engine.Event) bool {
	if e.Type == engine.TypeContainer && e.Action == "die" {
		return true
	}
	return frees(e)
}
