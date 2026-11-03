package main

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"fev/guest/internal/sparsetar"
)

func TestTheReaderWritesEveryKindOfEntryAndNamesASocket(t *testing.T) {
	d, err := os.MkdirTemp("/tmp", "fmr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	os.WriteFile(filepath.Join(d, "plain"), []byte("hello\n"), 0o640)
	os.Mkdir(filepath.Join(d, "dir"), 0o750)
	os.WriteFile(filepath.Join(d, "dir", "a"), []byte("hard\n"), 0o644)
	os.Link(filepath.Join(d, "dir", "a"), filepath.Join(d, "b"))
	os.Symlink("plain", filepath.Join(d, "link"))
	if err := unix.Mkfifo(filepath.Join(d, "fifo"), 0o620); err != nil {
		t.Fatal(err)
	}
	f, _ := os.Create(filepath.Join(d, "sparse"))
	f.WriteAt(bytes.Repeat([]byte("s"), 4096), 48<<20)
	f.Truncate(64 << 20)
	f.Close()
	xattr := unix.Lsetxattr(filepath.Join(d, "plain"), "user.fev", []byte("value"), 0) == nil
	mtime := time.Unix(1234567890, 123456789)
	os.Chtimes(filepath.Join(d, "plain"), mtime, mtime)
	l, err := net.Listen("unix", filepath.Join(d, "sock"))
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()

	var out, warn bytes.Buffer
	if err := read(d, &out, &warn); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warn.String(), "sock: a socket") {
		t.Errorf("warnings: %q", warn.String())
	}
	size := out.Len()
	tr := tar.NewReader(&out)
	got := map[string]*tar.Header{}
	var order []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got[h.Name] = h
		order = append(order, h.Name)
		io.Copy(io.Discard, tr)
	}
	if len(order) == 0 || order[0] != "./" {
		t.Fatalf("entries %q", order)
	}
	if h := got["./plain"]; h == nil || !h.ModTime.Equal(mtime) || h.Mode != 0o640 || (xattr && h.PAXRecords["SCHILY.xattr.user.fev"] != "value") {
		t.Errorf("plain: %+v", h)
	}
	if h := got["./dir/"]; h == nil || h.Typeflag != tar.TypeDir {
		t.Errorf("dir: %+v", h)
	}
	a, b := got["./dir/a"], got["./b"]
	if a == nil || b == nil || (a.Typeflag == tar.TypeLink) == (b.Typeflag == tar.TypeLink) {
		t.Errorf("hard links: %+v %+v", a, b)
	}
	if h := got["./link"]; h == nil || h.Linkname != "plain" {
		t.Errorf("link: %+v", h)
	}
	if h := got["./fifo"]; h == nil || h.Typeflag != tar.TypeFifo {
		t.Errorf("fifo: %+v", h)
	}
	if h := got["./sparse"]; h == nil || h.Size != 64<<20 || !sparsetar.IsSparse(h) {
		t.Errorf("sparse: %+v", h)
	}
	if _, ok := got["./sock"]; ok {
		t.Error("the socket is in the archive")
	}
	if want := fmt.Sprintf("fev-migrate-reader: end %d %d\n", len(order), size); !strings.HasSuffix(warn.String(), want) {
		t.Errorf("the end: %q, want %q", warn.String(), want)
	}

	var s1, s2 bytes.Buffer
	if err := sum(d, &s1); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s1.String(), `"sparse" f 0644`) || !strings.Contains(s1.String(), "holes=") {
		t.Errorf("sum: %s", s1.String())
	}
	os.Chmod(filepath.Join(d, "dir", "a"), 0o600)
	sum(d, &s2)
	if s1.String() == s2.String() {
		t.Error("sum did not change with a mode")
	}
}
