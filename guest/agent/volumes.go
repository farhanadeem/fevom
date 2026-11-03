package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path"
	"regexp"
	"strings"

	api "fev/proto/agent"
	"fev/proto/jsonrpc"

	"fev/guest/internal/logbuf"
)

var ErrNoVolume = errors.New("no such volume")

type Volumes interface {
	VolumeClone(ctx context.Context, name, newName string) (*api.VolumeInfo, error)
	VolumeExportable(ctx context.Context, name string) error
	VolumeExport(ctx context.Context, name string, w io.Writer, progress Progress) (int64, error)
	VolumeImportable(ctx context.Context, p api.VolumeImportParams) error
	VolumeImport(ctx context.Context, p api.VolumeImportParams, r io.Reader, progress Progress) (*api.VolumeInfo, error)
}

type ContainerFiles interface {
	ContainerRemove(ctx context.Context, p api.ContainerRemoveParams) (*api.ContainerRemoved, error)
}

var containerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *Server) handleVolumes(ctx context.Context, c *jsonrpc.Conn, method string, params json.RawMessage, st *connState) (any, bool, error) {
	switch method {
	case api.MethodVolumeClone, api.MethodVolumeExport, api.MethodVolumeImport:
	case api.MethodEngineContainerRemove:
		p, err := jsonrpc.Bind[api.ContainerRemoveParams](params)
		if err != nil {
			return nil, true, err
		}
		if !containerID.MatchString(p.Container) {
			return nil, true, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "%q is not a container's full ID", p.Container)
		}
		for _, q := range p.Paths {
			if !strings.HasPrefix(q, "/") || path.Clean(q) == "/" {
				return nil, true, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "%q is not a path in the container below its root", q)
			}
		}
		cf, ok := s.Sys.(ContainerFiles)
		if !ok {
			return nil, true, failed(ErrNotImplemented)
		}
		st.mu.Lock()
		client := st.client
		st.mu.Unlock()
		s.Log.Logf(logbuf.Info, "agent: container %s: %d paths removed, asked for by %q", p.Container[:12], len(p.Paths), client)
		r, err := cf.ContainerRemove(ctx, p)
		return r, true, failed(err)
	default:
		return nil, false, nil
	}
	vs, ok := s.Sys.(Volumes)
	if !ok {
		return nil, true, failed(ErrNotImplemented)
	}
	name := func(n string) error {
		if err := api.CheckVolumeName(n); err != nil {
			return jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "%v", err)
		}
		return nil
	}
	st.mu.Lock()
	client := st.client
	st.mu.Unlock()
	switch method {
	case api.MethodVolumeClone:
		p, err := jsonrpc.Bind[api.VolumeCloneParams](params)
		if err != nil {
			return nil, true, err
		}
		if err := name(p.Name); err != nil {
			return nil, true, err
		}
		if err := name(p.NewName); err != nil {
			return nil, true, err
		}
		s.Log.Logf(logbuf.Info, "agent: volume %s: clone to %s asked for by %q", p.Name, p.NewName, client)
		i, err := vs.VolumeClone(ctx, p.Name, p.NewName)
		return i, true, failed(err)
	case api.MethodVolumeExport:
		p, err := jsonrpc.Bind[api.VolumeNameParams](params)
		if err != nil {
			return nil, true, err
		}
		if err := name(p.Name); err != nil {
			return nil, true, err
		}
		if err := vs.VolumeExportable(ctx, p.Name); err != nil {
			return nil, true, failed(err)
		}
		s.Log.Logf(logbuf.Info, "agent: volume %s: export asked for by %q", p.Name, client)
		op, err := s.startOperation(ctx, c, method, true, func(ctx context.Context, op *operation) (any, error) {
			conn, err := op.stream()
			if err != nil {
				return nil, err
			}
			n, err := vs.VolumeExport(ctx, p.Name, conn, op.progress)
			if err != nil {
				return nil, err
			}
			op.progress(api.PhaseArchive, n, n)
			return api.VolumeExported{Bytes: n}, nil
		})
		return op, true, failed(err)
	default:
		p, err := jsonrpc.Bind[api.VolumeImportParams](params)
		if err != nil {
			return nil, true, err
		}
		if err := name(p.Name); err != nil {
			return nil, true, err
		}
		switch p.Layout {
		case "", api.VolumeLayoutData:
			if p.Labels != nil || p.Into {
				return nil, true, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "labels and into go with the %q layout: a volume archive's config names its own", api.VolumeLayoutRoot)
			}
		case api.VolumeLayoutRoot:
		default:
			return nil, true, jsonrpc.Errorf(jsonrpc.CodeInvalidParams, "layout %q: %q or %q", p.Layout, api.VolumeLayoutData, api.VolumeLayoutRoot)
		}
		if err := vs.VolumeImportable(ctx, p); err != nil {
			return nil, true, failed(err)
		}
		s.Log.Logf(logbuf.Info, "agent: volume %s: import (layout %q, into %v) asked for by %q", p.Name, p.Layout, p.Into, client)
		op, err := s.startOperation(ctx, c, method, true, func(ctx context.Context, op *operation) (any, error) {
			conn, err := op.stream()
			if err != nil {
				return nil, err
			}
			return vs.VolumeImport(ctx, p, &readToEnd{conn: conn, op: op}, op.progress)
		})
		return op, true, failed(err)
	}
}
