package migrate

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"fev/proto/agent"
	api "fev/proto/daemon"
)

type VolumeSink interface {
	ImportVolume(ctx context.Context, p agent.VolumeImportParams, r io.Reader) (files int64, err error)
	RemovePaths(ctx context.Context, container string, paths []string) error
}

type Hooks struct {
	Phase        func(phase, note string)
	Bytes        func(phase, note string, done, total int64)
	Item         func(phase string, it api.MigrateItem)
	PortConflict func(ctx context.Context, containerID string) (string, bool)
}

type Options struct {
	api.MigrateParams
	Readers      func(arch string) ([]byte, error)
	ReaderPrefix string
	Home         string
	Sources      map[string]string
}

type Migration struct {
	Src, Dst *Engine
	Source   api.MigrateSource
	Sink     VolumeSink
	Record   *Record
	Opt      Options
	Hooks    Hooks

	srcInfo     Obj
	engine      string
	mu          sync.Mutex
	res         api.MigrateResult
	newID       map[string]string
	imageAt     map[string]string
	droppedIPAM []string
	plan        *plan
	runtime     map[string]map[string][]byte
}

const imageJobs = 3

func (m *Migration) Run(ctx context.Context) (*api.MigrateResult, error) {
	var err error
	if m.srcInfo, err = m.Src.Info(ctx); err != nil {
		return nil, fmt.Errorf("the source: %w", err)
	}
	m.engine = str(m.srcInfo["ID"])
	m.res.Source = m.Source
	m.res.DryRun = m.Opt.DryRun
	m.newID = map[string]string{}
	m.imageAt = map[string]string{}
	for k, v := range m.Record.Images {
		m.imageAt[k] = v
	}
	if err := m.Record.edit(func() {
		m.Record.Socket, m.Record.Name = m.Source.Socket, str(m.srcInfo["Name"])
	}); err != nil {
		return nil, err
	}
	defer m.Record.edit(func() {
		m.mu.Lock()
		m.Record.Images = maps.Clone(m.imageAt)
		m.mu.Unlock()
	})
	m.phase(api.MigratePhaseSource, "")
	if !m.Opt.DryRun {
		done, err := m.Record.PutBack(ctx, m.Src, m.Dst, m.Opt.Home)
		for _, d := range done {
			m.warn("%s", d)
		}
		if err != nil {
			return nil, fmt.Errorf("what an earlier migration left: %w", err)
		}
	}
	for _, k := range []string{"RegistryConfig"} {
		rc := obj(m.srcInfo[k])
		if len(strs(rc["Mirrors"])) > 0 {
			m.warn("the source's registry-mirrors setting is not copied: fev config docker sets it")
		}
		var insecure []string
		for cidr := range obj(rc["IndexConfigs"]) {
			if ic := obj(obj(rc["IndexConfigs"])[cidr]); ic["Secure"] == false && cidr != "docker.io" {
				insecure = append(insecure, cidr)
			}
		}
		if len(insecure) > 0 {
			sort.Strings(insecure)
			m.warn("the source's insecure registries (%s) are not copied: fev config docker sets them", strings.Join(insecure, ", "))
		}
	}
	m.phase(api.MigratePhasePlan, "")
	if m.plan, err = m.makePlan(ctx); err != nil {
		return nil, err
	}
	steps := []struct {
		kind string
		run  func(context.Context) error
	}{
		{"networks", m.networks},
		{"images", m.images},
		{"volumes", m.volumes},
		{"containers", m.containers},
	}
	for _, s := range steps {
		if !m.plan.runs[s.kind] {
			continue
		}
		if err := s.run(ctx); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if m.Opt.Start && !m.Opt.DryRun && m.plan.runs["containers"] {
		m.start(ctx)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.res
	return &r, ctx.Err()
}

func (m *Migration) phase(p, note string) {
	if m.Hooks.Phase != nil {
		m.Hooks.Phase(p, note)
	}
}

func (m *Migration) warn(f string, a ...any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.res.Warnings = append(m.res.Warnings, fmt.Sprintf(f, a...))
}

func (m *Migration) item(phase string, it api.MigrateItem) {
	m.mu.Lock()
	m.res.Items = append(m.res.Items, it)
	switch it.Action {
	case api.MigrateCopy:
		m.res.Copied++
	case api.MigratePresent:
		m.res.Present++
	case api.MigrateSkipped:
		m.res.Skipped++
	case api.MigrateFailed:
		m.res.Failed++
	}
	m.mu.Unlock()
	if m.Hooks.Item != nil {
		m.Hooks.Item(phase, it)
	}
}

func (m *Migration) mark(kind, id string) string { return kind + ":" + id + "@" + m.engine }

func (m *Migration) markOf(kind, id string, labels map[string]string) (exact, ours bool, why string) {
	mark := labels[MarkLabel]
	if mark == m.mark(kind, id) {
		return true, true, ""
	}
	if strings.HasPrefix(mark, kind+":") && strings.HasSuffix(mark, "@"+m.engine) {
		return false, true, ""
	}
	if i := strings.LastIndex(mark, "@"); mark != "" && i >= 0 {
		other := mark[i+1:]
		if n := m.Opt.Sources[other]; n != "" {
			other = n
		}
		return false, false, fmt.Sprintf("fev has a %s of this name a migration from %s made", kind, other)
	}
	return false, false, fmt.Sprintf("fev has a %s of this name that no migration made", kind)
}

type plan struct {
	kinds, runs                           map[string]bool
	networks                              []Obj
	images                                []Obj
	volumes                               []Obj
	containers                            map[string]Obj
	order                                 []string
	filtered                              map[string]string
	needImages, needVolumes, needNetworks map[string]bool
	imageUsers                            map[string]int
	anon                                  map[string][]string
	usedBy                                map[string][]Obj
}

var anonName = regexp.MustCompile(`^[0-9a-f]{64}$`)

const anonLabel = "com.docker.volume.anonymous"

func (m *Migration) only(names ...string) bool {
	if len(m.Opt.Only) == 0 {
		return true
	}
	for _, n := range names {
		for _, p := range m.Opt.Only {
			if ok, _ := path.Match(p, n); ok {
				return true
			}
		}
	}
	return false
}

func filterContainer(c Obj, all bool) string {
	l := labelsOf(obj(c["Config"])["Labels"])
	if l[ReaderLabel] != "" {
		return "fev's own reader"
	}
	if all {
		return ""
	}
	for k := range l {
		if strings.HasPrefix(k, "com.docker.desktop.extension") {
			return "a Docker Desktop extension's (-a copies it)"
		}
	}
	if l["io.kubernetes.pod.name"] != "" || strings.HasPrefix(strings.TrimPrefix(str(c["Name"]), "/"), "k8s_") {
		return "a Kubernetes pod's (-a copies it)"
	}
	return ""
}

func (m *Migration) makePlan(ctx context.Context) (*plan, error) {
	p := &plan{kinds: map[string]bool{}, runs: map[string]bool{}, containers: map[string]Obj{}, filtered: map[string]string{},
		needImages: map[string]bool{}, needVolumes: map[string]bool{}, needNetworks: map[string]bool{},
		imageUsers: map[string]int{}, anon: map[string][]string{}, usedBy: map[string][]Obj{}}
	if len(m.Opt.Kinds) == 0 {
		for _, k := range []string{"networks", "images", "volumes", "containers"} {
			p.kinds[k] = true
		}
	}
	for _, k := range m.Opt.Kinds {
		switch k {
		case "networks", "images", "volumes", "containers":
			p.kinds[k] = true
		default:
			return nil, fmt.Errorf("%q is not one of networks, images, volumes and containers", k)
		}
	}
	var list []Obj
	if err := m.Src.GetJSON(ctx, "/containers/json", url.Values{"all": {"1"}}, &list); err != nil {
		return nil, fmt.Errorf("the source's containers: %w", err)
	}
	var ids []string
	for _, c := range list {
		var full Obj
		if err := m.Src.GetJSON(ctx, "/containers/"+url.PathEscape(str(c["Id"]))+"/json", nil, &full); err != nil {
			if IsNotFound(err) {
				continue
			}
			return nil, err
		}
		id := str(full["Id"])
		for _, mt := range arr(full["Mounts"]) {
			if mo := obj(mt); str(mo["Type"]) == "volume" {
				p.usedBy[str(mo["Name"])] = append(p.usedBy[str(mo["Name"])], full)
			}
		}
		if !m.only(strings.TrimPrefix(str(full["Name"]), "/")) {
			continue
		}
		if why := filterContainer(full, m.Opt.All); why != "" {
			p.filtered[id] = why
			if why != "fev's own reader" {
				p.containers[id] = full
			}
			continue
		}
		p.containers[id] = full
		ids = append(ids, id)
		p.imageUsers[str(full["Image"])]++
		if !p.kinds["containers"] {
			continue
		}
		p.needImages[str(full["Image"])] = true
		for _, mt := range arr(full["Mounts"]) {
			mo := obj(mt)
			if str(mo["Type"]) != "volume" {
				continue
			}
			if anonName.MatchString(str(mo["Name"])) {
				p.anon[str(mo["Name"])] = append(p.anon[str(mo["Name"])], id)
			} else {
				p.needVolumes[str(mo["Name"])] = true
			}
		}
		for n := range obj(obj(full["NetworkSettings"])["Networks"]) {
			p.needNetworks[n] = true
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		return str(p.containers[ids[i]]["Name"]) < str(p.containers[ids[j]]["Name"])
	})
	p.order = dependencyOrder(p.containers, ids)
	if p.kinds["networks"] || len(p.needNetworks) > 0 {
		if err := m.Src.GetJSON(ctx, "/networks", nil, &p.networks); err != nil {
			return nil, fmt.Errorf("the source's networks: %w", err)
		}
		sort.Slice(p.networks, func(i, j int) bool { return str(p.networks[i]["Name"]) < str(p.networks[j]["Name"]) })
	}
	if p.kinds["images"] || len(p.needImages) > 0 {
		if err := m.Src.GetJSON(ctx, "/images/json", nil, &p.images); err != nil {
			return nil, fmt.Errorf("the source's images: %w", err)
		}
		sort.Slice(p.images, func(i, j int) bool { return imageLabel(p.images[i]) < imageLabel(p.images[j]) })
	}
	if p.kinds["volumes"] || len(p.needVolumes) > 0 || len(p.anon) > 0 {
		var vl struct{ Volumes []Obj }
		if err := m.Src.GetJSON(ctx, "/volumes", nil, &vl); err != nil {
			return nil, fmt.Errorf("the source's volumes: %w", err)
		}
		p.volumes = vl.Volumes
		sort.Slice(p.volumes, func(i, j int) bool { return str(p.volumes[i]["Name"]) < str(p.volumes[j]["Name"]) })
	}
	for k := range p.kinds {
		p.runs[k] = true
	}
	for k, need := range map[string]int{"networks": len(p.needNetworks), "images": len(p.needImages), "volumes": len(p.needVolumes) + len(p.anon)} {
		if need > 0 {
			p.runs[k] = true
		}
	}
	return p, nil
}

var builtinNetworks = map[string]bool{"bridge": true, "host": true, "none": true, "podman": true}

func (m *Migration) networks(ctx context.Context) error {
	m.phase(api.MigratePhaseNetworks, "")
	for _, n := range m.plan.networks {
		name := str(n["Name"])
		if builtinNetworks[name] || str(n["Scope"]) == "swarm" || name == "docker_gwbridge" || name == "ingress" {
			continue
		}
		if !m.plan.needNetworks[name] && (!m.plan.kinds["networks"] || !m.only(name)) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		m.phase(api.MigratePhaseNetworks, name)
		m.item(api.MigratePhaseNetworks, m.network(ctx, n))
	}
	return nil
}

func (m *Migration) network(ctx context.Context, n Obj) api.MigrateItem {
	name := str(n["Name"])
	it := api.MigrateItem{Kind: "network", Name: name}
	t0 := time.Now()
	mark := m.mark("network", str(n["Id"]))
	var have Obj
	if err := m.Dst.GetJSON(ctx, "/networks/"+url.PathEscape(name), nil, &have); err == nil {
		exact, ours, why := m.markOf("network", str(n["Id"]), labelsOf(have["Labels"]))
		switch {
		case exact:
			it.Action, it.Reason = api.MigratePresent, "copied by an earlier migration"
		case ours:
			it.Action, it.Reason = api.MigratePresent, "copied by an earlier migration from an older network of this name on the source"
		default:
			it.Action, it.Reason = api.MigrateSkipped, why+"; containers on it join fev's"
		}
		return it
	}
	if d := str(n["Driver"]); d != "bridge" && d != "macvlan" && d != "ipvlan" {
		it.Action, it.Reason = api.MigrateSkipped, "driver "+d+" is not copied"
		return it
	}
	if m.Opt.DryRun {
		it.Action = api.MigrateCopy
		return it
	}
	var full Obj
	if err := m.Src.GetJSON(ctx, "/networks/"+url.PathEscape(str(n["Id"])), nil, &full); err != nil {
		it.Action, it.Reason = api.MigrateFailed, err.Error()
		return it
	}
	labels := Obj{}
	for k, v := range obj(full["Labels"]) {
		labels[k] = v
	}
	labels[MarkLabel] = mark
	body := Obj{"Name": name, "Driver": full["Driver"], "Internal": full["Internal"], "Attachable": full["Attachable"],
		"EnableIPv6": full["EnableIPv6"], "Options": full["Options"], "Labels": labels}
	if v, ok := full["EnableIPv4"]; ok {
		body["EnableIPv4"] = v
	}
	ipam := obj(full["IPAM"])
	body["IPAM"] = Obj{"Driver": ipam["Driver"], "Config": ipam["Config"], "Options": ipam["Options"]}
	err := m.Dst.PostJSON(ctx, "/networks/create", nil, body, nil)
	if err != nil && (strings.Contains(err.Error(), "overlap") || strings.Contains(err.Error(), "Pool")) {
		m.warn("network %s: its subnet is one fev uses; fev chose another", name)
		body["IPAM"] = Obj{"Driver": ipam["Driver"], "Options": ipam["Options"]}
		m.mu.Lock()
		m.droppedIPAM = append(m.droppedIPAM, name)
		m.mu.Unlock()
		err = m.Dst.PostJSON(ctx, "/networks/create", nil, body, nil)
	}
	if err != nil {
		it.Action, it.Reason = api.MigrateFailed, err.Error()
		return it
	}
	it.Action, it.MS = api.MigrateCopy, time.Since(t0).Milliseconds()
	return it
}

func imageTags(im Obj) []string {
	var tags []string
	for _, t := range strs(im["RepoTags"]) {
		if t != "<none>:<none>" {
			tags = append(tags, t)
		}
	}
	return tags
}

func imageLabel(im Obj) string {
	if t := imageTags(im); len(t) > 0 {
		return t[0]
	}
	return short(strings.TrimPrefix(str(im["Id"]), "sha256:"))
}

func (m *Migration) filterImage(im Obj) string {
	id := str(im["Id"])
	if m.plan.needImages[id] || m.Opt.All {
		return ""
	}
	for _, t := range imageTags(im) {
		if strings.HasPrefix(t, "docker/desktop-") {
			return "Docker Desktop's own (-a copies it)"
		}
	}
	for k := range labelsOf(im["Labels"]) {
		if strings.HasPrefix(k, "com.docker.desktop.extension") {
			return "a Docker Desktop extension's (-a copies it)"
		}
	}
	used := false
	for cid, c := range m.plan.containers {
		if str(c["Image"]) == id {
			used = true
			if m.plan.filtered[cid] != "" && m.plan.imageUsers[id] == 0 {
				return "used only by containers left out (-a copies it)"
			}
		}
	}
	if len(imageTags(im)) == 0 && !used {
		return "untagged, and no container uses it (-a copies it)"
	}
	return ""
}

func (m *Migration) images(ctx context.Context) error {
	m.phase(api.MigratePhaseImages, "")
	var wg sync.WaitGroup
	sem := make(chan struct{}, imageJobs)
	for _, im := range m.plan.images {
		id := str(im["Id"])
		if labelsOf(im["Labels"])[ReaderLabel] != "" {
			continue
		}
		if !m.plan.needImages[id] && (!m.plan.kinds["images"] || !m.only(imageTags(im)...)) {
			continue
		}
		if why := m.filterImage(im); why != "" {
			m.item(api.MigratePhaseImages, api.MigrateItem{Kind: "image", Name: imageLabel(im), Action: api.MigrateSkipped, Reason: why})
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			m.item(api.MigratePhaseImages, m.image(ctx, im))
		}()
	}
	wg.Wait()
	return ctx.Err()
}

func (m *Migration) sameImage(im Obj, dstID string) bool {
	id := str(im["Id"])
	if dstID == id {
		return true
	}
	m.mu.Lock()
	at := m.imageAt[id]
	m.mu.Unlock()
	if at != "" && at == dstID {
		return true
	}
	for _, d := range strs(im["RepoDigests"]) {
		if i := strings.LastIndex(d, "@"); i >= 0 && d[i+1:] == dstID {
			return true
		}
	}
	return false
}

func (m *Migration) dstImage(ctx context.Context, ref string) string {
	var have Obj
	if err := m.Dst.GetJSON(ctx, "/images/"+url.PathEscape(ref)+"/json", nil, &have); err != nil {
		return ""
	}
	return str(have["Id"])
}

func (m *Migration) setImageAt(src, dst string) {
	m.mu.Lock()
	m.imageAt[src] = dst
	m.mu.Unlock()
}

func (m *Migration) copiedImage(dstID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, v := range m.imageAt {
		if v == dstID {
			return true
		}
	}
	return false
}

func (m *Migration) image(ctx context.Context, im Obj) api.MigrateItem {
	id := str(im["Id"])
	label := imageLabel(im)
	it := api.MigrateItem{Kind: "image", Name: label}
	t0 := time.Now()
	present := ""
	m.mu.Lock()
	recorded := m.imageAt[id]
	m.mu.Unlock()
	for _, ref := range append([]string{id, recorded}, digestsOf(im)...) {
		if ref == "" {
			continue
		}
		if d := m.dstImage(ctx, ref); d != "" && m.sameImage(im, d) {
			present = d
			break
		}
	}
	var load, theirs, older []string
	moved := 0
	for _, t := range imageTags(im) {
		d := m.dstImage(ctx, t)
		switch {
		case d == "":
			load = append(load, t)
		case m.sameImage(im, d):
			present = d
		case m.copiedImage(d) && m.Opt.Force:
			load = append(load, t)
			moved++
		case m.copiedImage(d):
			older = append(older, t)
		default:
			theirs = append(theirs, t)
		}
	}
	reason := ""
	if len(older) > 0 {
		reason = "fev has " + strings.Join(older, ", ") + " as the image an earlier migration copied; the source's is another now (-f moves the tag)"
	}
	if len(theirs) > 0 {
		reason = joinReason(reason, "fev has "+strings.Join(theirs, ", ")+" as another image, left as it is")
	}
	if moved > 0 {
		reason = joinReason(reason, fmt.Sprintf("%d tags moved from the image an earlier migration copied (-f)", moved))
	}
	if present != "" {
		m.setImageAt(id, present)
		if len(load) == 0 {
			it.Action, it.Reason = api.MigratePresent, joinReason("fev has this image", reason)
			return it
		}
		if m.Opt.DryRun {
			it.Action, it.Reason = api.MigrateCopy, joinReason(fmt.Sprintf("%d tags added", len(load)), reason)
			return it
		}
		for _, t := range load {
			repo, tag := splitTag(t)
			if err := m.Dst.PostJSON(ctx, "/images/"+url.PathEscape(present)+"/tag", url.Values{"repo": {repo}, "tag": {tag}}, nil, nil); err != nil {
				it.Action, it.Reason = api.MigrateFailed, "tag "+t+": "+err.Error()
				return it
			}
		}
		it.Action, it.Reason = api.MigrateCopy, joinReason(fmt.Sprintf("fev had it; %d tags added", len(load)), reason)
		return it
	}
	if m.Opt.DryRun {
		it.Action, it.Reason, it.Bytes = api.MigrateCopy, reason, int64(num(im["Size"]))
		return it
	}
	names := load
	if len(names) == 0 {
		names = []string{id}
	}
	n, loaded, err := m.copyImage(ctx, label, names, int64(num(im["Size"])))
	it.Bytes, it.MS = n, time.Since(t0).Milliseconds()
	if err != nil {
		it.Action, it.Reason = api.MigrateFailed, err.Error()
		return it
	}
	dst := ""
	if len(load) > 0 {
		dst = m.dstImage(ctx, load[0])
	} else if loaded != "" {
		dst = m.dstImage(ctx, loaded)
	}
	if dst == "" {
		it.Action, it.Reason = api.MigrateFailed, "fev's engine loaded it, but has no image by its name after"
		return it
	}
	m.setImageAt(id, dst)
	it.Action, it.Reason = api.MigrateCopy, reason
	return it
}

func digestsOf(im Obj) []string {
	var out []string
	for _, d := range strs(im["RepoDigests"]) {
		if i := strings.LastIndex(d, "@"); i >= 0 {
			out = append(out, d[i+1:])
		}
	}
	return out
}

func joinReason(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	}
	return a + "; " + b
}

func splitTag(t string) (string, string) {
	i := strings.LastIndex(t, ":")
	if i < 0 || strings.Contains(t[i:], "/") {
		return t, "latest"
	}
	return t[:i], t[i+1:]
}

type counter struct {
	r  io.Reader
	n  int64
	on func(int64)
}

func (c *counter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.on != nil {
		c.on(c.n)
	}
	return n, err
}

var loadedID = regexp.MustCompile(`sha256:[0-9a-f]{64}`)

func (m *Migration) copyImage(ctx context.Context, label string, names []string, size int64) (int64, string, error) {
	resp, err := m.Src.Do(ctx, "GET", "/images/get", url.Values{"names": names}, nil, "")
	if err != nil {
		return 0, "", fmt.Errorf("the source's save: %w", err)
	}
	defer resp.Body.Close()
	cr := &counter{r: resp.Body, on: func(n int64) {
		if m.Hooks.Bytes != nil {
			m.Hooks.Bytes(api.MigratePhaseImages, label, n, max(size, n))
		}
	}}
	lr, err := m.Dst.Do(ctx, "POST", "/images/load", url.Values{"quiet": {"1"}}, cr, "application/x-tar")
	if err != nil {
		return cr.n, "", fmt.Errorf("fev's load: %w", err)
	}
	defer lr.Body.Close()
	sc := bufio.NewScanner(lr.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var id string
	for sc.Scan() {
		var line struct {
			Stream string
			Error  string
		}
		if json.Unmarshal(sc.Bytes(), &line) != nil {
			continue
		}
		if line.Error != "" {
			return cr.n, "", fmt.Errorf("fev's load: %s", line.Error)
		}
		if s := loadedID.FindString(line.Stream); s != "" {
			id = s
		}
	}
	if err := sc.Err(); err != nil {
		return cr.n, "", err
	}
	return cr.n, id, nil
}

func (m *Migration) volumes(ctx context.Context) error {
	m.phase(api.MigratePhaseVolumes, "")
	for _, v := range m.plan.volumes {
		name := str(v["Name"])
		if !m.plan.needVolumes[name] && (!m.plan.kinds["volumes"] || !m.only(name)) {
			continue
		}
		if len(m.plan.anon[name]) > 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		m.phase(api.MigratePhaseVolumes, name)
		m.item(api.MigratePhaseVolumes, m.volume(ctx, v))
	}
	return nil
}

func (m *Migration) volume(ctx context.Context, v Obj) api.MigrateItem {
	name := str(v["Name"])
	it := api.MigrateItem{Kind: "volume", Name: name}
	t0 := time.Now()
	mark := m.mark("volume", name)
	into := false
	var have Obj
	if err := m.Dst.GetJSON(ctx, "/volumes/"+url.PathEscape(name), nil, &have); err == nil {
		if exact, _, why := m.markOf("volume", name, labelsOf(have["Labels"])); !exact {
			it.Action, it.Reason = api.MigrateSkipped, why
			return it
		}
		if !m.Opt.Force {
			it.Action, it.Reason = api.MigratePresent, "copied by an earlier migration (-f copies it again)"
			return it
		}
		into = true
	}
	if d := str(v["Driver"]); d != "local" {
		it.Action, it.Reason = api.MigrateSkipped, "of the "+d+" driver, which fev does not have"
		return it
	}
	labels := labelsOf(v["Labels"])
	labels[MarkLabel] = mark
	if opts := obj(v["Options"]); len(opts) > 0 {
		it.Reason = "made with its options; its files are not the engine's to copy"
		if into {
			it.Action = api.MigratePresent
			return it
		}
		if m.Opt.DryRun {
			it.Action = api.MigrateCopy
			return it
		}
		err := m.Dst.PostJSON(ctx, "/volumes/create", nil, Obj{"Name": name, "Driver": "local", "DriverOpts": opts, "Labels": labels}, nil)
		if err != nil {
			it.Action, it.Reason = api.MigrateFailed, err.Error()
			return it
		}
		it.Action = api.MigrateCopy
		return it
	}
	users := m.runningUsers(name)
	if m.Opt.DryRun {
		it.Action = api.MigrateCopy
		if len(users) > 0 && !m.Opt.NoPause {
			it.Reason = strings.Join(names(users), ", ") + " paused while it is read"
		}
		return it
	}
	n, files, note, err := m.readInto(ctx, name, agent.VolumeImportParams{Name: name, Layout: agent.VolumeLayoutRoot, Labels: labels, Into: into}, users)
	it.Bytes, it.MS, it.Reason = n, time.Since(t0).Milliseconds(), note
	if err != nil {
		it.Action, it.Reason = api.MigrateFailed, joinReason(err.Error(), note)
		return it
	}
	_ = files
	it.Action = api.MigrateCopy
	return it
}

func (m *Migration) runningUsers(volume string) []Obj {
	var out []Obj
	for _, c := range m.plan.usedBy[volume] {
		st := obj(c["State"])
		if st["Running"] == true && st["Paused"] != true {
			out = append(out, c)
		}
	}
	return out
}

func names(cs []Obj) []string {
	var out []string
	for _, c := range cs {
		out = append(out, strings.TrimPrefix(str(c["Name"]), "/"))
	}
	return out
}

func (m *Migration) readInto(ctx context.Context, src string, p agent.VolumeImportParams, users []Obj) (int64, int64, string, error) {
	note := ""
	if len(users) > 0 {
		if m.Opt.NoPause {
			note = "read while " + strings.Join(names(users), ", ") + " ran (--no-pause): it may not be one moment's"
			m.warn("volume %s: %s", src, note)
		} else {
			defer m.unpause(users)
			var paused []string
			for _, c := range users {
				id := str(c["Id"])
				if err := m.Record.edit(func() { m.Record.Paused = add(m.Record.Paused, id) }); err != nil {
					return 0, 0, note, err
				}
				if err := m.Src.PostJSON(ctx, "/containers/"+id+"/pause", nil, nil, nil); err != nil && !IsConflict(err) {
					return 0, 0, note, fmt.Errorf("pause %s on the source: %w", strings.TrimPrefix(str(c["Name"]), "/"), err)
				}
				paused = append(paused, strings.TrimPrefix(str(c["Name"]), "/"))
			}
			note = strings.Join(paused, ", ") + " paused while it was read"
		}
	}
	rc, warns, cleanup, err := m.openVolume(ctx, src)
	if err != nil {
		return 0, 0, note, err
	}
	defer cleanup()
	cr := &counter{r: rc, on: func(n int64) {
		if m.Hooks.Bytes != nil {
			m.Hooks.Bytes(api.MigratePhaseVolumes, src, n, 0)
		}
	}}
	files, err := m.Sink.ImportVolume(ctx, p, cr)
	rc.Close()
	for _, w := range warns() {
		m.warn("volume %s: %s", src, w)
	}
	return cr.n, files, note, err
}

func (m *Migration) unpause(users []Obj) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, c := range users {
		id := str(c["Id"])
		err := m.Src.PostJSON(ctx, "/containers/"+id+"/unpause", nil, nil, nil)
		if err != nil && !IsNotFound(err) && !IsConflict(err) {
			m.warn("unpause %s on the source: %v (the next migration from it tries again)", strings.TrimPrefix(str(c["Name"]), "/"), err)
			continue
		}
		m.Record.edit(func() { m.Record.Paused = drop(m.Record.Paused, id) })
	}
}

const readerMount = "/fev-migrate-src"

const readerEnd = "fev-migrate-reader: end "

func (m *Migration) openVolume(ctx context.Context, name string) (io.ReadCloser, func() []string, func(), error) {
	arch := map[string]string{"aarch64": "arm64", "arm64": "arm64", "x86_64": "amd64", "amd64": "amd64"}[str(m.srcInfo["Architecture"])]
	if arch == "" {
		return nil, nil, nil, fmt.Errorf("the source's architecture %q has no reader", str(m.srcInfo["Architecture"]))
	}
	bin, err := m.Opt.Readers(arch)
	if err != nil {
		return nil, nil, nil, err
	}
	img, loaded, err := m.readerImage(ctx, arch, bin)
	if err != nil {
		return nil, nil, nil, err
	}
	rname := m.readerPrefix() + randHex(6)
	if err := m.Record.edit(func() { m.Record.Readers = add(m.Record.Readers, rname) }); err != nil {
		return nil, nil, nil, err
	}
	remove := func() { m.removeReader(rname, loaded) }
	hc := Obj{
		"Mounts": []Obj{{"Type": "volume", "Source": name, "Target": readerMount, "ReadOnly": true,
			"VolumeOptions": Obj{"NoCopy": true}}},
		"NetworkMode": "none", "LogConfig": Obj{"Type": "none"}, "CapAdd": []string{"SYS_ADMIN"},
	}
	body := Obj{
		"Image": img, "Entrypoint": []string{"/fev-migrate-reader"}, "Cmd": []string{"read", readerMount},
		"User": "0:0", "WorkingDir": "/", "NetworkDisabled": true, "AttachStdout": true, "AttachStderr": true,
		"Labels":     Obj{ReaderLabel: "reader", HomeLabel: m.Opt.Home},
		"HostConfig": hc,
	}
	var trustedLost string
	if err := m.Src.PostJSON(ctx, "/containers/create", url.Values{"name": {rname}}, body, nil); err != nil {
		delete(hc, "CapAdd")
		if err2 := m.Src.PostJSON(ctx, "/containers/create", url.Values{"name": {rname}}, body, nil); err2 != nil {
			remove()
			return nil, nil, nil, fmt.Errorf("make the reader on the source: %w", err2)
		}
		trustedLost = "read without CAP_SYS_ADMIN (the source refused it: " + clip(err.Error(), 200) + "): trusted.* extended attributes are not kept"
	}
	if loaded == "" {
		put, err := m.Src.Do(ctx, "PUT", "/containers/"+rname+"/archive", url.Values{"path": {"/"}}, readerTar(bin), "application/x-tar")
		if err != nil {
			remove()
			return nil, nil, nil, fmt.Errorf("put the reader on the source: %w", err)
		}
		put.Body.Close()
	}
	stream, err := m.Src.Attach(ctx, rname)
	if err != nil {
		remove()
		return nil, nil, nil, err
	}
	if err := m.Src.PostJSON(ctx, "/containers/"+rname+"/start", nil, nil, nil); err != nil {
		stream.Close()
		rc, aerr := m.archiveRead(ctx, rname)
		if aerr != nil {
			remove()
			return nil, nil, nil, fmt.Errorf("start the reader on the source: %w; the archive API: %v", err, aerr)
		}
		lost := "read through the engine's archive API (the reader could not start: " + clip(err.Error(), 200) +
			"): user and trusted extended attributes, ACLs, holes and times below a second are not kept"
		return rc, func() []string { return []string{lost} }, func() { rc.Close(); remove() }, nil
	}
	pr, pw := io.Pipe()
	var stderr strings.Builder
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		err := Demux(stream, pw, &stderr)
		stream.Close()
		wctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var w Obj
		werr := m.Src.PostJSON(wctx, "/containers/"+rname+"/wait", nil, nil, &w)
		switch {
		case err != nil:
		case werr != nil:
			err = fmt.Errorf("the reader's end on the source: %w", werr)
		case num(w["StatusCode"]) != 0:
			err = fmt.Errorf("the reader exited %v: %s", w["StatusCode"], clip(strings.TrimSpace(stderr.String()), 400))
		case !strings.Contains(stderr.String(), "\n"+readerEnd) && !strings.HasPrefix(stderr.String(), readerEnd):
			err = errors.New("the reader's stream ended before its tar did")
		}
		pw.CloseWithError(err)
	}()
	warns := func() []string {
		<-ended
		var out []string
		if trustedLost != "" {
			out = append(out, trustedLost)
		}
		for _, l := range strings.Split(strings.TrimSpace(stderr.String()), "\n") {
			if l != "" && !strings.HasPrefix(l, "fev-migrate-reader:") {
				out = append(out, l)
			}
		}
		return out
	}
	return pr, warns, func() {
		pr.Close()
		<-ended
		remove()
	}, nil
}

func (m *Migration) readerPrefix() string {
	if m.Opt.ReaderPrefix != "" {
		return m.Opt.ReaderPrefix
	}
	return "fev-migrate-reader-"
}

func (m *Migration) archiveRead(ctx context.Context, id string) (io.ReadCloser, error) {
	resp, err := m.Src.Do(ctx, "GET", "/containers/"+id+"/archive", url.Values{"path": {readerMount + "/."}}, nil, "")
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() {
		defer resp.Body.Close()
		tr := tar.NewReader(resp.Body)
		tw := tar.NewWriter(pw)
		base := path.Base(readerMount)
		err := func() error {
			for {
				h, err := tr.Next()
				if err == io.EOF {
					return tw.Close()
				}
				if err != nil {
					return err
				}
				rel := func(n string) string {
					n = strings.TrimPrefix(path.Clean("/"+n), "/")
					if n == base || n == "." {
						return "."
					}
					if r, ok := strings.CutPrefix(n, base+"/"); ok {
						return "./" + r
					}
					return "./" + n
				}
				h.Name = rel(h.Name)
				if h.Typeflag == tar.TypeLink {
					h.Linkname = rel(h.Linkname)
				}
				if err := tw.WriteHeader(h); err != nil {
					return err
				}
				if _, err := io.Copy(tw, tr); err != nil {
					return err
				}
			}
		}()
		pw.CloseWithError(err)
	}()
	return pr, nil
}

func (m *Migration) readerImage(ctx context.Context, arch string, bin []byte) (string, string, error) {
	var list []Obj
	if err := m.Src.GetJSON(ctx, "/images/json", nil, &list); err != nil {
		return "", "", err
	}
	sort.SliceStable(list, func(i, j int) bool {
		if a, b := m.only(imageTags(list[i])...), m.only(imageTags(list[j])...); a != b {
			return a
		}
		return num(list[i]["Size"]) < num(list[j]["Size"])
	})
	for _, im := range list {
		var full Obj
		if err := m.Src.GetJSON(ctx, "/images/"+url.PathEscape(str(im["Id"]))+"/json", nil, &full); err != nil {
			continue
		}
		if len(obj(obj(full["Config"])["Volumes"])) == 0 && str(full["Os"]) == "linux" {
			return str(im["Id"]), "", nil
		}
	}
	tag := strings.TrimSuffix(m.readerPrefix(), "-") + ":" + randHex(6)
	if err := m.Record.edit(func() { m.Record.ReaderImages = add(m.Record.ReaderImages, tag) }); err != nil {
		return "", "", err
	}
	resp, err := m.Src.Do(ctx, "POST", "/images/load", url.Values{"quiet": {"1"}},
		readerImageTar(arch, bin, tag, map[string]string{ReaderLabel: "reader", HomeLabel: m.Opt.Home}), "application/x-tar")
	if err != nil {
		return "", "", fmt.Errorf("load the reader's image on the source: %w", err)
	}
	defer resp.Body.Close()
	if err := loadError(resp.Body); err != nil {
		return "", "", fmt.Errorf("load the reader's image on the source: %w", err)
	}
	return tag, tag, nil
}

func loadError(r io.Reader) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var line struct{ Error string }
		if json.Unmarshal(sc.Bytes(), &line) == nil && line.Error != "" {
			return errors.New(line.Error)
		}
	}
	return sc.Err()
}

func (m *Migration) containers(ctx context.Context) error {
	m.phase(api.MigratePhaseContainers, "")
	for id, why := range m.plan.filtered {
		if why == "fev's own reader" {
			continue
		}
		c := m.plan.containers[id]
		m.item(api.MigratePhaseContainers, api.MigrateItem{Kind: "container", Name: strings.TrimPrefix(str(c["Name"]), "/"), Action: api.MigrateSkipped, Reason: why})
	}
	for _, id := range m.plan.order {
		if err := ctx.Err(); err != nil {
			return err
		}
		c := m.plan.containers[id]
		name := strings.TrimPrefix(str(c["Name"]), "/")
		m.phase(api.MigratePhaseContainers, name)
		it := m.container(ctx, c)
		if st := obj(c["State"]); st["Running"] == true && it.Action != api.MigrateFailed && it.Action != api.MigrateSkipped {
			m.mu.Lock()
			m.res.Running = append(m.res.Running, name)
			m.mu.Unlock()
		}
		m.item(api.MigratePhaseContainers, it)
	}
	return nil
}

func (m *Migration) container(ctx context.Context, c Obj) api.MigrateItem {
	id := str(c["Id"])
	name := strings.TrimPrefix(str(c["Name"]), "/")
	it := api.MigrateItem{Kind: "container", Name: name}
	t0 := time.Now()
	mark := m.mark("container", id)
	var have Obj
	if err := m.Dst.GetJSON(ctx, "/containers/"+url.PathEscape(name)+"/json", nil, &have); err == nil {
		exact, ours, why := m.markOf("container", id, labelsOf(obj(have["Config"])["Labels"]))
		if !ours {
			it.Action, it.Reason = api.MigrateSkipped, why
			return it
		}
		m.newID[id] = str(have["Id"])
		switch {
		case !m.Opt.Force && exact:
			it.Action, it.Reason = api.MigratePresent, "copied by an earlier migration (-f copies it again)"
			return it
		case !m.Opt.Force:
			it.Action, it.Reason = api.MigratePresent, "an earlier migration copied an older container of this name, which the source made again since (-f copies this one)"
			return it
		}
		if obj(have["State"])["Running"] == true {
			it.Action, it.Reason = api.MigrateSkipped, "running in fev: stop it to copy it again"
			return it
		}
		if m.Opt.DryRun {
			it.Action, it.Reason = api.MigrateCopy, "copied again (-f)"
			return it
		}
		if err := m.Dst.Delete(ctx, "/containers/"+str(have["Id"]), url.Values{"v": {"1"}}); err != nil {
			it.Action, it.Reason = api.MigrateFailed, "remove the earlier copy: "+err.Error()
			return it
		}
	}
	for _, mt := range arr(c["Mounts"]) {
		mo := obj(mt)
		vol := str(mo["Name"])
		if str(mo["Type"]) != "volume" || anonName.MatchString(vol) {
			continue
		}
		var have Obj
		if err := m.Dst.GetJSON(ctx, "/volumes/"+url.PathEscape(vol), nil, &have); err != nil {
			if !m.Opt.DryRun {
				it.Action, it.Reason = api.MigrateFailed, "its volume "+vol+" is not in fev"
				return it
			}
			continue
		}
		if labelsOf(have["Labels"])[MarkLabel] != m.mark("volume", vol) {
			m.warn("container %s uses fev's own volume %s, which no migration made", name, vol)
		}
	}
	srcImage := str(c["Image"])
	m.mu.Lock()
	dstImage := m.imageAt[srcImage]
	m.mu.Unlock()
	if dstImage == "" && m.dstImage(ctx, srcImage) != "" {
		dstImage = srcImage
	}
	if dstImage == "" && !m.Opt.DryRun {
		it.Action, it.Reason = api.MigrateFailed, "its image "+str(obj(c["Config"])["Image"])+" is not in fev"
		return it
	}
	image := dstImage
	if ref := str(obj(c["Config"])["Image"]); ref != "" && !strings.HasPrefix(ref, "sha256:") && m.dstImage(ctx, ref) == dstImage {
		image = ref
	}
	t := translate(c, m.srcInfo, m.newID, image, mark)
	m.mu.Lock()
	dropped := append([]string(nil), m.droppedIPAM...)
	m.mu.Unlock()
	for _, n := range dropped {
		eps := obj(obj(t.body["NetworkingConfig"])["EndpointsConfig"])
		if ep := obj(eps[n]); ep != nil && ep["IPAMConfig"] != nil {
			delete(ep, "IPAMConfig")
			t.notes = append(t.notes, "its fixed address on "+n+" is not kept")
		}
	}
	if m.Opt.DryRun {
		it.Action, it.Reason = api.MigrateCopy, strings.Join(t.notes, "; ")
		return it
	}
	tmp := name + fillingSuffix
	if err := m.Dst.Delete(ctx, "/containers/"+url.PathEscape(tmp), url.Values{"force": {"1"}, "v": {"1"}}); err != nil && !IsNotFound(err) {
		it.Action, it.Reason = api.MigrateFailed, err.Error()
		return it
	}
	if err := m.Record.edit(func() { m.Record.Filling = add(m.Record.Filling, tmp) }); err != nil {
		it.Action, it.Reason = api.MigrateFailed, err.Error()
		return it
	}
	q := url.Values{"name": {tmp}}
	if t.platform != "" {
		q.Set("platform", t.platform)
	}
	var made struct {
		ID       string `json:"Id"`
		Warnings []string
	}
	fail := func(err error) api.MigrateItem {
		rctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if derr := m.Dst.Delete(rctx, "/containers/"+url.PathEscape(tmp), url.Values{"force": {"1"}, "v": {"1"}}); derr == nil || IsNotFound(derr) {
			m.Record.edit(func() { m.Record.Filling = drop(m.Record.Filling, tmp) })
		}
		it.Action, it.Reason = api.MigrateFailed, err.Error()
		return it
	}
	if err := m.Dst.PostJSON(ctx, "/containers/create", q, t.body, &made); err != nil {
		return fail(err)
	}
	for _, w := range made.Warnings {
		m.warn("container %s: %s", name, w)
	}
	notes := t.notes
	if n, err := m.fillAnonymous(ctx, c, made.ID); err != nil {
		return fail(fmt.Errorf("its anonymous volumes: %w", err))
	} else if n > 0 {
		notes = append(notes, fmt.Sprintf("%d anonymous volumes filled", n))
	}
	if cp, del, note, err := m.copyChanges(ctx, c, made.ID); err != nil {
		return fail(fmt.Errorf("its own files: %w", err))
	} else {
		if cp+del > 0 {
			notes = append(notes, fmt.Sprintf("%d of its own files copied, %d removed", cp, del))
		}
		if note != "" {
			notes = append(notes, note)
		}
	}
	if err := m.Dst.PostJSON(ctx, "/containers/"+made.ID+"/rename", url.Values{"name": {name}}, nil, nil); err != nil {
		return fail(fmt.Errorf("rename to %s: %w", name, err))
	}
	m.Record.edit(func() { m.Record.Filling = drop(m.Record.Filling, tmp) })
	m.newID[id] = made.ID
	it.Action, it.Reason, it.MS = api.MigrateCopy, strings.Join(notes, "; "), time.Since(t0).Milliseconds()
	return it
}

func (m *Migration) fillAnonymous(ctx context.Context, src Obj, newID string) (int, error) {
	var dst Obj
	if err := m.Dst.GetJSON(ctx, "/containers/"+newID+"/json", nil, &dst); err != nil {
		return 0, err
	}
	newAt := map[string]string{}
	for _, mt := range arr(dst["Mounts"]) {
		if mo := obj(mt); str(mo["Type"]) == "volume" && anonName.MatchString(str(mo["Name"])) {
			newAt[str(mo["Destination"])] = str(mo["Name"])
		}
	}
	n := 0
	for _, mt := range arr(src["Mounts"]) {
		mo := obj(mt)
		vol, at := str(mo["Name"]), str(mo["Destination"])
		if str(mo["Type"]) != "volume" || !anonName.MatchString(vol) {
			continue
		}
		if newAt[at] == "" {
			m.warn("container %s: its anonymous volume at %s is not copied: fev's create made none there", strings.TrimPrefix(str(src["Name"]), "/"), at)
			continue
		}
		users := m.runningUsers(vol)
		_, _, note, err := m.readInto(ctx, vol, agent.VolumeImportParams{Name: newAt[at], Layout: agent.VolumeLayoutRoot, Into: true}, users)
		if err != nil {
			return n, fmt.Errorf("%s: %w", at, err)
		}
		if note != "" && !m.Opt.NoPause {
			m.warn("container %s: %s at %s: %s", strings.TrimPrefix(str(src["Name"]), "/"), "its anonymous volume", at, note)
		}
		n++
	}
	return n, nil
}

func (m *Migration) copyChanges(ctx context.Context, src Obj, dstID string) (copied, removed int, note string, err error) {
	srcID := str(src["Id"])
	var ch []struct {
		Path string
		Kind int
	}
	if err := m.Src.GetJSON(ctx, "/containers/"+srcID+"/changes", nil, &ch); err != nil {
		return 0, 0, "", err
	}
	sort.Slice(ch, func(i, j int) bool { return ch[i].Path < ch[j].Path })
	var mounted []string
	for _, mt := range arr(src["Mounts"]) {
		mounted = append(mounted, str(obj(mt)["Destination"]))
	}
	for dst := range obj(obj(src["HostConfig"])["Tmpfs"]) {
		mounted = append(mounted, dst)
	}
	within := func(p, d string) bool {
		d = strings.TrimSuffix(d, "/")
		return d != "" && (p == d || strings.HasPrefix(p, d+"/"))
	}
	inMount := func(p string) bool {
		for _, d := range mounted {
			if within(p, d) {
				return true
			}
		}
		return false
	}
	var rt map[string][]byte
	for _, c := range ch {
		if c.Kind != 2 && trustPath(c.Path) && !inMount(c.Path) {
			if rt, err = m.runtimeFiles(ctx, str(src["Image"])); err != nil {
				return 0, 0, "", fmt.Errorf("what the source's runtime adds to a container: %w", err)
			}
			break
		}
	}
	left := map[string]bool{}
	theirs := 0
	var bundles []string
	for _, c := range ch {
		switch {
		case c.Kind == 2:
		case inMount(c.Path):
			left[c.Path] = true
		case rt[c.Path] != nil && c.Kind == 1:
			same, err := m.sameFile(ctx, srcID, c.Path, rt[c.Path])
			if err != nil {
				return copied, removed, "", fmt.Errorf("%s: %w", c.Path, err)
			}
			if same {
				left[c.Path] = true
				theirs++
			}
		case rt != nil && c.Kind == 0 && isBundle(c.Path):
			bundles = append(bundles, c.Path)
		}
	}
	holds := map[string]bool{}
	for p := range left {
		for d := path.Dir(p); d != "/" && d != "."; d = path.Dir(d) {
			holds[d] = true
		}
	}
	for i := len(ch) - 1; i >= 0; i-- {
		c := ch[i]
		if c.Kind != 1 || !holds[c.Path] || left[c.Path] || rt == nil {
			continue
		}
		all := true
		for _, x := range ch {
			if x.Kind != 2 && within(x.Path, c.Path) && x.Path != c.Path && !left[x.Path] {
				all = false
			}
		}
		if all && rt[c.Path+"/"] != nil {
			left[c.Path] = true
		}
	}
	whole := func(p string) bool {
		for d := path.Dir(p); d != "/" && d != "."; d = path.Dir(d) {
			for _, c := range ch {
				if c.Path == d && c.Kind == 1 && !holds[d] {
					return true
				}
			}
		}
		return false
	}
	var gone []string
	for _, c := range ch {
		if left[c.Path] {
			continue
		}
		if c.Kind == 2 {
			if !inMount(c.Path) {
				gone = append(gone, c.Path)
			}
			continue
		}
		if whole(c.Path) {
			continue
		}
		resp, err := m.Src.Do(ctx, "HEAD", "/containers/"+srcID+"/archive", url.Values{"path": {c.Path}}, nil, "")
		if err != nil {
			if IsNotFound(err) {
				continue
			}
			return copied, removed, "", fmt.Errorf("%s: %w", c.Path, err)
		}
		resp.Body.Close()
		dir := isDirStat(resp.Header.Get("X-Docker-Container-Path-Stat"))
		if c.Kind == 0 && dir {
			continue
		}
		var body io.Reader
		get, err := m.Src.Do(ctx, "GET", "/containers/"+srcID+"/archive", url.Values{"path": {c.Path}}, nil, "")
		if err != nil {
			return copied, removed, "", fmt.Errorf("%s: %w", c.Path, err)
		}
		body = get.Body
		switch {
		case dir && holds[c.Path]:
			body, err = firstEntry(get.Body)
		case slices.Contains(bundles, c.Path):
			var keep bool
			body, keep, err = m.ownBundle(ctx, get.Body, dstID, c.Path, rt)
			if err == nil && !keep {
				get.Body.Close()
				theirs++
				continue
			}
		}
		if err != nil {
			get.Body.Close()
			return copied, removed, "", fmt.Errorf("%s: %w", c.Path, err)
		}
		put, err := m.Dst.Do(ctx, "PUT", "/containers/"+dstID+"/archive", url.Values{"path": {path.Dir(c.Path)}, "noOverwriteDirNonDir": {"1"}}, body, "application/x-tar")
		get.Body.Close()
		if err != nil {
			return copied, removed, "", fmt.Errorf("%s: %w", c.Path, err)
		}
		put.Body.Close()
		copied++
	}
	if len(gone) > 0 {
		if err := m.Sink.RemovePaths(ctx, dstID, gone); err != nil {
			return copied, removed, "", fmt.Errorf("remove %d paths: %w", len(gone), err)
		}
		removed = len(gone)
	}
	if theirs > 0 {
		note = fmt.Sprintf("%d files the source's runtime puts in each container (its trust root) left out", theirs)
	}
	return copied, removed, note, nil
}

var (
	trustBundles = []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt", "/etc/ssl/cert.pem",
		"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem", "/etc/ssl/ca-bundle.pem"}
	trustDirs = []string{"/usr/local/share/ca-certificates", "/etc/pki/ca-trust/source/anchors", "/etc/ca-certificates/trust-source/anchors", "/etc/ssl/certs"}
)

func isBundle(p string) bool { return slices.Contains(trustBundles, p) }

func trustPath(p string) bool {
	if isBundle(p) {
		return true
	}
	for _, d := range trustDirs {
		if p == d || strings.HasPrefix(p, d+"/") {
			return true
		}
	}
	return false
}

func (m *Migration) runtimeFiles(ctx context.Context, image string) (map[string][]byte, error) {
	m.mu.Lock()
	rt, done := m.runtime[image]
	m.mu.Unlock()
	if done {
		return rt, nil
	}
	arch := map[string]string{"aarch64": "arm64", "arm64": "arm64", "x86_64": "amd64", "amd64": "amd64"}[str(m.srcInfo["Architecture"])]
	bin, err := m.Opt.Readers(arch)
	if err != nil {
		return nil, err
	}
	var im Obj
	if err := m.Src.GetJSON(ctx, "/images/"+url.PathEscape(image)+"/json", nil, &im); err != nil {
		return nil, err
	}
	var tmpfs []Obj
	for v := range obj(obj(im["Config"])["Volumes"]) {
		tmpfs = append(tmpfs, Obj{"Type": "tmpfs", "Target": v})
	}
	name := m.readerPrefix() + randHex(6)
	if err := m.Record.edit(func() { m.Record.Readers = add(m.Record.Readers, name) }); err != nil {
		return nil, err
	}
	defer m.removeReader(name, "")
	body := Obj{
		"Image": image, "Entrypoint": []string{"/fev-migrate-reader"}, "Cmd": []string{"probe", "/"},
		"User": "0:0", "WorkingDir": "/", "NetworkDisabled": true,
		"Labels":     Obj{ReaderLabel: "reader", HomeLabel: m.Opt.Home},
		"HostConfig": Obj{"NetworkMode": "none", "LogConfig": Obj{"Type": "none"}, "Mounts": tmpfs},
	}
	if err := m.Src.PostJSON(ctx, "/containers/create", url.Values{"name": {name}}, body, nil); err != nil {
		return nil, err
	}
	put, err := m.Src.Do(ctx, "PUT", "/containers/"+name+"/archive", url.Values{"path": {"/"}}, readerTar(bin), "application/x-tar")
	if err != nil {
		return nil, err
	}
	put.Body.Close()
	if err := m.Src.PostJSON(ctx, "/containers/"+name+"/start", nil, nil, nil); err != nil {
		return nil, err
	}
	if err := m.Src.PostJSON(ctx, "/containers/"+name+"/wait", nil, nil, nil); err != nil {
		return nil, err
	}
	var ch []struct {
		Path string
		Kind int
	}
	if err := m.Src.GetJSON(ctx, "/containers/"+name+"/changes", nil, &ch); err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for _, c := range ch {
		if c.Kind != 1 || c.Path == "/fev-migrate-reader" || len(out) >= 64 {
			continue
		}
		get, err := m.Src.Do(ctx, "GET", "/containers/"+name+"/archive", url.Values{"path": {c.Path}}, nil, "")
		if err != nil {
			continue
		}
		h, data, err := entryOf(get.Body, 1<<20)
		get.Body.Close()
		switch {
		case err != nil:
		case h.Typeflag == tar.TypeDir:
			out[c.Path+"/"] = []byte{}
		default:
			out[c.Path] = fileValue(h, data)
		}
	}
	m.mu.Lock()
	if m.runtime == nil {
		m.runtime = map[string]map[string][]byte{}
	}
	m.runtime[image] = out
	m.mu.Unlock()
	return out, nil
}

func (m *Migration) removeReader(name, loaded string) {
	rctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := m.Src.Delete(rctx, "/containers/"+name, url.Values{"force": {"1"}, "v": {"0"}})
	if err != nil && !IsNotFound(err) {
		m.warn("the reader container %s on the source: %v (the next migration from it removes it)", name, err)
		return
	}
	m.Record.edit(func() { m.Record.Readers = drop(m.Record.Readers, name) })
	if loaded != "" {
		if err := m.Src.Delete(rctx, "/images/"+url.PathEscape(loaded), url.Values{"force": {"1"}}); err != nil && !IsNotFound(err) {
			m.warn("the reader's image %s on the source: %v (the next migration from it removes it)", loaded, err)
			return
		}
		m.Record.edit(func() { m.Record.ReaderImages = drop(m.Record.ReaderImages, loaded) })
	}
}

func entryOf(r io.Reader, limit int64) (*tar.Header, []byte, error) {
	tr := tar.NewReader(r)
	h, err := tr.Next()
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(io.LimitReader(tr, limit))
	return h, data, err
}

func fileValue(h *tar.Header, data []byte) []byte {
	if h.Typeflag == tar.TypeSymlink {
		return []byte("\x00link\x00" + h.Linkname)
	}
	return data
}

func (m *Migration) sameFile(ctx context.Context, id, p string, probe []byte) (bool, error) {
	get, err := m.Src.Do(ctx, "GET", "/containers/"+id+"/archive", url.Values{"path": {p}}, nil, "")
	if err != nil {
		return false, err
	}
	defer get.Body.Close()
	h, data, err := entryOf(get.Body, 1<<20)
	if err != nil {
		return false, err
	}
	return h.Typeflag != tar.TypeDir && bytes.Equal(fileValue(h, data), probe), nil
}

func firstEntry(r io.Reader) (io.Reader, error) {
	tr := tar.NewReader(r)
	h, err := tr.Next()
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := tw.WriteHeader(h); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return &b, nil
}

func (m *Migration) ownBundle(ctx context.Context, r io.Reader, dstID, p string, rt map[string][]byte) (io.Reader, bool, error) {
	h, data, err := entryOf(r, 64<<20)
	if err != nil {
		return nil, false, err
	}
	for again := true; again; {
		again = false
		for k, v := range rt {
			if len(v) == 0 || !trustPath(k) {
				continue
			}
			for _, tail := range [][]byte{append([]byte("\n"), v...), v} {
				if bytes.HasSuffix(data, tail) {
					data, again = data[:len(data)-len(tail)], true
					break
				}
			}
		}
	}
	var image []byte
	if get, err := m.Dst.Do(ctx, "GET", "/containers/"+dstID+"/archive", url.Values{"path": {p}}, nil, ""); err == nil {
		_, image, _ = entryOf(get.Body, 64<<20)
		get.Body.Close()
	}
	if bytes.Equal(data, image) {
		return nil, false, nil
	}
	h.Size = int64(len(data))
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := tw.WriteHeader(h); err != nil {
		return nil, false, err
	}
	tw.Write(data)
	if err := tw.Close(); err != nil {
		return nil, false, err
	}
	return &b, true, nil
}

func (m *Migration) start(ctx context.Context) {
	m.phase(api.MigratePhaseStart, "")
	running := map[string]bool{}
	m.mu.Lock()
	for _, n := range m.res.Running {
		running[n] = true
	}
	m.mu.Unlock()
	for _, id := range m.plan.order {
		c := m.plan.containers[id]
		name := strings.TrimPrefix(str(c["Name"]), "/")
		nid := m.newID[id]
		if !running[name] || nid == "" {
			continue
		}
		m.phase(api.MigratePhaseStart, name)
		notStarted := func(why string) {
			m.mu.Lock()
			m.res.NotStarted = append(m.res.NotStarted, api.MigrateItem{Kind: "container", Name: name, Action: api.MigrateSkipped, Reason: why})
			m.mu.Unlock()
		}
		err := m.Dst.PostJSON(ctx, "/containers/"+nid+"/start", nil, nil, nil)
		if err != nil && !IsNotModified(err) {
			notStarted(err.Error())
			continue
		}
		if m.Hooks.PortConflict != nil {
			if who, ok := m.Hooks.PortConflict(ctx, nid); ok {
				m.Dst.PostJSON(ctx, "/containers/"+nid+"/stop", nil, nil, nil)
				notStarted(who)
				continue
			}
		}
		m.mu.Lock()
		m.res.Started = append(m.res.Started, name)
		m.mu.Unlock()
	}
}
