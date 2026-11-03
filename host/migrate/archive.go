package migrate

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"

	"github.com/klauspost/compress/zstd"
)

const (
	ShapeFev           = "fev"
	ShapeMachineRecord = "machine-record"
	ShapeVolumeRoot    = "volume-root"
)

type Archive struct {
	Shape       string
	Meta        map[string]any
	Name        string
	MetaEntry   string
	Tar         io.Reader
	Compression string

	closers []func()
}

func (a *Archive) Close() {
	for _, c := range a.closers {
		c()
	}
}

const (
	zstdMagic      = 0xFD2FB528
	skippableFirst = 0x184D2A50
	skippableLast  = 0x184D2A5F
	maxMeta        = 1 << 20
)

var metaEntry = regexp.MustCompile(`^_[A-Za-z0-9][A-Za-z0-9_-]*/v[0-9]+/config\.json$`)

func OpenArchive(r io.Reader) (*Archive, error) {
	br := bufio.NewReaderSize(r, 1<<16)
	a := &Archive{}
	head, err := br.Peek(8)
	if err != nil && len(head) < 4 {
		return nil, errors.New("this is not an archive: it is too short")
	}
	if m := binary.LittleEndian.Uint32(head); m >= skippableFirst && m <= skippableLast {
		size := binary.LittleEndian.Uint32(head[4:8])
		if size > maxMeta {
			return nil, fmt.Errorf("its first frame is %d bytes of metadata, more than %d", size, maxMeta)
		}
		br.Discard(8)
		payload := make([]byte, size)
		if _, err := io.ReadFull(br, payload); err != nil {
			return nil, fmt.Errorf("its metadata frame: %w", err)
		}
		if i := bytes.IndexByte(payload, '{'); i >= 0 {
			if err := json.Unmarshal(payload[i:], &a.Meta); err != nil {
				return nil, fmt.Errorf("its metadata: %w", err)
			}
			a.Name, _ = a.Meta["name"].(string)
		}
		head, _ = br.Peek(4)
	}
	var body io.Reader = br
	switch {
	case len(head) >= 4 && binary.LittleEndian.Uint32(head) == zstdMagic:
		zr, err := zstd.NewReader(br)
		if err != nil {
			return nil, err
		}
		a.closers = append(a.closers, zr.Close)
		body, a.Compression = zr, "zstd"
	case len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b:
		gz, err := gzip.NewReader(br)
		if err != nil {
			return nil, err
		}
		a.closers = append(a.closers, func() { gz.Close() })
		body, a.Compression = gz, "gzip"
	}
	var seen bytes.Buffer
	tr := tar.NewReader(io.TeeReader(io.LimitReader(body, 4*maxMeta), &seen))
	a.Shape = ShapeVolumeRoot
	for i := 0; ; i++ {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			a.Close()
			return nil, fmt.Errorf("this is not a tar archive: %v", err)
		}
		n := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
		switch {
		case n == "":
			continue
		case n == "_fev" || strings.HasPrefix(n, "_fev/"):
			a.Shape = ShapeFev
		case metaEntry.MatchString(n):
			a.Shape, a.MetaEntry = ShapeMachineRecord, n
		case strings.HasPrefix(n, "_") && h.Typeflag == tar.TypeDir && i < 8:
			continue
		}
		break
	}
	a.Tar = io.MultiReader(bytes.NewReader(seen.Bytes()), body)
	return a, nil
}
