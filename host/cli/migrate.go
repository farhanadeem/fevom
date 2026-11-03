package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	api "fev/proto/daemon"
)

func (a *app) migrateCmd() *cobra.Command {
	var from string
	var only []string
	var all, containers, images, volumes, force, start, noPause, dryRun, yes, list, stopSource bool
	cmd := &cobra.Command{
		Use:   "migrate [flags]",
		Short: "Copy containers, volumes, images and networks from another Docker engine",
		Long: `Copy containers, volumes, images and networks into fev from another Docker
engine on this Mac: Docker Desktop, Colima, Rancher Desktop, Podman, or any
engine on a Docker API socket. The source is read, not changed: each volume
is read by a short-lived container on it, and the containers that use a
volume are paused while it is read (--no-pause does not pause them).

The source is the one engine found that holds anything, or --from's: an
engine's ID, its socket, or a Docker context's name (--list shows them).
A stopped Docker Desktop, Colima, Rancher Desktop or Podman is started
after asking (-y starts it), and --stop-source stops it again once copied.
Containers are made stopped; --start starts the ones that ran on the
source once their ports are free on the Mac.

What fev has by the same name is left as it is. A migration run again
copies only what is missing; -f copies again what an earlier migration
from the same source made.`,
		Args: args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			p := api.MigrateParams{Source: from, Only: only, All: all, Force: force, Start: start, NoPause: noPause, DryRun: dryRun}
			if !(containers && images && volumes) {
				for k, on := range map[string]bool{"containers": containers, "images": images, "volumes": volumes, "networks": containers} {
					if on {
						p.Kinds = append(p.Kinds, k)
					}
				}
				sort.Strings(p.Kinds)
				if len(p.Kinds) == 0 {
					return usagef("migrate: -c, -i and -v are all false: nothing to copy")
				}
			}
			return a.withDaemon(ctx, false, func(c *api.Client) error {
				if list {
					return a.migrateList(ctx, c)
				}
				src, err := a.migrateSource(ctx, c, from)
				if err != nil {
					return err
				}
				if stopSource {
					end, err := a.follow(ctx, c, "stop "+sourceName(src), func() (*api.Operation, error) { return c.StopMigrateSource(ctx, src.Socket) })
					if err != nil {
						return err
					}
					return ended("stop "+sourceName(src), end)
				}
				if src.State == api.SourceStopped {
					if err := a.migrateStart(ctx, c, src, yes); err != nil {
						return err
					}
				}
				p.Source = src.Socket
				return a.migrate(ctx, c, p)
			})
		},
	}
	f := cmd.Flags()
	f.StringVar(&from, "from", "", "the source: an engine's ID, its socket or a Docker context")
	f.StringArrayVar(&only, "only", nil, "copy only the objects whose name matches this pattern (repeat for more); a container's image, network and volumes come with it")
	f.BoolVarP(&all, "all", "a", false, "lift the filters: Docker Desktop's extensions, Kubernetes' containers, unused untagged images")
	f.BoolVarP(&containers, "containers", "c", true, "copy containers (and the networks they use)")
	f.BoolVarP(&images, "images", "i", true, "copy images")
	f.BoolVarP(&volumes, "volumes", "v", true, "copy volumes")
	f.BoolVarP(&force, "force", "f", false, "copy again what an earlier migration from this source made")
	f.BoolVar(&start, "start", false, "start the containers that ran on the source")
	f.BoolVar(&noPause, "no-pause", false, "read volumes without pausing the containers that use them")
	f.BoolVar(&dryRun, "dry-run", false, "say what would be copied, and copy nothing")
	f.BoolVarP(&yes, "yes", "y", false, "start a stopped source without asking")
	f.BoolVar(&list, "list", false, "list the engines found, and copy nothing")
	f.BoolVar(&stopSource, "stop-source", false, "stop the source again, when fev started it for a copy, and copy nothing")
	return cmd
}

func sourceName(s api.MigrateSource) string {
	switch {
	case s.OperatingSystem != "":
		return s.OperatingSystem
	case s.Kind != api.SourceOther:
		return s.Kind
	}
	return s.Socket
}

func (a *app) migrateList(ctx context.Context, c *api.Client) error {
	sources, err := c.MigrateSources(ctx)
	if err != nil {
		return err
	}
	return a.emit(api.MigrateSources{Sources: sources}, func(w io.Writer) {
		var rows [][]string
		for _, s := range sources {
			n := func(v int) string {
				if s.State != api.SourceRunning {
					return "-"
				}
				return strconv.Itoa(v)
			}
			state := s.State
			if s.CanStart {
				state += " (fev can start it)"
			}
			rows = append(rows, []string{sourceName(s), state, n(s.Containers), n(s.Images), n(s.Volumes), strings.TrimPrefix(s.Socket, "unix://")})
		}
		table(w, []string{"SOURCE", "STATE", "CONTAINERS", "IMAGES", "VOLUMES", "SOCKET"}, rows)
	})
}

func (a *app) migrateSource(ctx context.Context, c *api.Client, from string) (api.MigrateSource, error) {
	sources, err := c.MigrateSources(ctx)
	if err != nil {
		return api.MigrateSource{}, err
	}
	if from != "" {
		var kind []api.MigrateSource
		for _, s := range sources {
			if s.ID == from || s.Socket == from || strings.TrimPrefix(s.Socket, "unix://") == from {
				return s, nil
			}
			for _, h := range s.Found {
				if h == "context "+from {
					return s, nil
				}
			}
			if s.Kind == from {
				kind = append(kind, s)
			}
		}
		if len(kind) == 0 {
			return api.MigrateSource{Socket: from, State: api.SourceRunning}, nil
		}
		if one, ok := oneOfKind(kind); ok {
			return one, nil
		}
		var socks []string
		for _, s := range kind {
			socks = append(socks, strings.TrimPrefix(s.Socket, "unix://"))
		}
		return api.MigrateSource{}, usagef("migrate: %s names more than one source; name one by its socket: %s", from, strings.Join(socks, ", "))
	}
	var some []api.MigrateSource
	for _, s := range sources {
		if (s.State == api.SourceRunning && s.Containers+s.Images+s.Volumes > 0) || (s.State == api.SourceStopped && s.CanStart) {
			some = append(some, s)
		}
	}
	switch len(some) {
	case 0:
		if len(sources) > 0 {
			return api.MigrateSource{}, failf(ExitFailed, "migrate: the engines found hold nothing to copy (fev docker migrate --list)")
		}
		return api.MigrateSource{}, failf(ExitFailed, "migrate: no other Docker engine found in the Docker contexts, DOCKER_HOST, /var/run/docker.sock or the default sockets: name one with --from")
	case 1:
		return some[0], nil
	}
	var names []string
	for _, s := range some {
		names = append(names, s.Socket)
	}
	if !isTerminal(a.Stdin) {
		return api.MigrateSource{}, usagef("migrate: more than one source holds something; name one with --from: %s", strings.Join(names, ", "))
	}
	for i, s := range some {
		fmt.Fprintf(a.Stderr, "%d. %s, %s, %d containers, %d images, %d volumes (%s)\n", i+1, sourceName(s), s.State, s.Containers, s.Images, s.Volumes, strings.TrimPrefix(s.Socket, "unix://"))
	}
	fmt.Fprintf(a.Stderr, "Copy from which? [1-%d] ", len(some))
	line, _ := bufio.NewReader(a.Stdin).ReadString('\n')
	n, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || n < 1 || n > len(some) {
		return api.MigrateSource{}, failf(ExitFailed, "migrate: no source chosen")
	}
	return some[n-1], nil
}

func oneOfKind(sources []api.MigrateSource) (api.MigrateSource, bool) {
	if len(sources) == 1 {
		return sources[0], true
	}
	var running []api.MigrateSource
	for _, s := range sources {
		if s.State == api.SourceRunning {
			running = append(running, s)
		}
	}
	if len(running) == 1 {
		return running[0], true
	}
	return api.MigrateSource{}, false
}

func (a *app) migrateStart(ctx context.Context, c *api.Client, s api.MigrateSource, yes bool) error {
	if !s.CanStart {
		return failf(ExitFailed, "migrate: the engine at %s is not running, and fev does not know how to start it: start it, then copy", strings.TrimPrefix(s.Socket, "unix://"))
	}
	if !yes {
		ok, err := a.confirm(fmt.Sprintf("%s is not running. Start it?", sourceName(s)), "-y")
		if err != nil {
			return err
		}
		if !ok {
			return failf(ExitFailed, "migrate: %s is not running", sourceName(s))
		}
	}
	end, err := a.follow(ctx, c, "start "+sourceName(s), func() (*api.Operation, error) { return c.StartMigrateSource(ctx, s.Socket) })
	if err != nil {
		return err
	}
	return ended("start "+sourceName(s), end)
}

func (a *app) migrate(ctx context.Context, c *api.Client, p api.MigrateParams) error {
	text := !a.quiet && !a.json()
	if text && p.DryRun {
		fmt.Fprintln(a.Stdout, "dry run: nothing is copied")
	}
	var moved func(api.Operation)
	errFile, _ := a.Stderr.(*os.File)
	live := text && errFile != nil && isTerminal(errFile)
	shown := false
	clear := func() {
		if shown {
			fmt.Fprint(a.Stderr, "\r\033[K")
			shown = false
		}
	}
	if text {
		moved = func(op api.Operation) {
			if len(op.Item) > 0 {
				var it api.MigrateItem
				if json.Unmarshal(op.Item, &it) == nil {
					clear()
					fmt.Fprintln(a.Stdout, migrateLine(it, p.DryRun))
				}
				return
			}
			if live && op.Note != "" {
				line := op.Phase + ": " + op.Note
				if op.DoneBytes > 0 {
					line += "  " + bytesText(op.DoneBytes)
					if op.TotalBytes > op.DoneBytes {
						line += " of " + bytesText(op.TotalBytes)
					}
				}
				fmt.Fprintf(a.Stderr, "\r\033[K%s", clip(line, 100))
				shown = true
			}
		}
	}
	end, err := a.followWith(ctx, c, "migrate", moved, func() (*api.Operation, error) { return c.DockerMigrate(ctx, p) })
	clear()
	if err != nil {
		return err
	}
	if err := ended("migrate", end); err != nil {
		return err
	}
	var r api.MigrateResult
	if err := json.Unmarshal(end.Result, &r); err != nil {
		return fmt.Errorf("migrate: the result: %w", err)
	}
	if err := a.emit(r, func(w io.Writer) { migrateSummary(w, &r, p) }); err != nil {
		return err
	}
	if r.Failed > 0 {
		return &exit{code: ExitFailed, err: fmt.Errorf("migrate: %d failed", r.Failed), silent: !a.json()}
	}
	return nil
}

func migrateLine(it api.MigrateItem, dry bool) string {
	action := it.Action
	if dry && action == api.MigrateCopy {
		action = "to copy"
	}
	line := fmt.Sprintf("%-9s  %-7s  %s", it.Kind, action, it.Name)
	var more []string
	if it.Bytes > 0 && !dry {
		more = append(more, bytesText(it.Bytes))
	}
	if it.MS > 0 && it.Bytes > 0 {
		more = append(more, fmt.Sprintf("%.1f s", float64(it.MS)/1000))
	}
	if it.Reason != "" {
		more = append(more, it.Reason)
	}
	if len(more) > 0 {
		line += "  (" + strings.Join(more, ", ") + ")"
	}
	return line
}

func migrateSummary(w io.Writer, r *api.MigrateResult, p api.MigrateParams) {
	verb := "copied"
	if r.DryRun {
		verb = "to copy"
	}
	fmt.Fprintf(w, "%s %d, present %d, skipped %d, failed %d\n", verb, r.Copied, r.Present, r.Skipped, r.Failed)
	for _, wr := range r.Warnings {
		fmt.Fprintf(w, "warning: %s\n", wr)
	}
	if len(r.Started) > 0 {
		fmt.Fprintf(w, "started: %s\n", strings.Join(r.Started, ", "))
	}
	for _, ns := range r.NotStarted {
		fmt.Fprintf(w, "not started: %s: %s\n", ns.Name, ns.Reason)
	}
	if !p.Start && !r.DryRun && len(r.Running) > 0 {
		fmt.Fprintf(w, "ran on the source, made stopped: %s (--start starts them)\n", strings.Join(r.Running, ", "))
	}
	if r.SourceStarted {
		fmt.Fprintf(w, "fev started %s for the copy; it is left running (fev docker migrate --stop-source stops it)\n", sourceName(r.Source))
	}
}
