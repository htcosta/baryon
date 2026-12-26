# Dependencies

Gate (see `requirements.md` section 8): not archived, last commit within the last
12 months, permissive license, no OSV advisory against the version we use. Anything else needs
a justification here.

Checked 2026-12-25 against the GitHub API, the Go module proxy and OSV.dev. This is a
first-pass screen; `govulncheck` and the OSV query of `depcheck` in CI are the authoritative gate, and they
also cover **transitive** dependencies.

## Accepted

The table is maintained by hand; `mise run depcheck` (`tools/depcheck`) re-runs the gate for every
module that is actually compiled into the binary and fails the build on a violation. Exceptions go in
`scripts/depcheck-exceptions.txt` (an optional file, absent today), one per line: `<module>@<version> | <reason> | <expires YYYY-MM-DD>`.
An exception is for one version (a new version is a new decision) and may end at most 180 days from the day it is checked; one
that ends later is ignored. A module whose origin is not on GitHub cannot have its health checked and fails the gate unless it
has an exception; only the Go project's own `golang.org/x/` modules are let through with a warning.

| Module | Purpose | Last push | Latest release | License | OSV | Notes |
|---|---|---|---|---|---|---|
| `github.com/mdlayher/vsock` | guest agent transport (AF_VSOCK) | 2026-12-01 | v1.4.0 (2026-11-01) | MIT | none | |
| `github.com/vishvananda/netlink` | bridges, taps, veth, addresses | 2026-11-19 | v1.3.1 (2025-05-09) | Apache-2.0 | none | also brings in `vishvananda/netns` (v0.0.5, 2024-08-13, push 2026-05-20), which we need for container netns plumbing |
| `github.com/google/nftables` | NAT/forward rules (pure Go, netlink) | 2026-11-18 | v0.3.0 (2025-02-03) | Apache-2.0 | none | release tag is old but `main` is active; pin a reviewed pseudo-version if needed |
| `github.com/miekg/dns` | DNS server for instance names | 2026-12-02 | v1.1.74 (2026-12-02) | BSD-3-Clause | none | |
| `github.com/coder/websocket` | console/exec streams, noVNC proxy | 2026-12-22 | v1.8.17 (2026-12-18) | ISC | none | |
| `github.com/spf13/cobra` | CLI framework | 2026-07-11 | v1.10.2 (2025-12-03) | Apache-2.0 | none | |
| `github.com/spf13/pflag` (pulled in by cobra) | CLI flag parsing | 2026-12-23 | v1.1.0 (2026-10-29) | BSD-3-Clause | none | |
| `go.yaml.in/yaml/v3` | YAML parsing (strict mode) | 2026-12-09 | v3.0.6 (2026-10-13) | Apache-2.0 | none | maintained fork under the `yaml` GitHub org, replaces the archived `gopkg.in/yaml.v3` |
| `golang.org/x/sys` | system calls (flock, umask, ioctl, vsock sockets) | n/a | v0.51.0 (2026-12-02) | BSD-3-Clause | none | the Go project; its origin is not GitHub, so the gate only warns and the other checks (OSV, `govulncheck`) apply |
| `golang.org/x/net` (indirect) | pulled in by `miekg/dns` | n/a | v0.65.0 (2026-12-09) | BSD-3-Clause | none | as `x/sys` |
| `golang.org/x/sync` (indirect) | pulled in by `vishvananda/netlink` and `mdlayher/socket` | n/a | v0.25.0 (2026-10-15) | BSD-3-Clause | none | as `x/sys` |
| `github.com/mdlayher/netlink` (indirect) | netlink sockets under `google/nftables` and `mdlayher/vsock` | 2026-12-16 | v1.11.2 (2026-05-16) | MIT | none | |
| `github.com/mdlayher/socket` (indirect) | sockets with a context, under `mdlayher/vsock` and `mdlayher/netlink` | 2026-12-20 | v0.8.0 (2026-10-12) | MIT | none | |

## Vendored asset

| Asset | Purpose | Version | Notes |
|---|---|---|---|
| noVNC | browser VNC client, embedded with `go:embed` in `internal/vnc/novnc/` | v1.7.0 (2026-04-28), archive SHA-256 in `THIRD_PARTY_NOTICES` | embedded unmodified: `vnc_lite.html` (BSD-2-Clause), `core/` (MPL-2.0; `core/crypto/des.js` has BSD-style notices) and `vendor/pako/` (MIT). Left out on purpose: `app/` (the full UI), the CC BY-SA 3.0 images, the OFL 1.1 font, locales. The 53 files the lite page imports were checked to resolve inside what is embedded, and none fetches anything at runtime. `internal/vnc/novnc/SHA256SUMS` records every file and a test fails if one differs. Notices and licence texts: `THIRD_PARTY_NOTICES`, `internal/vnc/novnc/licenses/` |

## Rejected

(TUI libraries `rivo/tview` and `gdamore/tcell` were screened as healthy but dropped together with the TUI.)

| Module | Reason |
|---|---|
| `github.com/insomniacslk/dhcp` | healthy itself (BSD-3-Clause, push 2026-10-14, no tagged release) but it pulls in `github.com/u-root/uio` (last push 2024-02, 1020 days: fails the 12-month rule) and `github.com/pierrec/lz4/v4` (origin not on GitHub). Found by `mise run depcheck` on 2026-12-10. Instead `internal/network/dhcpmsg.go` implements the small part of RFC 2131/2132 a server needs (about 150 lines, fuzzed), which also removes three modules from the supply chain. |
| `github.com/moby/moby/client` | healthy itself (Apache-2.0, push 2026-12-09, v0.6.4), but its tree fails the gate (checked 2026-12-10): `go.opentelemetry.io/otel` and `otel/trace` v1.35.0 have known vulnerabilities (GO-2026-6974, GO-2026-6975, GHSA-q7gw-24fr-5p69) and `otel/auto/sdk` was reported archived; upgrading the OpenTelemetry modules fixes the vulnerabilities but pulls in more, and `github.com/cespare/xxhash/v2` (no commit in 889 days) then fails the 12-month rule. Instead `internal/engine` is a small standard-library client for the part of the Docker-compatible API bunk uses (about 500 lines, tested against an in-process fake engine). Revisit if the tree gets healthy. |
| `github.com/gorilla/websocket` | OSV lists GO-2026-6278 against its latest release (v1.5.3); last push 2025-03. Advisory details not reviewed. |
| `gopkg.in/yaml.v3` | archived. CI should also flag it if it shows up transitively. |
| `github.com/digitalocean/go-qemu` | no release since 2025-02, last push 2025-05 (over 12 months); license shown as NOASSERTION. QMP is line-delimited JSON on a unix socket, so we write a small internal client (stdlib only). |
| `github.com/kdomanski/iso9660` | last push 2024-01, last release 2023-08 (over 12 months). See cloud-init seed options in `design.md`. |
| gRPC / protobuf | large dependency tree and a codegen toolchain, not needed; see the API decision in `design.md`. |
| `go.etcd.io/bbolt` / SQLite | not needed for v1: state is per-instance YAML files. Revisit if querying or concurrency demands it (bbolt v1.5.1 is healthy, 2026-12-07). |

## Not Go dependencies (host requirements)

`qemu-system-*`, `qemu-img`, OVMF firmware, `vhost_vsock` kernel module, Podman or Docker
(for containers only).
