package fakeengine

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
)

type File struct {
	Data     string `json:"data,omitempty"`
	Dir      bool   `json:"dir,omitempty"`
	Link     string `json:"link,omitempty"`
	Mode     int64  `json:"mode,omitempty"`
	UID, GID int
	Xattrs   map[string]string `json:"xattrs,omitempty"`
}

type Volume struct {
	Name    string
	Driver  string
	Labels  map[string]string
	Options map[string]string
	Files   map[string]File
}

type Image struct {
	ID          string
	Tags        []string
	Digests     []string
	Size        int64
	Volumes     []string
	Labels      map[string]string
	OS          string
	Created     int64
	LoadedAsNew bool
	Files       map[string]File
}

type Container struct {
	Inspect map[string]any
	Changes map[string]int
	Files   map[string]File
	Removed map[string]bool

	reader chan struct{}
	exit   int
}

type Engine struct {
	ID, Name, Arch, OS string
	DefaultRuntime     string

	mu              sync.Mutex
	images          map[string]*Image
	volumes         map[string]*Volume
	networks        map[string]map[string]any
	containers      map[string]*Container
	Calls           []string
	FailReaderStart bool
	FailLoad        int
	StallReads      chan struct{}
	CutReads        bool
	RefuseCaps      bool
	Injects         map[string]File
	Bundle          string
	InjectRoot      string
	stalled         chan struct{}
	srv             *http.Server
	l               net.Listener
	n               int
}

func New(id, name, arch string) *Engine {
	return &Engine{ID: id, Name: name, Arch: arch, OS: "Fake Linux", DefaultRuntime: "runc",
		images: map[string]*Image{}, volumes: map[string]*Volume{}, networks: map[string]map[string]any{},
		containers: map[string]*Container{}}
}

func (e *Engine) Serve(path string) error {
	os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	e.l = l
	e.srv = &http.Server{Handler: http.HandlerFunc(e.serve)}
	go e.srv.Serve(l)
	return nil
}

func (e *Engine) Close() {
	if e.srv != nil {
		e.srv.Close()
	}
}

func (e *Engine) nextID() string {
	e.n++
	s := sha256.Sum256([]byte(fmt.Sprintf("%s-%d-%d", e.ID, e.n, time.Now().UnixNano())))
	return hex.EncodeToString(s[:])
}

func (e *Engine) AddImage(im Image) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if im.OS == "" {
		im.OS = "linux"
	}
	e.images[im.ID] = &im
}

func (e *Engine) AddVolume(v Volume) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if v.Driver == "" {
		v.Driver = "local"
	}
	if v.Files == nil {
		v.Files = map[string]File{}
	}
	e.volumes[v.Name] = &v
}

func (e *Engine) AddNetwork(n map[string]any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if n["Id"] == nil {
		n["Id"] = e.nextID()
	}
	e.networks[n["Id"].(string)] = n
}

func (e *Engine) AddContainer(c Container) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c.init()
	e.containers[c.Inspect["Id"].(string)] = &c
}

func (e *Engine) Volume(name string) (Volume, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	v, ok := e.volumes[name]
	if !ok {
		return Volume{}, false
	}
	c := *v
	c.Files = map[string]File{}
	for k, f := range v.Files {
		c.Files[k] = f
	}
	return c, true
}

func (e *Engine) PutVolume(v Volume, replace bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	have, ok := e.volumes[v.Name]
	if ok && !replace {
		return fmt.Errorf("the Docker engine has a volume named %s", v.Name)
	}
	if !ok && replace {
		return fmt.Errorf("no such volume: %s", v.Name)
	}
	if ok {
		v.Labels, v.Options, v.Driver = have.Labels, have.Options, have.Driver
	}
	if v.Driver == "" {
		v.Driver = "local"
	}
	e.volumes[v.Name] = &v
	return nil
}

func (e *Engine) Container(ref string) (*Container, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.findContainer(ref)
	return c, c != nil
}

func (e *Engine) RemoveFiles(ref string, paths []string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.findContainer(ref)
	if c == nil {
		return fmt.Errorf("no such container %s", ref)
	}
	for _, p := range paths {
		delete(c.Files, strings.TrimPrefix(p, "/"))
		if c.Removed == nil {
			c.Removed = map[string]bool{}
		}
		c.Removed[p] = true
	}
	return nil
}

func (e *Engine) Names(kind string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	switch kind {
	case "containers":
		for _, c := range e.containers {
			out = append(out, strings.TrimPrefix(c.Inspect["Name"].(string), "/"))
		}
	case "images":
		for _, im := range e.images {
			if len(im.Tags) == 0 {
				out = append(out, im.ID)
			}
			out = append(out, im.Tags...)
		}
	case "volumes":
		for n := range e.volumes {
			out = append(out, n)
		}
	case "networks":
		for _, n := range e.networks {
			out = append(out, n["Name"].(string))
		}
	}
	sort.Strings(out)
	return out
}

func (e *Engine) Stalled() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stalled == nil {
		e.stalled = make(chan struct{})
	}
	return e.stalled
}

func (e *Engine) findContainer(ref string) *Container {
	if c, ok := e.containers[ref]; ok {
		return c
	}
	for id, c := range e.containers {
		if strings.TrimPrefix(c.Inspect["Name"].(string), "/") == ref || (len(ref) >= 12 && strings.HasPrefix(id, ref)) {
			return c
		}
	}
	return nil
}

func (e *Engine) findImage(ref string) *Image {
	ref = strings.TrimPrefix(ref, "sha256:")
	for _, im := range e.images {
		if strings.TrimPrefix(im.ID, "sha256:") == ref {
			return im
		}
		for _, t := range im.Tags {
			if t == ref || (!strings.Contains(ref, ":") && t == ref+":latest") {
				return im
			}
		}
	}
	return nil
}

func (e *Engine) findNetwork(ref string) map[string]any {
	if n, ok := e.networks[ref]; ok {
		return n
	}
	for _, n := range e.networks {
		if n["Name"] == ref {
			return n
		}
	}
	return nil
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		json.NewEncoder(w).Encode(v)
	}
}

func refuse(w http.ResponseWriter, status int, f string, a ...any) {
	reply(w, status, map[string]string{"message": fmt.Sprintf(f, a...)})
}

func (e *Engine) serve(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if strings.HasPrefix(p, "/v1.") {
		p = p[strings.Index(p[1:], "/")+1:]
	}
	e.mu.Lock()
	e.Calls = append(e.Calls, r.Method+" "+p)
	e.mu.Unlock()
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/version":
		reply(w, 200, map[string]any{"ApiVersion": "1.50", "Version": "29.0.0"})
	case p == "/_ping":
		io.WriteString(w, "OK")
	case p == "/info":
		e.mu.Lock()
		info := map[string]any{"ID": e.ID, "Name": e.Name, "Architecture": e.Arch, "OperatingSystem": e.OS,
			"ServerVersion": "29.0.0", "DefaultRuntime": e.DefaultRuntime, "Containers": len(e.containers), "Images": len(e.images),
			"RegistryConfig": map[string]any{"IndexConfigs": map[string]any{}}}
		e.mu.Unlock()
		reply(w, 200, info)
	case parts[0] == "images":
		e.imagesCall(w, r, parts)
	case parts[0] == "volumes":
		e.volumesCall(w, r, parts)
	case parts[0] == "networks":
		e.networksCall(w, r, parts)
	case parts[0] == "containers":
		e.containersCall(w, r, parts)
	default:
		refuse(w, 404, "page not found")
	}
}

func (e *Engine) imagesCall(w http.ResponseWriter, r *http.Request, parts []string) {
	switch {
	case len(parts) == 2 && parts[1] == "json":
		e.mu.Lock()
		var out []map[string]any
		var f map[string][]string
		json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f)
	images:
		for _, im := range e.images {
			for _, l := range f["label"] {
				k, v, _ := strings.Cut(l, "=")
				if im.Labels[k] != v {
					continue images
				}
			}
			tags := im.Tags
			if len(tags) == 0 {
				tags = []string{}
			}
			out = append(out, map[string]any{"Id": im.ID, "RepoTags": tags, "RepoDigests": im.Digests, "Size": im.Size, "Labels": im.Labels})
		}
		e.mu.Unlock()
		sort.Slice(out, func(i, j int) bool { return out[i]["Id"].(string) < out[j]["Id"].(string) })
		reply(w, 200, out)
	case len(parts) == 2 && parts[1] == "get":
		e.save(w, r)
	case len(parts) == 2 && parts[1] == "load":
		e.load(w, r)
	case len(parts) >= 3 && parts[len(parts)-1] == "json":
		ref := strings.Join(parts[1:len(parts)-1], "/")
		e.mu.Lock()
		im := e.findImage(ref)
		var v any
		if im != nil {
			vols := map[string]any{}
			for _, x := range im.Volumes {
				vols[x] = map[string]any{}
			}
			v = map[string]any{"Id": im.ID, "RepoTags": im.Tags, "RepoDigests": im.Digests, "Os": im.OS, "Config": map[string]any{"Volumes": vols}}
		}
		e.mu.Unlock()
		if v == nil {
			refuse(w, 404, "No such image: %s", ref)
			return
		}
		reply(w, 200, v)
	case len(parts) >= 3 && parts[len(parts)-1] == "tag" && r.Method == http.MethodPost:
		ref := strings.Join(parts[1:len(parts)-1], "/")
		e.mu.Lock()
		defer e.mu.Unlock()
		im := e.findImage(ref)
		if im == nil {
			refuse(w, 404, "No such image: %s", ref)
			return
		}
		tag := r.URL.Query().Get("repo") + ":" + r.URL.Query().Get("tag")
		e.untagLocked(tag)
		im.Tags = append(im.Tags, tag)
		w.WriteHeader(201)
	case r.Method == http.MethodDelete:
		ref := strings.Join(parts[1:], "/")
		e.mu.Lock()
		defer e.mu.Unlock()
		im := e.findImage(ref)
		if im == nil {
			refuse(w, 404, "No such image: %s", ref)
			return
		}
		delete(e.images, im.ID)
		reply(w, 200, []any{})
	default:
		refuse(w, 404, "page not found")
	}
}

func (e *Engine) untagLocked(tag string) {
	for _, im := range e.images {
		for i, t := range im.Tags {
			if t == tag {
				im.Tags = append(im.Tags[:i:i], im.Tags[i+1:]...)
				break
			}
		}
	}
}

func (e *Engine) save(w http.ResponseWriter, r *http.Request) {
	names := r.URL.Query()["names"]
	type entry struct {
		ID       string
		RepoTags []string
		Image    Image
	}
	var man []entry
	e.mu.Lock()
	byID := map[string]int{}
	for _, n := range names {
		im := e.findImage(n)
		if im == nil {
			e.mu.Unlock()
			refuse(w, 404, "No such image: %s", n)
			return
		}
		i, ok := byID[im.ID]
		if !ok {
			i = len(man)
			byID[im.ID] = i
			man = append(man, entry{ID: im.ID, Image: *im})
		}
		if !strings.HasPrefix(n, "sha256:") && n != im.ID {
			man[i].RepoTags = append(man[i].RepoTags, n)
		}
	}
	e.mu.Unlock()
	tw := tar.NewWriter(w)
	b, _ := json.Marshal(man)
	tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o644, Size: int64(len(b))})
	tw.Write(b)
	for _, m := range man {
		blob := bytes.Repeat([]byte("x"), int(min(m.Image.Size, 1<<20)))
		tw.WriteHeader(&tar.Header{Name: "blobs/" + strings.TrimPrefix(m.ID, "sha256:"), Mode: 0o644, Size: int64(len(blob))})
		tw.Write(blob)
	}
	tw.Close()
}

func (e *Engine) load(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	fail := e.FailLoad > 0
	if fail {
		e.FailLoad--
	}
	e.mu.Unlock()
	tr := tar.NewReader(r.Body)
	var man []struct {
		ID       string
		RepoTags []string
		Image    Image
		Config   string
	}
	blobs := map[string][]byte{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			refuse(w, 400, "load: %v", err)
			return
		}
		if h.Name == "manifest.json" {
			json.NewDecoder(tr).Decode(&man)
		} else if strings.HasSuffix(h.Name, ".json") {
			blobs[h.Name], _ = io.ReadAll(tr)
		}
	}
	for i := range man {
		if c := man[i].Config; c != "" {
			var cfg struct {
				Config struct{ Labels map[string]string }
			}
			json.Unmarshal(blobs[c], &cfg)
			man[i].ID = "sha256:" + strings.TrimSuffix(c, ".json")
			man[i].Image = Image{Labels: cfg.Config.Labels, OS: "linux"}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if fail {
		json.NewEncoder(w).Encode(map[string]any{"errorDetail": map[string]string{"message": "unexpected EOF"}, "error": "unexpected EOF"})
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, m := range man {
		im := m.Image
		id := m.ID
		if im.LoadedAsNew {
			s := sha256.Sum256([]byte("loaded-" + id))
			id = "sha256:" + hex.EncodeToString(s[:])
		}
		have := e.images[id]
		if have == nil {
			im.ID, im.Tags, im.LoadedAsNew = id, nil, false
			have = &im
			e.images[id] = have
		}
		for _, t := range m.RepoTags {
			e.untagLocked(t)
			have.Tags = append(have.Tags, t)
			json.NewEncoder(w).Encode(map[string]string{"stream": "Loaded image: " + t + "\n"})
		}
		if len(m.RepoTags) == 0 {
			json.NewEncoder(w).Encode(map[string]string{"stream": "Loaded image ID: " + id + "\n"})
		}
	}
}

func (e *Engine) volumesCall(w http.ResponseWriter, r *http.Request, parts []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case len(parts) == 1 && r.Method == http.MethodGet:
		var out []map[string]any
		for _, v := range e.volumes {
			out = append(out, volumeJSON(v))
		}
		reply(w, 200, map[string]any{"Volumes": out})
	case len(parts) == 2 && parts[1] == "create":
		var body struct {
			Name       string
			Driver     string
			DriverOpts map[string]string
			Labels     map[string]string
		}
		json.NewDecoder(r.Body).Decode(&body)
		if _, ok := e.volumes[body.Name]; ok {
			reply(w, 201, volumeJSON(e.volumes[body.Name]))
			return
		}
		if body.Driver == "" {
			body.Driver = "local"
		}
		v := &Volume{Name: body.Name, Driver: body.Driver, Labels: body.Labels, Options: body.DriverOpts, Files: map[string]File{}}
		e.volumes[v.Name] = v
		reply(w, 201, volumeJSON(v))
	case len(parts) == 2 && r.Method == http.MethodGet:
		v, ok := e.volumes[parts[1]]
		if !ok {
			refuse(w, 404, "get %s: no such volume", parts[1])
			return
		}
		reply(w, 200, volumeJSON(v))
	case len(parts) == 2 && r.Method == http.MethodDelete:
		delete(e.volumes, parts[1])
		w.WriteHeader(204)
	default:
		refuse(w, 404, "page not found")
	}
}

func volumeJSON(v *Volume) map[string]any {
	return map[string]any{"Name": v.Name, "Driver": v.Driver, "Labels": v.Labels, "Options": v.Options,
		"Mountpoint": "/var/lib/docker/volumes/" + v.Name + "/_data", "Scope": "local"}
}

func (e *Engine) networksCall(w http.ResponseWriter, r *http.Request, parts []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case len(parts) == 1:
		var out []map[string]any
		for _, n := range e.networks {
			out = append(out, n)
		}
		reply(w, 200, out)
	case len(parts) == 2 && parts[1] == "create":
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		name, _ := body["Name"].(string)
		if e.findNetwork(name) != nil {
			refuse(w, 409, "network with name %s already exists", name)
			return
		}
		for _, cfg := range asList(asMap(body["IPAM"])["Config"]) {
			sub, _ := asMap(cfg)["Subnet"].(string)
			for _, n := range e.networks {
				for _, c := range asList(asMap(n["IPAM"])["Config"]) {
					if s, _ := asMap(c)["Subnet"].(string); s == sub && sub != "" {
						refuse(w, 403, "invalid pool request: Pool overlaps with other one on this address space")
						return
					}
				}
			}
		}
		body["Id"] = e.nextID()
		body["Scope"] = "local"
		e.networks[body["Id"].(string)] = body
		reply(w, 201, map[string]any{"Id": body["Id"]})
	case len(parts) == 2:
		n := e.findNetwork(parts[1])
		if n == nil {
			refuse(w, 404, "network %s not found", parts[1])
			return
		}
		reply(w, 200, n)
	default:
		refuse(w, 404, "page not found")
	}
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func (e *Engine) containersCall(w http.ResponseWriter, r *http.Request, parts []string) {
	if len(parts) == 2 && parts[1] == "json" {
		e.mu.Lock()
		var out []map[string]any
		var f map[string][]string
		json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f)
		for id, c := range e.containers {
			st := asMap(c.Inspect["State"])
			if r.URL.Query().Get("all") != "1" && st["Running"] != true {
				continue
			}
			labels := asMap(asMap(c.Inspect["Config"])["Labels"])
			skip := false
			for _, l := range f["label"] {
				k, v, _ := strings.Cut(l, "=")
				if labels[k] != v {
					skip = true
				}
			}
			if skip {
				continue
			}
			out = append(out, map[string]any{"Id": id, "Names": []string{c.Inspect["Name"].(string)}, "Image": asMap(c.Inspect["Config"])["Image"],
				"ImageID": c.Inspect["Image"], "State": st["Status"], "Labels": labels, "Mounts": c.Inspect["Mounts"]})
		}
		e.mu.Unlock()
		reply(w, 200, out)
		return
	}
	if len(parts) == 2 && parts[1] == "create" {
		e.create(w, r)
		return
	}
	if len(parts) < 2 {
		refuse(w, 404, "page not found")
		return
	}
	ref := parts[1]
	e.mu.Lock()
	c := e.findContainer(ref)
	e.mu.Unlock()
	if c == nil {
		refuse(w, 404, "No such container: %s", ref)
		return
	}
	id := c.Inspect["Id"].(string)
	op := ""
	if len(parts) > 2 {
		op = parts[2]
	}
	switch {
	case op == "" && r.Method == http.MethodDelete:
		e.mu.Lock()
		st := asMap(c.Inspect["State"])
		if st["Running"] == true && r.URL.Query().Get("force") != "1" {
			e.mu.Unlock()
			refuse(w, 409, "cannot remove a running container")
			return
		}
		delete(e.containers, id)
		if r.URL.Query().Get("v") == "1" {
			for _, mt := range asList(c.Inspect["Mounts"]) {
				if n, _ := asMap(mt)["Name"].(string); len(n) == 64 {
					delete(e.volumes, n)
				}
			}
		}
		e.mu.Unlock()
		w.WriteHeader(204)
	case op == "json":
		e.mu.Lock()
		b, _ := json.Marshal(c.Inspect)
		e.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
	case op == "rename":
		e.mu.Lock()
		name := r.URL.Query().Get("name")
		if o := e.findContainer(name); o != nil && o != c {
			e.mu.Unlock()
			refuse(w, 409, "Conflict. The container name \"/%s\" is already in use", name)
			return
		}
		c.Inspect["Name"] = "/" + name
		e.mu.Unlock()
		w.WriteHeader(204)
	case op == "start" || op == "stop" || op == "pause" || op == "unpause":
		e.mu.Lock()
		st := asMap(c.Inspect["State"])
		running, paused := st["Running"] == true, st["Paused"] == true
		e.mu.Unlock()
		switch {
		case op == "start" && running, op == "stop" && !running:
			w.WriteHeader(304)
			return
		case op == "pause" && (!running || paused), op == "unpause" && !paused:
			refuse(w, 409, "Container %s is not %s", id, map[string]string{"pause": "running", "unpause": "paused"}[op])
			return
		}
		e.mu.Lock()
		switch op {
		case "start":
			st["Running"], st["Status"] = true, "running"
		case "stop":
			st["Running"], st["Status"] = false, "exited"
		case "pause":
			st["Paused"], st["Status"] = true, "paused"
		case "unpause":
			st["Paused"], st["Status"] = false, "running"
		}
		reader := op == "start" && c.reader != nil
		if reader && e.FailReaderStart {
			st["Running"], st["Status"] = false, "created"
			e.mu.Unlock()
			refuse(w, 500, "OCI runtime create failed: the engine cannot run this")
			return
		}
		if op == "start" {
			e.injectLocked(c)
		}
		e.mu.Unlock()
		if reader {
			close(c.reader)
		}
		w.WriteHeader(204)
	case op == "wait":
		e.mu.Lock()
		code := c.exit
		e.mu.Unlock()
		reply(w, 200, map[string]any{"StatusCode": code})
	case op == "attach":
		e.attach(w, c)
	case op == "changes":
		e.mu.Lock()
		var out []map[string]any
		for p, k := range c.Changes {
			out = append(out, map[string]any{"Path": p, "Kind": k})
		}
		e.mu.Unlock()
		sort.Slice(out, func(i, j int) bool { return out[i]["Path"].(string) < out[j]["Path"].(string) })
		reply(w, 200, out)
	case op == "archive":
		e.archive(w, r, c)
	default:
		refuse(w, 404, "page not found")
	}
}

func (e *Engine) injectLocked(c *Container) {
	if len(e.Injects) == 0 {
		return
	}
	if c.Changes == nil {
		c.Changes = map[string]int{}
	}
	for p, f := range e.Injects {
		c.Files[p] = f
		c.Changes["/"+p] = 1
	}
	if b, ok := c.Files[e.Bundle]; ok && e.Bundle != "" && !strings.HasSuffix(b.Data, e.InjectRoot) {
		b.Data += "\n" + e.InjectRoot
		c.Files[e.Bundle] = b
		c.Changes["/"+e.Bundle] = 0
	}
}

func (c *Container) init() {
	if c.Files == nil {
		c.Files = map[string]File{}
	}
}

func (e *Engine) create(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	name := r.URL.Query().Get("name")
	e.mu.Lock()
	defer e.mu.Unlock()
	if name != "" && e.findContainer(name) != nil {
		refuse(w, 409, "Conflict. The container name \"/%s\" is already in use", name)
		return
	}
	image, _ := body["Image"].(string)
	im := e.findImage(image)
	if im == nil {
		refuse(w, 404, "No such image: %s", image)
		return
	}
	hc := asMap(body["HostConfig"])
	if caps := asList(hc["CapAdd"]); len(caps) > 0 && e.RefuseCaps {
		refuse(w, 400, "adding capabilities is not allowed here")
		return
	}
	nm, _ := hc["NetworkMode"].(string)
	if strings.HasPrefix(nm, "container:") && body["Hostname"] != nil {
		refuse(w, 400, "conflicting options: hostname and the network mode")
		return
	}
	for n := range asMap(asMap(body["NetworkingConfig"])["EndpointsConfig"]) {
		if n != "bridge" && e.findNetwork(n) == nil {
			refuse(w, 404, "network %s not found", n)
			return
		}
	}
	id := e.nextID()
	if name == "" {
		name = id[:12]
	}
	var mounts []any
	for _, b := range asList(hc["Binds"]) {
		s, _ := b.(string)
		src, dst, _ := strings.Cut(s, ":")
		dst, _, _ = strings.Cut(dst, ":")
		if strings.HasPrefix(src, "/") {
			mounts = append(mounts, map[string]any{"Type": "bind", "Source": src, "Destination": dst})
			continue
		}
		if _, ok := e.volumes[src]; !ok {
			e.volumes[src] = &Volume{Name: src, Driver: "local", Files: map[string]File{}}
		}
		mounts = append(mounts, map[string]any{"Type": "volume", "Name": src, "Destination": dst})
	}
	for _, mt := range asList(hc["Mounts"]) {
		mo := asMap(mt)
		if mo["Type"] == "volume" {
			src, _ := mo["Source"].(string)
			if _, ok := e.volumes[src]; !ok {
				e.volumes[src] = &Volume{Name: src, Driver: "local", Files: map[string]File{}}
			}
			mounts = append(mounts, map[string]any{"Type": "volume", "Name": src, "Destination": mo["Target"]})
		}
	}
	vols := map[string]bool{}
	for d := range asMap(body["Volumes"]) {
		vols[d] = true
	}
	for _, d := range im.Volumes {
		vols[d] = true
	}
	for d := range vols {
		taken := false
		for _, mt := range mounts {
			if asMap(mt)["Destination"] == d {
				taken = true
			}
		}
		if taken {
			continue
		}
		v := e.nextID()
		e.volumes[v] = &Volume{Name: v, Driver: "local", Labels: map[string]string{"com.docker.volume.anonymous": ""},
			Files: map[string]File{"from-image": {Data: "the image's"}}}
		mounts = append(mounts, map[string]any{"Type": "volume", "Name": v, "Destination": d})
	}
	nets := map[string]any{}
	for n, ep := range asMap(asMap(body["NetworkingConfig"])["EndpointsConfig"]) {
		nets[n] = ep
	}
	cfg := map[string]any{}
	for k, v := range body {
		if k != "HostConfig" && k != "NetworkingConfig" {
			cfg[k] = v
		}
	}
	c := &Container{Inspect: map[string]any{
		"Id": id, "Name": "/" + name, "Image": im.ID, "Config": cfg, "HostConfig": hc, "Mounts": mounts,
		"State":           map[string]any{"Status": "created", "Running": false, "Paused": false},
		"NetworkSettings": map[string]any{"Networks": nets},
	}}
	c.init()
	for p, f := range im.Files {
		c.Files[p] = f
	}
	if ep, _ := body["Entrypoint"].([]any); len(ep) > 0 && ep[0] == "/fev-migrate-reader" {
		c.reader = make(chan struct{})
	}
	e.containers[id] = c
	reply(w, 201, map[string]any{"Id": id, "Warnings": []string{}})
}

func (e *Engine) attach(w http.ResponseWriter, c *Container) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		refuse(w, 500, "no hijack")
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	buf.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
	buf.Flush()
	if c.reader == nil {
		return
	}
	<-c.reader
	e.mu.Lock()
	var vol *Volume
	for _, mt := range asList(asMap(c.Inspect["HostConfig"])["Mounts"]) {
		if v := e.volumes[asMap(mt)["Source"].(string)]; v != nil {
			vol = v
		}
	}
	files := map[string]File{}
	if vol != nil {
		for k, f := range vol.Files {
			files[k] = f
		}
	}
	stall, cut := e.StallReads, e.CutReads
	e.mu.Unlock()
	var tb bytes.Buffer
	writeTree(&tb, files)
	data := tb.Bytes()
	entries := len(files) + 1
	frame := func(stream byte, b []byte) error {
		var h [8]byte
		h[0] = stream
		binary.BigEndian.PutUint32(h[4:], uint32(len(b)))
		if _, err := conn.Write(h[:]); err != nil {
			return err
		}
		_, err := conn.Write(b)
		return err
	}
	if stall != nil {
		half := len(data) / 2
		frame(1, data[:half])
		e.mu.Lock()
		if e.stalled == nil {
			e.stalled = make(chan struct{})
		}
		select {
		case <-e.stalled:
		default:
			close(e.stalled)
		}
		e.mu.Unlock()
		<-stall
		data = data[half:]
	}
	if cut {
		var cb bytes.Buffer
		tw := tar.NewWriter(&cb)
		tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755})
		tw.Flush()
		frame(1, cb.Bytes())
	} else {
		frame(1, data)
	}
	if _, ok := files["sock"]; ok {
		frame(2, []byte("sock: a socket, which no archive carries\n"))
		entries--
	}
	if !cut {
		frame(2, []byte(fmt.Sprintf("fev-migrate-reader: end %d %d\n", entries, len(data))))
	}
	e.mu.Lock()
	asMap(c.Inspect["State"])["Running"] = false
	asMap(c.Inspect["State"])["Status"] = "exited"
	e.mu.Unlock()
}

func writeTree(w io.Writer, files map[string]File) { writeEntries(w, files, true) }

func writeEntries(w io.Writer, files map[string]File, root bool) {
	tw := tar.NewWriter(w)
	if root {
		tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755})
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		f := files[n]
		if n == "sock" {
			continue
		}
		h := &tar.Header{Name: "./" + n, Mode: f.Mode, Uid: f.UID, Gid: f.GID, Format: tar.FormatPAX}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		for k, v := range f.Xattrs {
			if h.PAXRecords == nil {
				h.PAXRecords = map[string]string{}
			}
			h.PAXRecords["SCHILY.xattr."+k] = v
		}
		switch {
		case f.Dir:
			h.Typeflag, h.Name = tar.TypeDir, h.Name+"/"
		case f.Link != "":
			h.Typeflag, h.Linkname = tar.TypeSymlink, f.Link
		default:
			h.Typeflag, h.Size = tar.TypeReg, int64(len(f.Data))
		}
		tw.WriteHeader(h)
		if h.Typeflag == tar.TypeReg {
			io.WriteString(tw, f.Data)
		}
	}
	tw.Close()
}

func ReadTree(r io.Reader) (map[string]File, error) {
	tr := tar.NewReader(r)
	out := map[string]File{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		n := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
		if n == "" {
			continue
		}
		f := File{Mode: h.Mode, UID: h.Uid, GID: h.Gid}
		for k, v := range h.PAXRecords {
			if x, ok := strings.CutPrefix(k, "SCHILY.xattr."); ok {
				if f.Xattrs == nil {
					f.Xattrs = map[string]string{}
				}
				f.Xattrs[x] = v
			}
		}
		switch h.Typeflag {
		case tar.TypeDir:
			f.Dir = true
		case tar.TypeSymlink:
			f.Link = h.Linkname
		default:
			b, err := io.ReadAll(tr)
			if err != nil {
				return out, err
			}
			f.Data = string(b)
		}
		out[n] = f
	}
}

func (e *Engine) archive(w http.ResponseWriter, r *http.Request, c *Container) {
	p := strings.TrimPrefix(path.Clean(r.URL.Query().Get("path")), "/")
	e.mu.Lock()
	defer e.mu.Unlock()
	switch r.Method {
	case http.MethodHead, http.MethodGet:
		for _, mt := range asList(asMap(c.Inspect["HostConfig"])["Mounts"]) {
			mo := asMap(mt)
			target := strings.TrimPrefix(fmt.Sprint(mo["Target"]), "/")
			if v := e.volumes[fmt.Sprint(mo["Source"])]; v != nil && p == target {
				if r.Method == http.MethodHead {
					return
				}
				sub := map[string]File{path.Base(target): {Dir: true, Mode: 0o755}}
				for k, f := range v.Files {
					sub[path.Base(target)+"/"+k] = f
				}
				writeEntries(w, sub, false)
				return
			}
		}
		f, ok := c.Files[p]
		if !ok {
			refuse(w, 404, "Could not find the file %s in container", p)
			return
		}
		mode := os.FileMode(f.Mode)
		if f.Dir {
			mode |= os.ModeDir
		}
		st, _ := json.Marshal(map[string]any{"name": path.Base(p), "mode": uint32(mode)})
		w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(st))
		if r.Method == http.MethodHead {
			return
		}
		sub := map[string]File{path.Base(p): f}
		for k, x := range c.Files {
			if strings.HasPrefix(k, p+"/") {
				sub[path.Base(p)+"/"+strings.TrimPrefix(k, p+"/")] = x
			}
		}
		writeEntries(w, sub, false)
	case http.MethodPut:
		files, err := ReadTree(r.Body)
		if err != nil {
			refuse(w, 400, "%v", err)
			return
		}
		for k, f := range files {
			if k == "fev-migrate-reader" {
				c.Files[k] = File{Data: "the reader", Mode: f.Mode}
				continue
			}
			c.Files[path.Join(p, k)] = f
		}
		w.WriteHeader(200)
	}
}
