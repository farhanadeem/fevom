package migrate

import (
	"sort"
	"strings"
)

type translation struct {
	body     Obj
	platform string
	notes    []string
}

func translate(c Obj, srcInfo Obj, newID map[string]string, image, mark string) translation {
	var t translation
	id := str(c["Id"])
	cfg := clone(obj(c["Config"]))
	hc := clone(obj(c["HostConfig"]))
	nm := str(hc["NetworkMode"])
	if (len(id) >= 12 && str(cfg["Hostname"]) == id[:12]) || strings.HasPrefix(nm, "container:") ||
		(nm == "host" && str(cfg["Hostname"]) == str(srcInfo["Name"])) {
		delete(cfg, "Hostname")
		if strings.HasPrefix(nm, "container:") {
			delete(cfg, "Domainname")
		}
	}
	labels := obj(cfg["Labels"])
	l := Obj{}
	for k, v := range labels {
		l[k] = v
	}
	l[MarkLabel] = mark
	cfg["Labels"] = l
	cfg["Image"] = image
	if rt := str(hc["Runtime"]); rt != "" && rt == str(srcInfo["DefaultRuntime"]) {
		delete(hc, "Runtime")
		if rt != "runc" {
			t.notes = append(t.notes, "runtime "+rt+" left to fev's default")
		}
	}
	delete(hc, "ContainerIDFile")
	if nm == "podman" {
		hc["NetworkMode"] = "bridge"
	}
	byID := func(old string) (string, bool) {
		for o, n := range newID {
			if o == old || (len(old) >= 12 && strings.HasPrefix(o, old)) {
				return n, true
			}
		}
		return "", false
	}
	for _, k := range []string{"NetworkMode", "PidMode", "IpcMode"} {
		if old, ok := strings.CutPrefix(str(hc[k]), "container:"); ok {
			if n, ok := byID(old); ok {
				hc[k] = "container:" + n
			}
		}
	}
	if vf := strs(hc["VolumesFrom"]); len(vf) > 0 {
		out := make([]any, 0, len(vf))
		for _, v := range vf {
			ref, mode, _ := strings.Cut(v, ":")
			if n, ok := byID(ref); ok {
				v = n
				if mode != "" {
					v += ":" + mode
				}
			}
			out = append(out, v)
		}
		hc["VolumesFrom"] = out
	}
	if links := strs(hc["Links"]); len(links) > 0 {
		var out []any
		for _, ln := range links {
			p := strings.SplitN(ln, ":", 2)
			if len(p) == 2 {
				out = append(out, strings.TrimPrefix(p[0], "/")+":"+p[1][strings.LastIndex(p[1], "/")+1:])
			}
		}
		hc["Links"] = out
	}
	body := cfg
	body["HostConfig"] = hc
	if nm := str(hc["NetworkMode"]); !strings.HasPrefix(nm, "container:") && nm != "host" && nm != "none" {
		eps := Obj{}
		nets := obj(obj(c["NetworkSettings"])["Networks"])
		names := make([]string, 0, len(nets))
		for n := range nets {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, name := range names {
			e := obj(nets[name])
			to := name
			if name == "podman" {
				to = "bridge"
			}
			ne := Obj{}
			var aliases []any
			for _, a := range strs(e["Aliases"]) {
				if len(id) < 12 || a != id[:12] {
					aliases = append(aliases, a)
				}
			}
			if aliases != nil {
				ne["Aliases"] = aliases
			}
			for _, k := range []string{"IPAMConfig", "DriverOpts"} {
				if v := obj(e[k]); len(v) > 0 {
					ne[k] = v
				}
			}
			if l := strs(e["Links"]); len(l) > 0 {
				ne["Links"] = e["Links"]
			}
			if v := num(e["GwPriority"]); v != 0 {
				ne["GwPriority"] = v
			}
			if mac := str(e["MacAddress"]); mac != "" {
				ne["MacAddress"] = mac
			}
			if to == "bridge" {
				delete(ne, "Aliases")
			}
			eps[to] = ne
		}
		body["NetworkingConfig"] = Obj{"EndpointsConfig": eps}
	}
	if p := obj(obj(c["ImageManifestDescriptor"])["platform"]); p != nil {
		t.platform = str(p["os"]) + "/" + str(p["architecture"])
		if v := str(p["variant"]); v != "" {
			t.platform += "/" + v
		}
	}
	t.body = body
	return t
}

func containerDeps(c Obj, ref func(string) string) []string {
	hc := obj(c["HostConfig"])
	var d []string
	for _, k := range []string{"NetworkMode", "PidMode", "IpcMode"} {
		if v, ok := strings.CutPrefix(str(hc[k]), "container:"); ok {
			d = append(d, ref(v))
		}
	}
	for _, v := range strs(hc["VolumesFrom"]) {
		d = append(d, ref(strings.SplitN(v, ":", 2)[0]))
	}
	for _, l := range strs(hc["Links"]) {
		d = append(d, ref(strings.TrimPrefix(strings.SplitN(l, ":", 2)[0], "/")))
	}
	return d
}

func dependencyOrder(insp map[string]Obj, ids []string) []string {
	byName := map[string]string{}
	for id, c := range insp {
		byName[strings.TrimPrefix(str(c["Name"]), "/")] = id
	}
	ref := func(s string) string {
		if id, ok := byName[s]; ok {
			return id
		}
		for id := range insp {
			if len(s) >= 12 && strings.HasPrefix(id, s) {
				return id
			}
		}
		return ""
	}
	var out []string
	seen := map[string]bool{}
	var visit func(id string)
	visit = func(id string) {
		if id == "" || seen[id] || insp[id] == nil {
			return
		}
		seen[id] = true
		for _, d := range containerDeps(insp[id], ref) {
			visit(d)
		}
		out = append(out, id)
	}
	for _, id := range ids {
		visit(id)
	}
	return out
}
