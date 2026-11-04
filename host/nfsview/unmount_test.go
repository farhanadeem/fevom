package nfsview

import (
	"errors"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestAnUnmountRunsInAProcessOfItsOwn(t *testing.T) {
	old := UnmountProgram
	UnmountProgram = []string{os.Args[0]}
	t.Cleanup(func() { UnmountProgram = old })
	if err := unmountCall(t.TempDir(), 0); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("a folder that is no mount point: %v, want EINVAL", err)
	}
}

func TestAnUnmountThatDoesNotComeBackIsLeft(t *testing.T) {
	oldProg, oldBound := UnmountProgram, unmountChildBound
	UnmountProgram = []string{"/bin/sh", "-c", "sleep 60", "sh"}
	unmountChildBound = 200 * time.Millisecond
	t.Cleanup(func() { UnmountProgram, unmountChildBound = oldProg, oldBound })
	t0 := time.Now()
	err := unmountCall(t.TempDir(), 0)
	if !errors.Is(err, syscall.ETIMEDOUT) || time.Since(t0) > 5*time.Second {
		t.Fatalf("an unmount that does not come back: %v after %v", err, time.Since(t0))
	}
}
