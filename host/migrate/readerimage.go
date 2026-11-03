package migrate

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"time"
)

func readerTar(bin []byte) io.Reader {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	tw.WriteHeader(&tar.Header{Name: "fev-migrate-reader", Mode: 0o755, Size: int64(len(bin)), Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0)})
	tw.Write(bin)
	tw.Close()
	return &b
}

func readerImageTar(arch string, bin []byte, tag string, labels map[string]string) io.Reader {
	layer, _ := io.ReadAll(readerTar(bin))
	diff := sha256.Sum256(layer)
	config, _ := json.Marshal(map[string]any{
		"architecture": arch, "os": "linux",
		"config":  map[string]any{"Entrypoint": []string{"/fev-migrate-reader"}, "Labels": labels},
		"rootfs":  map[string]any{"type": "layers", "diff_ids": []string{"sha256:" + hex.EncodeToString(diff[:])}},
		"created": "1970-01-01T00:00:00Z",
	})
	csum := sha256.Sum256(config)
	cname := hex.EncodeToString(csum[:]) + ".json"
	manifest, _ := json.Marshal([]map[string]any{{"Config": cname, "RepoTags": []string{tag}, "Layers": []string{"layer.tar"}}})
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, f := range []struct {
		name string
		data []byte
	}{{"layer.tar", layer}, {cname, config}, {"manifest.json", manifest}} {
		tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.data)), Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0)})
		tw.Write(f.data)
	}
	tw.Close()
	return &b
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func isDirStat(h string) bool {
	b, err := base64.StdEncoding.DecodeString(h)
	if err != nil {
		return false
	}
	var st struct{ Mode uint32 }
	if json.Unmarshal(b, &st) != nil {
		return false
	}
	return os.FileMode(st.Mode).IsDir()
}
