package sparsetar

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func sparseFile(t *testing.T, dir, name string, size int64, at ...int64) string {
	t.Helper()
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	blk := bytes.Repeat([]byte("s"), HoleBlock)
	for _, off := range at {
		if _, err := f.WriteAt(blk, off); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	return p
}

func sum(t *testing.T, p string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

func blocks(t *testing.T, p string) int64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Stat(p, &st); err != nil {
		t.Fatal(err)
	}
	return st.Blocks * 512
}

func TestAFilesHolesGoThroughTheTarAndComeBack(t *testing.T) {
	dir := t.TempDir()
	const size = 64 << 20
	cases := map[string]string{
		"data-at-ends": sparseFile(t, dir, "a", size, 0, 32<<20, size-HoleBlock),
		"ends-in-hole": sparseFile(t, dir, "b", size, 1<<20),
		"all-hole":     sparseFile(t, dir, "c", 16<<20),
	}
	if blocks(t, cases["all-hole"]) != 0 {
		t.Skip("this file system keeps no holes")
	}
	dense := filepath.Join(dir, "dense")
	os.WriteFile(dense, bytes.Repeat([]byte("d"), 10000), 0o644)

	var archive bytes.Buffer
	w := NewWriter(&archive)
	mtime := time.Unix(1234567890, 123456789)
	write := func(name, p string) {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		st, _ := f.Stat()
		h := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o640, Size: st.Size(), Uid: 2147483647, Gid: 5678,
			ModTime: mtime, Format: tar.FormatPAX, PAXRecords: map[string]string{"SCHILY.xattr.user.fev": "v"}}
		if err := w.WriteFile(h, f); err != nil {
			t.Fatal(err)
		}
	}
	w.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755, Format: tar.FormatPAX})
	for _, k := range []string{"data-at-ends", "ends-in-hole", "all-hole"} {
		write("./"+k, cases[k])
	}
	write("./dense", dense)
	w.WriteHeader(&tar.Header{Name: "./last", Typeflag: tar.TypeSymlink, Linkname: "dense", Format: tar.FormatPAX})
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	var onDisk int64
	for _, p := range cases {
		onDisk += blocks(t, p)
	}
	if int64(archive.Len()) > onDisk+64<<10 {
		t.Errorf("the archive is %d bytes, the files' data %d: the holes were written", archive.Len(), onDisk)
	}

	out := t.TempDir()
	tr := tar.NewReader(&archive)
	seen := map[string]bool{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(h.Name)
		seen[name] = true
		if h.Typeflag != tar.TypeReg {
			continue
		}
		if h.Uid != 2147483647 || h.Gid != 5678 || !h.ModTime.Equal(mtime) || h.PAXRecords["SCHILY.xattr.user.fev"] != "v" || h.Mode != 0o640 {
			t.Errorf("%s: %+v", name, h)
		}
		if IsSparse(h) != (name != "dense") {
			t.Errorf("%s: sparse %v", name, IsSparse(h))
		}
		f, err := os.Create(filepath.Join(out, name))
		if err != nil {
			t.Fatal(err)
		}
		if IsSparse(h) {
			_, err = CopyHoles(f, tr, h.Size)
		} else {
			_, err = io.Copy(f, tr)
		}
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"data-at-ends", "ends-in-hole", "all-hole", "dense", "last"} {
		if !seen[k] {
			t.Errorf("%s: not in the archive", k)
		}
	}
	for k, p := range cases {
		got := filepath.Join(out, k)
		if sum(t, got) != sum(t, p) {
			t.Errorf("%s: its data differs", k)
		}
		if b, want := blocks(t, got), blocks(t, p); b > want+1<<20 {
			t.Errorf("%s: %d bytes on disk, the original %d", k, b, want)
		}
	}
	if sum(t, filepath.Join(out, "dense")) != sum(t, dense) {
		t.Error("dense: its data differs")
	}
}

func TestALargeSparseEntrysSizeIsARecord(t *testing.T) {
	h := &tar.Header{Name: "./big", Size: 1 << 40, ModTime: time.Unix(0, 0)}
	b := ustar("x", tar.TypeReg, 0o644, 1<<34, h)
	if !bytes.Equal(b[124:135], []byte("77777777777")) {
		t.Errorf("size field %q", b[124:136])
	}
	if got := paxRecord("size", "17179869184"); got != "20 size=17179869184\n" {
		t.Errorf("record %q", got)
	}
	if paxTime(-2, 500000000) != "-1.500000000" || paxTime(5, 0) != "5" {
		t.Error(paxTime(-2, 500000000), paxTime(5, 0))
	}
}
