# Copying Docker data from another engine

Fevom copies containers, images, volumes and networks from another Docker engine on your Mac:
Docker Desktop, Colima, Rancher Desktop (with moby), Podman, or any engine you reach through a
socket. Use **File > Copy Docker Data…** in Fevom, or in a terminal:

```sh
fev docker migrate --list          # the engines found, their state and what they hold
fev docker migrate                 # copy from the one engine that holds anything
fev docker migrate --from colima   # name it: an engine's ID, its socket, or a Docker context
fev docker migrate --dry-run       # what would be copied, copying nothing
```

The copy runs in fev, so closing the terminal or the window does not stop it; Ctrl-C or **Stop**
does, and leaves nothing half copied. A stopped Docker Desktop, Colima, Rancher Desktop or
Podman is started after you agree (`-y` agrees). Choose what to copy with `-c`, `-i` and `-v`
(containers, images, volumes, each on by default), or `--only NAME` (a pattern; repeat it).

What is copied:

- **Images** with every tag, each platform the engine holds.
- **Volumes** with their files, owners, permissions, times, extended attributes (`trusted.*`
  too, where the engine lets the reader have `CAP_SYS_ADMIN`; fev says when it does not), ACLs
  and file capabilities, links and holes. Each is read by a short-lived container on the other engine;
  the containers that use a volume are paused while it is read (`--no-pause` reads it while they
  run, which may not give a consistent copy of a database).
- **Containers** with their settings, their own changed files and their anonymous volumes.
  Files the other engine adds to every container it starts (such as its own certificate in the
  container's trust store) are left out. They
  are made stopped; `--start` starts the ones that were running, each once its ports are free on
  the Mac. A container whose port is still held (by the other engine, say) is left stopped and
  named.
- **Networks** with their settings; one whose subnet fev already uses gets another, and fixed
  addresses on it are not kept.

The other engine is not changed: fev's short-lived containers on it are removed after, and the
containers it paused are unpaused, even after a crash. What fev already has by the same name is
left as it is and named. Run it again to copy only what is new; `-f` copies again what an
earlier copy from the same engine made, including a container made again under its name and a
tag moved to another image there. `--stop-source` stops an engine fev started for the copy. Docker Desktop's extensions, Kubernetes' containers and untagged images
nothing uses are left out unless you pass `-a`. Swarm services, plugins, the build cache and
the engine's own settings (`fev config docker` sets fev's) are not copied.

Archives made elsewhere are imported too: `fev docker volume import FILE` takes another
product's volume archive, or a plain tar of a volume's files (`-n NAME`), as it is or
compressed with gzip or zstd, and `fev import FILE` takes another product's machine export.
