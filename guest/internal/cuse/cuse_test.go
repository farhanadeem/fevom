//go:build linux

package cuse

import (
	"os"
	"path/filepath"
	"testing"
)

func TestACallerIsDyingWhenSIGKILLIsPending(t *testing.T) {
	proc := t.TempDir()
	status := func(pid, pnd, shd string) {
		os.MkdirAll(filepath.Join(proc, pid), 0o755)
		os.WriteFile(filepath.Join(proc, pid, "status"), []byte("Name:\thead\nSigPnd:\t"+pnd+"\nShdPnd:\t"+shd+"\nSigBlk:\t0000000000000000\n"), 0o644)
	}
	status("10", "0000000000000100", "0000000000000000")
	status("11", "0000000000000000", "0000000000000100")
	status("12", "0000000000004000", "0000000000000002")
	for pid, want := range map[uint32]bool{10: true, 11: true, 12: false, 99: true} {
		if got := dying(proc, pid); got != want {
			t.Errorf("pid %d: dying %v, want %v", pid, got, want)
		}
	}
}
