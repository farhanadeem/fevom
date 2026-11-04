package nfsview

import (
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const UnmountArg = "__fev-unmount"

var UnmountProgram []string

var unmountChildBound = 15 * time.Second

func unmountCall(path string, flags int) error {
	if len(UnmountProgram) == 0 {
		return unix.Unmount(path, flags)
	}
	args := append(append([]string{}, UnmountProgram[1:]...), UnmountArg, strconv.Itoa(flags), path)
	cmd := exec.Command(UnmountProgram[0], args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("unmount %s: %w", path, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		var exit *exec.ExitError
		switch {
		case err == nil:
			return nil
		case errors.As(err, &exit) && exit.ExitCode() > 0 && exit.ExitCode() < 255:
			return syscall.Errno(exit.ExitCode())
		}
		return fmt.Errorf("unmount %s: %w", path, err)
	case <-time.After(unmountChildBound):
		cmd.Process.Kill()
		return fmt.Errorf("unmount %s: not back in %v, left to itself: %w", path, unmountChildBound, syscall.ETIMEDOUT)
	}
}

func UnmountMain(args []string) int {
	if len(args) != 2 {
		return 255
	}
	flags, err := strconv.Atoi(args[0])
	if err != nil {
		return 255
	}
	if err := unix.Unmount(args[1], flags); err != nil {
		var errno syscall.Errno
		if errors.As(err, &errno) && errno > 0 && errno < 255 {
			return int(errno)
		}
		return 255
	}
	return 0
}
