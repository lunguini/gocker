# Docker Engine mode

In `hybrid` and `shared` isolation, gocker can run Docker Engine itself in one Apple Container VM. The `docker` CLI,
Compose, Buildx, Testcontainers and other clients then talk to the real thing.

```yaml
# ~/.gocker/config.yaml
isolation: shared
sharedVM:
  engine: docker        # new setups; "nerdctl" is the original implementation
  cpus: 4
  memory: 8G
  workspaceDirs: [/Users/me]   # folders containers may mount; default: your home folder
  publish: localhost    # or "all": publish ports on every network interface
```

`gocker setup` writes this for new installations and offers to switch existing ones. Images and volumes of the nerdctl VM
are not copied; setting `engine: nerdctl` brings them back.

## How it works

```
docker, compose, SDKs ──> ~/.gocker/gocker.sock ──> gocker daemon ══ link ══> vmagent ──> dockerd
localhost:8080 ─────────────────────────────────────────┘                        (VM)
```

- **VM.** Docker's own `docker:dind` image, pinned by digest. Images, containers and volumes are on a separate volume
  (`gocker-engine-data`), so the VM itself can be replaced at any time without losing them.
- **Link.** One `container exec -i` process carries everything as multiplexed streams. It uses neither the VM's network card,
  which stalls under heavy parallel load, nor `--publish-socket`, which can hang the whole VM (apple/container#2575).
- **vmagent.** A small helper, embedded in the gocker binary and mounted read-only. It restarts dockerd if it dies and resets
  the network card if it stalls.
- **Daemon.** Passes Docker's API through and changes only what the VM boundary requires. It starts with the first command,
  notices a VM that crashed or hangs, and restarts it.

## What to expect

| | |
|---|---|
| Ports | `-p 8080:80` listens on `localhost`. Use `-p 0.0.0.0:8080:80` or `publish: all` to reach it from other machines |
| `--network host` | The network is the VM's. TCP ports, and UDP ports below 32768, that the container listens on appear on the Mac's `localhost` within a second or two |
| Bind mounts | Folders in `workspaceDirs`, `/tmp` and `/var/folders`, at the same path. Others are refused with a message |
| The Mac from a container | `host.docker.internal`, including services that listen on localhost only |
| SSH agent | Mount `/run/host-services/ssh-auth.sock`, as with Docker Desktop |
| Docker socket in a container | `-v /var/run/docker.sock:/var/run/docker.sock` |
| Reload on change | Programs that watch bind-mounted files are told about changes made on the Mac, as a change of attributes. `sharedVM.fileEvents: false` turns it off |
| amd64 images | `--platform linux/amd64`, through Rosetta (`softwareupdate --install-rosetta`) |
| No `docker` CLI on the Mac | `gocker <command>` uses the one in the VM |
| Engine settings | `~/.gocker/daemon.json` (Docker's format), then `gocker daemon restart --vm` |

## Commands

```bash
gocker daemon status             # daemon, VM, socket
gocker daemon restart            # restart the daemon; containers keep running
gocker daemon restart --vm       # restart the VM, which applies changed settings
gocker daemon stop               # stop containers, VM and daemon
gocker daemon autostart on       # start at login
gocker daemon vm logs            # messages of Docker Engine
gocker daemon vm shell           # a shell in the VM
gocker daemon vm rm              # delete the VM and all its data (asks first)
gocker daemon vm rm --keep-data  # replace a broken VM
```

The daemon's log is `~/.gocker/daemon.log`.

## Testing changes

```bash
make acceptance   # drives the real docker CLI through a separate test VM
make resilience   # kills and freezes that VM and checks that everything comes back
```

Both use their own profile (`sharedVM.profile`), never the VM with your containers.

Docker is a trademark of Docker, Inc. gocker is not affiliated with or endorsed by Docker. The engine image is downloaded from
Docker Hub and contains its own licence notices.
