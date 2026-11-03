# USB devices

fev gives Linux your Mac's USB devices in two ways.

**Forwarded**: serial ports and security keys stay your Mac's, and Linux uses them at the same
time. Every serial port the Mac has is `/dev/cu.NAME` and `/dev/tty.NAME` in containers and
machines (owner root, group `dialout`, mode 0660), under the names macOS gives it; every FIDO
security key is a `/dev/hidrawN` (mode 0666), so `ssh-keygen -t ed25519-sk` and `fido2-token` in
a machine use it. The Mac's port or key is opened only while a Linux program has
the node open. `fev config set serial.forward false` and `fev config set keys.forward false`
turn them off.

**Passthrough**: any other device is given to Linux alone, and macOS cannot use it until it is
given back:

```sh
fev usb list                        # the devices, with their IDs and how Linux has each
fev usb info 03200000               # one device: its interfaces, and once attached its drivers and /dev nodes
fev usb attach 03200000             # give it to Linux: every machine that is not isolated, and containers
fev usb attach 03200000 -m ubuntu   # to one machine alone; a network adapter's interface moves into it
fev usb attach 03200000 --remember  # and again whenever it is plugged in while fev's VM runs
fev usb detach 03200000 [--forget]  # give it back (also by the Linux port number usb list shows)
fev serial list                     # the Mac's serial ports, under both their names
```

An ID is the device's location on the Mac in eight hex digits (`03200000`: bus 3, port 2);
it stays while the device stays in that port. A device's `VENDOR:PRODUCT` in hex works too
when only one device has it. Fevom's Devices tab does the same.

Taking a device from macOS needs the admin helper (`sudo fev setup --admin`, see
[the admin helper](admin-helper.md)). The first time a device is attached, the admin helper
shows a dialog, "Give "NAME" to Linux?"; only a click on **Give to Linux** gives it (Return
keeps it on the Mac). A drive, a keyboard and a mouse are asked about every time, a remembered
drive at each plug: with nobody at the Mac to answer, it stays the Mac's until it is plugged in
again. A drive's volumes are ejected first, as Finder's eject does; one in use is refused. The first
drive given to Linux also brings macOS's own question, whether the admin helper may access
files on a removable volume: Linux has the drive only once it is allowed (System Settings,
Privacy & Security, Files and Folders), and macOS asks again after an update. Attaching a
forwarded device (a serial adapter or a key) takes it from macOS, and asks first.

In a container, a device's node is given as on Linux: `docker run --device /dev/ttyUSB0`,
`--device /dev/sda`, or `--device /dev/bus/usb` for libusb programs. In a machine its nodes
appear in `/dev` as the device is attached and go when it leaves, with the groups a Linux
desktop gives them: the machine's user opens a tty (`dialout`) and the device itself under
`/dev/bus/usb` (`plugdev`), so `adb`, `fastboot` and other libusb programs need no sudo. An
isolated machine never gets a device. A remembered device for one machine is attached when
that machine starts.

Pulling a device out, or fev stopping, gives it back to macOS; a program reading it in Linux
gets an error, and nothing hangs. A device that leaves while Linux has it and comes back in the
same port within 30 seconds goes back to Linux, asked for as any attach: this is how a phone
in fastboot after `adb reboot bootloader`, or a board after a firmware download, stays
Linux's. `fev usb detach` gives a remembered device back until it is unplugged.

Some Wi-Fi and Ethernet adapters need firmware. fev ships none: the first time a driver asks
for a file, fev downloads it from linux-firmware (a fixed release, checked against its SHA-256)
and keeps it on the VM's disk.
