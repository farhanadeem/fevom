package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

const MarkLabel = "dev.fevom.migrated-from"

const (
	ReaderLabel = "dev.fevom.migrate"
	HomeLabel   = "dev.fevom.migrate.home"
)

func HomeID(home string) string {
	s := sha256.Sum256([]byte(filepath.Clean(home)))
	return hex.EncodeToString(s[:8])
}

const fillingSuffix = ".fev-migrating"

type Record struct {
	Version      int               `json:"version"`
	Engine       string            `json:"engine"`
	Socket       string            `json:"socket"`
	Name         string            `json:"name,omitempty"`
	Started      string            `json:"started,omitempty"`
	Images       map[string]string `json:"images,omitempty"`
	Readers      []string          `json:"readers,omitempty"`
	ReaderImages []string          `json:"reader_images,omitempty"`
	Paused       []string          `json:"paused,omitempty"`
	Filling      []string          `json:"filling,omitempty"`
	Updated      string            `json:"updated,omitempty"`

	path string
	mu   sync.Mutex
}

const recordVersion = 1

var engineIDName = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func RecordPath(dir, id string) string {
	return filepath.Join(dir, engineIDName.ReplaceAllString(id, "_")+".json")
}

func LoadRecord(dir, id string) (*Record, error) {
	p := RecordPath(dir, id)
	r := &Record{Version: recordVersion, Engine: id, path: p}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, r); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	if r.Version != recordVersion {
		return nil, fmt.Errorf("%s: version %d; this fev reads %d", p, r.Version, recordVersion)
	}
	r.path = p
	return r, nil
}

func Records(dir string) ([]*Record, error) {
	ms, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	var out []*Record
	for _, m := range ms {
		b, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		r := &Record{}
		if json.Unmarshal(b, r) != nil || r.Version != recordVersion {
			continue
		}
		r.path = m
		out = append(out, r)
	}
	return out, nil
}

func (r *Record) save() error {
	r.Updated = time.Now().UTC().Format(time.RFC3339)
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0o700); err != nil {
		return err
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.path)
}

func (r *Record) Save() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.save()
}

func (r *Record) edit(change func()) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	change()
	return r.save()
}

func add(list []string, s string) []string {
	for _, x := range list {
		if x == s {
			return list
		}
	}
	return append(list, s)
}

func drop(list []string, s string) []string {
	out := list[:0]
	for _, x := range list {
		if x != s {
			out = append(out, x)
		}
	}
	return out
}

func (r *Record) Pending() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.Readers)+len(r.ReaderImages)+len(r.Paused)+len(r.Filling) > 0
}

func SocketStamp(host string) string {
	p, ok := strings.CutPrefix(host, "unix://")
	if !ok {
		return ""
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
}

func (r *Record) StartedByFev(host string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Started != "" && r.Started == SocketStamp(host)
}

func (r *Record) PutBack(ctx context.Context, src, dst *Engine, home string) ([]string, error) {
	r.mu.Lock()
	readers := append([]string(nil), r.Readers...)
	images := append([]string(nil), r.ReaderImages...)
	paused := append([]string(nil), r.Paused...)
	filling := append([]string(nil), r.Filling...)
	r.mu.Unlock()
	var done []string
	var errs []error
	if src != nil {
		f, _ := json.Marshal(map[string][]string{"label": {ReaderLabel + "=reader", HomeLabel + "=" + home}})
		var labelled []struct {
			ID string `json:"Id"`
		}
		if err := src.GetJSON(ctx, "/containers/json", url.Values{"all": {"1"}, "filters": {string(f)}}, &labelled); err == nil {
			for _, c := range labelled {
				readers = add(readers, c.ID)
			}
		}
		var limages []struct {
			ID string `json:"Id"`
		}
		if err := src.GetJSON(ctx, "/images/json", url.Values{"filters": {string(f)}}, &limages); err == nil {
			for _, im := range limages {
				images = add(images, im.ID)
			}
		}
		for _, id := range readers {
			err := src.Delete(ctx, "/containers/"+url.PathEscape(id), url.Values{"force": {"1"}, "v": {"0"}})
			switch {
			case err == nil:
				done = append(done, "removed the reader container "+short(id)+" on the source")
			case IsNotFound(err):
			default:
				errs = append(errs, fmt.Errorf("the reader container %s on the source: %w", short(id), err))
				continue
			}
			r.edit(func() { r.Readers = drop(r.Readers, id) })
		}
		for _, ref := range images {
			err := src.Delete(ctx, "/images/"+url.PathEscape(ref), url.Values{"force": {"1"}})
			switch {
			case err == nil:
				done = append(done, "removed the reader's image "+short(ref)+" on the source")
			case IsNotFound(err):
			default:
				errs = append(errs, fmt.Errorf("the reader's image %s on the source: %w", short(ref), err))
				continue
			}
			r.edit(func() { r.ReaderImages = drop(r.ReaderImages, ref) })
		}
		for _, id := range paused {
			err := src.PostJSON(ctx, "/containers/"+url.PathEscape(id)+"/unpause", nil, nil, nil)
			switch {
			case err == nil:
				done = append(done, "unpaused "+short(id)+" on the source")
			case IsNotFound(err) || IsConflict(err):
			default:
				errs = append(errs, fmt.Errorf("unpause %s on the source: %w", short(id), err))
				continue
			}
			r.edit(func() { r.Paused = drop(r.Paused, id) })
		}
	}
	if dst != nil {
		for _, name := range filling {
			err := dst.Delete(ctx, "/containers/"+url.PathEscape(name), url.Values{"force": {"1"}, "v": {"1"}})
			switch {
			case err == nil:
				done = append(done, "removed "+name+", a container a cut migration left half made")
			case IsNotFound(err):
			default:
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
				continue
			}
			r.edit(func() { r.Filling = drop(r.Filling, name) })
		}
	}
	return done, errors.Join(errs...)
}

func short(id string) string {
	if len(id) > 12 && !strings.ContainsAny(id, "-_.") {
		return id[:12]
	}
	return id
}
