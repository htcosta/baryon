# Security policy

## Reporting a vulnerability

Please report a vulnerability **privately**, not in a public issue or pull request.

- On GitHub: the repository's **Security** tab, then **Report a vulnerability**.

Describe what you found, how to reproduce it, the version (`bunk version`) and the host (distribution, kernel, QEMU, container
engine). You will get an answer within a week, and a fix or a plan within a month for anything that is confirmed. Reports are
credited unless you prefer otherwise.

## Supported versions

The latest release and the `main` branch. bunk is in early development: there are no long-term support branches.

## The trust model

What counts as a vulnerability depends on who is trusted.

| Party | Trust |
|---|---|
| root on the host | trusted |
| members of the `bunk` group | **trusted like root.** The API lets them attach host paths as disks and ISOs, bind-mount host paths into containers, publish ports on any address and read an instance's cloud-init data. This is the same model as the `docker` group; give the group only to people you would give root |
| other local users | untrusted: they must not be able to use the daemon, its sockets or its web console |
| guests (VMs, microVMs, containers) | untrusted: a guest must not reach the host, other instances or other networks through bunk, QEMU or the guest agent beyond what its configuration allows |
| image sources and the network | untrusted: images are verified against a published checksum and must not be able to escape their directory |

In scope: a guest or a local user without group membership gaining access to the host or to another instance; a crash or hang of
the daemon caused by guest-controlled input; bypassing the group check; leaking secrets such as cloud-init user-data.
Out of scope: anything that needs the group membership or root as a precondition, the guests' own software, and denial of service
by a user who may already run commands as root.

## For operators

- Keep the `bunk` group small. Treat it as root.
- The web console and the VNC viewer bridge listen on the loopback interface only; do not forward them to untrusted networks.
- Published ports bind to `127.0.0.1` unless you write another address.
- `bunk doctor` reports what the host lacks and what it will change (firewall rules, forwarding).
