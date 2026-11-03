package machines

import (
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestTheDeviceProgramLoadsUnderSignals(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("loading a BPF program needs root (tests/run unit guest runs this privileged)")
	}
	load := func(n int) (lost int, first error) {
		var stop atomic.Bool
		done := make(chan struct{})
		go func() {
			defer close(done)
			for !stop.Load() {
				unix.Kill(os.Getpid(), unix.SIGURG)
			}
		}()
		defer func() { stop.Store(true); <-done }()
		for i := 0; i < n; i++ {
			fd, err := loadDeviceProgram([]uint32{254, 259})
			if err != nil {
				lost++
				if first == nil {
					first = err
				}
				continue
			}
			unix.Close(fd)
		}
		return lost, first
	}
	saved := progLoadTries
	progLoadTries = 1
	once, first := load(2000)
	progLoadTries = saved
	if once != 0 {
		t.Errorf("one try each, the thread's signals blocked: %d of 2000 loads failed; the first: %v", once, first)
	}
	if lost, first := load(2000); lost != 0 {
		t.Errorf("%d of 2000 loads failed with %d tries each; the first: %v", lost, progLoadTries, first)
	}
}

func TestADenyListRefusesTheDevicesSetInIt(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("a cgroup device program needs root (tests/run unit guest runs this privileged)")
	}
	group := "/sys/fs/cgroup/fevtest-usbdeny"
	if err := os.Mkdir(group, 0o755); err != nil && !os.IsExist(err) {
		t.Skipf("no cgroup of its own here: %v", err)
	}
	defer os.Remove(group)
	d, err := AttachDenyList(group)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var st unix.Stat_t
	if err := unix.Stat("/dev/null", &st); err != nil {
		t.Fatal(err)
	}
	null := DeviceNumber{Major: unix.Major(uint64(st.Rdev)), Minor: unix.Minor(uint64(st.Rdev))}
	in := func(script string) error {
		cg, err := unix.Open(group, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(cg)
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: cg}
		return cmd.Run()
	}
	if err := in("true"); err != nil {
		t.Skipf("no process starts in a cgroup of its own here: %v", err)
	}
	opens := func() bool { return in("exec 3</dev/null") == nil }
	if !opens() {
		t.Fatal("/dev/null did not open with the list empty")
	}
	if err := d.Set([]DeviceNumber{null, {Block: true, Major: null.Major, Minor: null.Minor}}); err != nil {
		t.Fatal(err)
	}
	if opens() {
		t.Error("/dev/null opened while the list has it")
	}
	if err := d.Set([]DeviceNumber{{Block: true, Major: null.Major, Minor: null.Minor}}); err != nil {
		t.Fatal(err)
	}
	if !opens() {
		t.Error("/dev/null did not open once the list no longer has it (only a block device of its numbers)")
	}
}
