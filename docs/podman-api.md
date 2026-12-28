# Podman's API, and how baryon uses it

*Status: implemented (`internal/podman`) against the shapes below, tested against a fake that speaks them and, in CI, against a real Podman
6.2.1, rootful and rootless (`.github/workflows/podman.yml`). Where the real one disagrees, this note is wrong, and is corrected.*

baryon runs containers on Podman and on nothing else, and builds on Podman's own model. This note is what was learned from
Podman's source (the tag `v6.2.1`, read file by file) before the client was moved from Podman's Docker-compatible endpoints to its
native ones (the *libpod* tree). It was written from the source and then run against a real Podman, which corrected it (see the section on what a real Podman confirmed).

## Versions

| Where | Podman | Source |
|---|---|---|
| quarkos (`fedora-bootc:45`) | **6.2.1** | `podman.spec` of Fedora's `f45` branch |
| Fedora 44 | 5.8.11 | `f44` branch: **not supported** |
| Ubuntu 24.04 (GitHub's runners) | 4.9.x | **not supported** |
| latest upstream (2026-11-24) | 6.2.1 (and 5.8.11, maintained) | GitHub releases |

**Supported: Podman 6.2 and later, nothing older.** `podman.Connect` reads `Libpod-API-Version` from the ping and refuses an older Podman with a
message that names it and the minimum. Code written for 6.2 does not carry the shims older Podman needed (the pull that answered 200
with the failure in its stream, the version-dependent shape of `Config` in inspect, `slirp4netns`, CNI, iptables).

The libpod API is versioned with Podman itself: `/libpod/version` says 6.2.1, and the oldest version it accepts in a path is 4.0.0
(`version/version.go`). **A libpod route exists only with the version in its path** (`/v6.2.0/libpod/containers/json`); the one route that
also exists without it is `GET /libpod/_ping`. (The source was misread at first as "the version is optional": the first run against a
real Podman answered 404 Not Found to every unversioned path.) The handlers hardly look at the version: the one place that does
(`GetContainer`) only changes the shape of `Config` for a client that asks for a version below 5.0.0. So baryon reads
`Libpod-API-Version` from the unversioned ping once, at connect, and then calls every route as `/v6.2.0/libpod/...`, the
minimum it supports, which every newer Podman still serves. (The Docker-compatible tree is a separate line, at API 1.44 in this release.)

### What 6.0 changed that matters here
From the release notes of 6.0.0: cgroups v1, iptables, CNI and the **slirp4netns** rootless network stack are gone (nftables,
Netavark and **pasta** only); network isolation between container networks is on by default; `MemorySwappiness` in inspect is `null`
when not set; every API request that takes a JSON body now accepts an empty one; the libpod pull endpoint returns real error
statuses (it used to answer 200 and put the failure in the stream; baryon relies on the status); the libpod update endpoint stopped clearing
rlimits it was not told about. 6.0 also needs matching Buildah, Skopeo, Netavark and Aardvark, which is the distribution's business.

## Why the native API
The Docker-compatible tree is Docker's model with Podman behind it, and Podman's notes keep listing fixes to it (its list endpoint
lacked `HostConfig`, its create answered 500 for a name clash, its container status string could be invalid). The libpod tree is
Podman's own: create takes Podman's `SpecGenerator`, so `netns: none`, SELinux options, `userns` and pasta are first-class; there is an
**exec kill** (`POST /libpod/exec/{id}/kill`), which the compatible tree lacks and which baryon needed (the agent could not stop a
command it had started in a container); events use Podman's own names; and the user-mode design needs nothing the compatible tree
offers over it. Where libpod and compat share a handler (logs, stop, kill, exec, stats) the request path decides the format, and the
differences are small and listed below.

## What baryon calls

| baryon does | Request | Notes (all from `v6.2.1`) |
|---|---|---|
| connect | `GET /libpod/_ping`, `GET /libpod/version` | only a Podman sends the header `Libpod-API-Version` (its own version, `6.2.1`), which is how baryon tells Podman from Docker and checks the minimum; the version body's top-level `Version` is for messages (its `Platform.Name` is `linux/amd64/fedora-45`, not Podman's name; `Components[0].Name` is `Podman Engine`) |
| image present? | `GET /libpod/images/{name}/exists` | 204 / 404 |
| pull | `POST /libpod/images/pull?reference=REF&policy=missing&quiet=true` | the default policy is `always`, so baryon sets `missing`; with `quiet` the answer is one object `{Images, ID}`; without it, a stream of `{Stream, Error, Images, ID}` lines; errors are HTTP errors; `reference` must be a registry reference (`utils.IsRegistryReference`) |
| create | `POST /libpod/containers/create`, body `SpecGenerator` | 201 `{Id, Warnings}`; 404 no such image; a name that is taken is a **500** ("the container name ... is already in use", seen on 6.2.1, not the 409 the source suggests), which the client turns into its own conflict |
| start | `POST /libpod/containers/{name}/start` | 204; **304** when already running |
| stop | `POST /libpod/containers/{name}/stop?timeout=N` | 204; **304** when already stopped |
| kill | `POST /libpod/containers/{name}/kill?signal=SIGKILL` | 204; 409 when not running |
| remove | `DELETE /libpod/containers/{name}?force=true&v=BOOL&timeout=N` | 200 with a report, or 204 |
| inspect | `GET /libpod/containers/{name}/json` | `InspectContainerData`: `State.{Running,Status,Pid,ExitCode}`, `Config.Labels`, `HostConfig.{Memory,NanoCpus}`, `Mounts[]`, `NetworkSettings.SandboxKey` |
| list | `GET /libpod/containers/json?all=true&filters={"label":["baryon.managed=true"]}` | `ListContainer`: `Id, Names[], State, Labels, Pid, Mounts[], Ports[], Networks[]` |
| limits | `POST /libpod/containers/{name}/update`, body `{"memory":{"limit":N},"cpu":{"quota":Q,"period":P}}` | an OCI `LinuxResources` at the top level; 201 |
| logs | `GET /libpod/containers/{name}/logs?stdout=true&stderr=true&follow=BOOL&tail=N\|all` | the same stream as Docker's: an 8-byte header per frame unless the container has a terminal |
| stats | `GET /libpod/containers/{name}/stats?stream=false` | the Docker stats shape, with `Id` (capital) instead of `id` |
| events | `GET /libpod/events?stream=true&filters={"label":["baryon.managed=true"],"type":["container"]}` | `Type, Action, Actor{ID, Attributes}`; the exit is **`died`** (Docker says `die`) with the code in `containerExitCode`; Podman's own names for the rest |
| exec | `POST /libpod/containers/{name}/exec` → `{Id}`; `POST /libpod/exec/{id}/start`; `GET /libpod/exec/{id}/json`; `POST /libpod/exec/{id}/resize`; **`POST /libpod/exec/{id}/kill?signal=`** | the same handlers as the compatible tree; start is a hijacked connection (`Upgrade: tcp`); 409 when the container is not running |

Errors are `{"cause", "message", "response"}`; Docker's is `{"message"}`, which baryon's reader already takes.

## Creating a container: `SpecGenerator`
Field names are the JSON tags of `pkg/specgen/specgen.go`. The ones baryon sets:

| baryon | `SpecGenerator` | Notes |
|---|---|---|
| name | `name` | `baryon-<instance>` |
| image | `image` | a reference Podman can resolve; unqualified names go through the host's short-name policy, which may refuse when it cannot ask, so baryon's docs use fully qualified ones |
| command | `command` | replaces the image's command; `entrypoint` is left alone |
| env | `env` | a **map**, not Docker's `KEY=value` list |
| labels | `labels` | `baryon.managed`, `baryon.instance`, `baryon.spec` |
| no network of Podman's | `netns: {"nsmode": "none"}` | what a container on a baryon network gets: a loopback only; its address comes from the baryon helper |
| own hostname | `utsns: {"nsmode": "private"}` | always set: a hostname cannot be set in the host's UTS namespace, and the default comes from the host's `containers.conf` (the official Podman image says `host`) |
| Podman's own network | `netns` left out | the default: Netavark bridge for root, **pasta** for a user |
| published ports | `portmappings: [{"host_ip","host_port","container_port","protocol"}]` | |
| bind mounts | `mounts: [{"destination","type":"bind","source","options":[...]}]` | the SELinux relabel is an option (`z`, `Z`) |
| named volumes | `volumes: [{"Name","Dest","Options"}]` | the tags of `NamedVolume` have no JSON names, so Go's field names |
| limits | `resource_limits: {"memory":{"limit":N},"cpu":{"quota":Q,"period":P}}` | 100000 for the period; `quota = cpus × period` |
| resolv.conf | a bind mount over `/etc/resolv.conf` | as today; `dns_server` is for Podman's own networks |
| stop timeout | `stop_timeout` | |
| terminal / stdin | `terminal`, `stdin` | off for a daemon-run container |
| restart policy | `restart_policy` | none: baryon restarts nothing by itself |

## Where a container's network namespace is
For the private segment of the user-mode design, the helper has to reach the container's network namespace. In Podman's source
(`libpod/networking_common.go`): for a container created with `netns: none`, `NetworkSettings.SandboxKey` is `/proc/<pid>/ns/net`
of its init process, and `State.Pid` is that pid in the host's pid namespace, for rootless Podman too (the user namespace is not a pid
namespace). So the helper opens `/proc/<pid>/ns/net` after checking that the process belongs to the caller. What a real rootless
Podman does with this is the first thing to prove.

## What a real Podman confirmed, and what is still open
Run against Podman 6.2.1 in CI (`.github/workflows/podman.yml`, rootful and rootless), the first runs found three things the source had
not said, all fixed. (Those first runs said "rootful and rootless" and were rootful twice: the official image runs as root unless it is
given `--user podman`. A check that the container's init process is not root's in the rootless job found it, and the job is rootless
now: the init process of the container is uid 1000. A rootless Podman also needs Ubuntu 24.04's AppArmor to allow user namespaces,
`kernel.apparmor_restrict_unprivileged_userns=0` on the runner.)

1. **A libpod route exists only with a version in the path** (`/v6.2.0/libpod/...`); only the ping also exists without.
2. **A taken container name is a 500**, not a 409.
3. **The default namespaces come from the host's `containers.conf`**: the official image says `utsns="host"`, where a hostname is refused,
   and `cgroups="disabled"`, where no limit can be set. baryon now asks for a private UTS namespace itself.

Confirmed, rootful and (truly) rootless: connect and version, image exists and pull (`policy=missing`), create from the SpecGenerator
(env, labels, limits, bind and named-volume mounts, `netns none`), inspect, start/stop (already running/stopped are not errors), remove,
list by label, update of a stopped container, events (`died` with `containerExitCode`), logs split into stdout and stderr, exec with
separate streams and exit code, and **exec kill**, with the exit code `128+15`. Confirmed rootful only: the update of a *running*
container (a rootless user has no cgroup in a CI container) and `stats`.

**Confirmed for the private segment: root can put a container of a rootless Podman on a baryon bridge.** For a container made with
`netns none`, `NetworkSettings.SandboxKey` is `/proc/<pid>/ns/net` of its init process, `State.Pid` is that pid in the pid namespace
of Podman, and `SysHost.EnsureContainerLink` run as root (the real netlink code, as the helper would) enters it, whether the init
process is root's or the user's (uid 1000), makes the veth, and the container itself then shows `eth0` with the address, the MAC and
the default route; a second call, as after a daemon restart, only reconnects it (`TestRealPodmanContainerLink`, run as root in the
container beside Podman). The helper's own business remains: to check that the process belongs to the caller before it enters.

Still open, to be tried where it can be:
- The update of a running container, and `stats`, for a rootless user with real cgroups (a desktop session).
- Rootless: ports below 1024, SELinux labels on binds in the user's home.

## Testing it
The unit tests use `podmantest`, a fake that must now speak the libpod shapes above. That proves baryon's half only. The other half is a
real Podman in CI, in 6.2:

- `quay.io/podman/stable:v6.2.1-immutable`, run privileged under the runner's Docker, with the user `podman` of that image for the
  rootless case and `podman system service --time=0 unix:///...` on a socket the test reaches through a volume;
- the tests carry the build tag `integration`, run `podman.Connect` against that socket, and make a real container, list it, update its
  limits, run a command in it, kill the command, read its events and logs, and remove it.

(The runners' own Podman is 4.9, which is not supported.)
