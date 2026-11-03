package sparsetar

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

type Writer struct {
	*tar.Writer
	raw io.Writer
}

func NewWriter(w io.Writer) *Writer {
	return &Writer{Writer: tar.NewWriter(w), raw: w}
}

func Fragments(f *os.File, size int64) ([][2]int64, bool, error) {
	var frags [][2]int64
	var off int64
	for off < size {
		d, err := unix.Seek(int(f.Fd()), off, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) || (err == nil && d >= size) {
			break
		}
		if err != nil {
			return nil, false, err
		}
		e, err := unix.Seek(int(f.Fd()), d, unix.SEEK_HOLE)
		if err != nil {
			return nil, false, err
		}
		if e > size {
			e = size
		}
		frags = append(frags, [2]int64{d, e - d})
		off = e
	}
	if len(frags) == 1 && frags[0] == [2]int64{0, size} {
		return frags, false, nil
	}
	if len(frags) == 0 || frags[len(frags)-1][0]+frags[len(frags)-1][1] < size {
		frags = append(frags, [2]int64{size, 0})
	}
	return frags, true, nil
}

func (w *Writer) WriteFile(h *tar.Header, f *os.File) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	if h.Size > 0 && st.Blocks*512 < h.Size {
		frags, holes, err := Fragments(f, h.Size)
		if err != nil {
			return err
		}
		if holes {
			return w.writeSparse(h, f, frags)
		}
	}
	if err := w.WriteHeader(h); err != nil {
		return err
	}
	if h.Size == 0 {
		return nil
	}
	n, err := io.Copy(w, io.NewSectionReader(f, 0, h.Size))
	if err == nil && n != h.Size {
		err = fmt.Errorf("read %d bytes of %d", n, h.Size)
	}
	return err
}

func (w *Writer) writeSparse(h *tar.Header, f *os.File, frags [][2]int64) error {
	var m bytes.Buffer
	fmt.Fprintf(&m, "%d\n", len(frags))
	for _, fr := range frags {
		fmt.Fprintf(&m, "%d\n%d\n", fr[0], fr[1])
	}
	for m.Len()%blockSize != 0 {
		m.WriteByte(0)
	}
	var data int64
	for _, fr := range frags {
		data += fr[1]
	}
	if err := w.Flush(); err != nil {
		return err
	}
	recs := map[string]string{}
	for k, v := range h.PAXRecords {
		recs[k] = v
	}
	for k, v := range h.Xattrs {
		recs["SCHILY.xattr."+k] = v
	}
	stored := int64(m.Len()) + data
	recs["GNU.sparse.major"] = "1"
	recs["GNU.sparse.minor"] = "0"
	recs["GNU.sparse.name"] = h.Name
	recs["GNU.sparse.realsize"] = strconv.FormatInt(h.Size, 10)
	recs["mtime"] = paxTime(h.ModTime.Unix(), h.ModTime.Nanosecond())
	if !h.AccessTime.IsZero() {
		recs["atime"] = paxTime(h.AccessTime.Unix(), h.AccessTime.Nanosecond())
	}
	if !h.ChangeTime.IsZero() {
		recs["ctime"] = paxTime(h.ChangeTime.Unix(), h.ChangeTime.Nanosecond())
	}
	recs["uid"] = strconv.Itoa(h.Uid)
	recs["gid"] = strconv.Itoa(h.Gid)
	if stored > maxOctal11 {
		recs["size"] = strconv.FormatInt(stored, 10)
	}
	keys := make([]string, 0, len(recs))
	for k := range recs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var x bytes.Buffer
	for _, k := range keys {
		x.WriteString(paxRecord(k, recs[k]))
	}
	short := "./GNUSparseFile.0/" + baseName(h.Name)
	if len(short) > 99 {
		short = short[:99]
	}
	if err := w.block(ustar(short, tar.TypeXHeader, 0o644, int64(x.Len()), h)); err != nil {
		return err
	}
	if err := w.padded(x.Bytes()); err != nil {
		return err
	}
	if err := w.block(ustar(short, tar.TypeReg, h.Mode, stored, h)); err != nil {
		return err
	}
	if _, err := w.raw.Write(m.Bytes()); err != nil {
		return err
	}
	for _, fr := range frags {
		if fr[1] == 0 {
			continue
		}
		n, err := io.Copy(w.raw, io.NewSectionReader(f, fr[0], fr[1]))
		if err == nil && n != fr[1] {
			err = fmt.Errorf("read %d bytes of %d at %d", n, fr[1], fr[0])
		}
		if err != nil {
			return err
		}
	}
	if pad := data % blockSize; pad != 0 {
		_, err := w.raw.Write(make([]byte, blockSize-pad))
		return err
	}
	return nil
}

const (
	blockSize  = 512
	maxOctal11 = 1<<33 - 1
)

func baseName(name string) string {
	name = strings.TrimSuffix(name, "/")
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		return name[i+1:]
	}
	return name
}

func paxTime(sec int64, nsec int) string {
	if nsec == 0 {
		return strconv.FormatInt(sec, 10)
	}
	if sec < 0 && nsec > 0 {
		return fmt.Sprintf("-%d.%09d", -(sec + 1), 1e9-nsec)
	}
	return fmt.Sprintf("%d.%09d", sec, nsec)
}

func paxRecord(k, v string) string {
	s := " " + k + "=" + v + "\n"
	n := len(s) + 1
	for len(strconv.Itoa(n))+len(s) != n {
		n = len(strconv.Itoa(n)) + len(s)
	}
	return strconv.Itoa(n) + s
}

func ustar(name string, typ byte, mode, size int64, h *tar.Header) []byte {
	b := make([]byte, blockSize)
	copy(b[0:100], name)
	oct := func(f []byte, v int64) {
		s := strconv.FormatInt(v, 8)
		if len(s) > len(f)-1 {
			s = strings.Repeat("7", len(f)-1)
		}
		copy(f, strings.Repeat("0", len(f)-1-len(s))+s)
	}
	oct(b[100:108], mode&0o7777)
	oct(b[108:116], int64(min(max(h.Uid, 0), 0o7777777)))
	oct(b[116:124], int64(min(max(h.Gid, 0), 0o7777777)))
	oct(b[124:136], min(size, maxOctal11))
	oct(b[136:148], min(max(h.ModTime.Unix(), 0), maxOctal11))
	b[156] = typ
	copy(b[257:263], "ustar\x00")
	copy(b[263:265], "00")
	copy(b[148:156], "        ")
	var s int64
	for _, c := range b {
		s += int64(c)
	}
	copy(b[148:156], fmt.Sprintf("%06o\x00 ", s))
	return b
}

func (w *Writer) block(b []byte) error {
	_, err := w.raw.Write(b)
	return err
}

func (w *Writer) padded(b []byte) error {
	if _, err := w.raw.Write(b); err != nil {
		return err
	}
	if pad := len(b) % blockSize; pad != 0 {
		_, err := w.raw.Write(make([]byte, blockSize-pad))
		return err
	}
	return nil
}

func IsSparse(h *tar.Header) bool {
	if h.Typeflag == tar.TypeGNUSparse {
		return true
	}
	for _, k := range []string{"GNU.sparse.major", "GNU.sparse.map", "GNU.sparse.numblocks", "GNU.sparse.offset"} {
		if _, ok := h.PAXRecords[k]; ok {
			return true
		}
	}
	return false
}

const HoleBlock = 4096

func CopyHoles(f *os.File, r io.Reader, size int64) (int64, error) {
	buf := make([]byte, 1<<20)
	zero := make([]byte, HoleBlock)
	var off int64
	for off < size {
		n := int64(len(buf))
		if size-off < n {
			n = size - off
		}
		if _, err := io.ReadFull(r, buf[:n]); err != nil {
			return off, err
		}
		chunk := buf[:n]
		for i := int64(0); i < n; {
			end := min(i+HoleBlock, n)
			if bytes.Equal(chunk[i:end], zero[:end-i]) {
				i = end
				continue
			}
			j := end
			for j < n {
				e := min(j+HoleBlock, n)
				if bytes.Equal(chunk[j:e], zero[:e-j]) {
					break
				}
				j = e
			}
			if _, err := f.WriteAt(chunk[i:j], off+i); err != nil {
				return off + i, err
			}
			i = j
		}
		off += n
	}
	return off, f.Truncate(size)
}
