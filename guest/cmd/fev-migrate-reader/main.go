package main

import (
	"archive/tar"
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"fev/guest/internal/sparsetar"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: fev-migrate-reader read|sum|probe DIR")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "read":
		err = read(os.Args[2], os.Stdout, os.Stderr)
	case "sum":
		err = sum(os.Args[2], os.Stdout)
	case "probe":
	default:
		fmt.Fprintln(os.Stderr, "usage: fev-migrate-reader read|sum|probe DIR")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fev-migrate-reader:", err)
		os.Exit(1)
	}
}

func xattrs(path string) (map[string][]byte, error) {
	size, err := unix.Llistxattr(path, nil)
	if errors.Is(err, unix.ENOTSUP) {
		return nil, nil
	}
	if err != nil || size == 0 {
		return nil, err
	}
	buf := make([]byte, size)
	if size, err = unix.Llistxattr(path, buf); err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for _, k := range strings.Split(strings.TrimRight(string(buf[:size]), "\x00"), "\x00") {
		if k == "" {
			continue
		}
		n, err := unix.Lgetxattr(path, k, nil)
		if errors.Is(err, unix.ENODATA) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		v := make([]byte, n)
		if n, err = unix.Lgetxattr(path, k, v); err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		out[k] = v[:n]
	}
	return out, nil
}

func timespec(t unix.Timespec) time.Time { return time.Unix(t.Sec, t.Nsec) }

const endLine = "fev-migrate-reader: end"

type counted struct {
	w io.Writer
	n int64
}

func (c *counted) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func read(dir string, out, warn io.Writer) error {
	cw := &counted{w: out}
	bw := bufio.NewWriterSize(cw, 1<<20)
	tw := sparsetar.NewWriter(bw)
	entries := 0
	links := map[[2]uint64]string{}
	var sockets []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		name := "./" + filepath.ToSlash(rel)
		if rel == "." {
			name = "./"
		}
		entries++
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return err
		}
		h := &tar.Header{Name: name, Mode: int64(st.Mode & 0o7777), Uid: int(st.Uid), Gid: int(st.Gid),
			ModTime: timespec(st.Mtim), AccessTime: timespec(st.Atim), ChangeTime: timespec(st.Ctim),
			Format: tar.FormatPAX}
		kind := uint32(st.Mode) & unix.S_IFMT
		if kind != unix.S_IFDIR && st.Nlink > 1 {
			key := [2]uint64{uint64(st.Dev), st.Ino}
			if first, ok := links[key]; ok {
				h.Typeflag, h.Linkname = tar.TypeLink, first
				return tw.WriteHeader(h)
			}
			links[key] = name
		}
		switch kind {
		case unix.S_IFDIR:
			h.Typeflag = tar.TypeDir
			if rel != "." {
				h.Name += "/"
			}
		case unix.S_IFREG:
			h.Typeflag, h.Size = tar.TypeReg, st.Size
		case unix.S_IFLNK:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			h.Typeflag, h.Linkname = tar.TypeSymlink, target
		case unix.S_IFCHR, unix.S_IFBLK:
			h.Typeflag = tar.TypeChar
			if kind == unix.S_IFBLK {
				h.Typeflag = tar.TypeBlock
			}
			h.Devmajor, h.Devminor = int64(unix.Major(uint64(st.Rdev))), int64(unix.Minor(uint64(st.Rdev)))
		case unix.S_IFIFO:
			h.Typeflag = tar.TypeFifo
		default:
			sockets = append(sockets, rel)
			return nil
		}
		xa, err := xattrs(path)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		for k, v := range xa {
			if h.PAXRecords == nil {
				h.PAXRecords = map[string]string{}
			}
			h.PAXRecords["SCHILY.xattr."+k] = string(v)
		}
		if h.Typeflag != tar.TypeReg {
			return tw.WriteHeader(h)
		}
		f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		if err := tw.WriteFile(h, f); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, s := range sockets {
		fmt.Fprintf(warn, "%s: a socket, which no archive carries\n", s)
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	_, err = fmt.Fprintf(warn, "%s %d %d\n", endLine, entries-len(sockets), cw.n)
	return err
}

func sum(dir string, out io.Writer) error {
	var lines []string
	first := map[[2]uint64]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return err
		}
		kind := map[uint32]string{unix.S_IFREG: "f", unix.S_IFDIR: "d", unix.S_IFLNK: "l", unix.S_IFIFO: "p",
			unix.S_IFCHR: "c", unix.S_IFBLK: "b", unix.S_IFSOCK: "s"}[uint32(st.Mode)&unix.S_IFMT]
		var extra string
		switch kind {
		case "f":
			key := [2]uint64{uint64(st.Dev), st.Ino}
			if st.Nlink > 1 {
				if f, ok := first[key]; ok {
					extra = "link=" + strconv.Quote(f) + " "
				} else {
					first[key] = rel
				}
			}
			h, holes, err := fileSum(path, st.Size)
			if err != nil {
				return err
			}
			extra += fmt.Sprintf("size=%d sha=%s holes=%d", st.Size, h, holes)
		case "l":
			t, _ := os.Readlink(path)
			extra = "-> " + strconv.Quote(t)
		case "c", "b":
			extra = fmt.Sprintf("rdev=%d,%d", unix.Major(uint64(st.Rdev)), unix.Minor(uint64(st.Rdev)))
		}
		xa, err := xattrs(path)
		if err != nil {
			return err
		}
		keys := make([]string, 0, len(xa))
		for k := range xa {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var xs []string
		for _, k := range keys {
			s := sha256.Sum256(xa[k])
			xs = append(xs, k+"="+hex.EncodeToString(s[:6]))
		}
		lines = append(lines, fmt.Sprintf("%q %s %04o %d:%d mtime=%d.%09d %s xattrs=[%s]",
			rel, kind, st.Mode&0o7777, st.Uid, st.Gid, st.Mtim.Sec, st.Mtim.Nsec, extra, strings.Join(xs, ",")))
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(lines)
	bw := bufio.NewWriter(out)
	for _, l := range lines {
		fmt.Fprintln(bw, l)
	}
	return bw.Flush()
}

func fileSum(path string, size int64) (string, int64, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", 0, err
	}
	frags, holed, err := sparsetar.Fragments(f, size)
	if err != nil {
		return "", 0, err
	}
	var holes int64
	if holed {
		holes = size
		for _, fr := range frags {
			holes -= fr[1]
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:8]), holes, nil
}
