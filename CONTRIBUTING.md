# Contributing to baryon

Thank you for helping. This page is the short version of how the project works.

## Set up

Tooling is pinned with [mise](https://mise.jdx.dev/):

```sh
mise install
mise run check       # the linters (mise run lint), unit tests, build -> bin/bn
mise run test-race   # the same tests with the race detector (needs a C compiler)
mise run security    # govulncheck, the dependency health gate and the scans for secrets and advisories (needs network; GitHub's
                     # answers are cached for 12 hours and the requests spaced out; set GITHUB_TOKEN to avoid the anonymous
                     # rate limit altogether)
mise tasks           # everything else
```

A linter finding fails the build. One that is accepted is written down with its reason: a rule in `.golangci.yml`, or a
`//nolint:name // reason` on the line.

Run `mise run check` before you push. Run it again under CPU load if you touched concurrent code: some races only show then.
Integration tests need real QEMU, root or KVM and are built with tags (`integration`, `privileged`); their headers say which
environment variables they need.

The end-to-end tests (`test/e2e`, tag `e2e`) drive `bn` on a real quarkos host. `.github/workflows/quarkos.yml` runs them, and
the integration and privileged tests, in the images of both quarkos channels; `test/quarkos/host.sh` needs sudo and KVM, and
`test/quarkos/guest.sh` sets up what the tests expect inside the machine. A new command or option of `bn` needs a test there:
the coverage test fails without one.

## Changes

- Branch from `develop`, which pull requests target: `feat/...`, `fix/...`, `docs/...`, `chore/...`.
- Commits follow [Conventional Commits](https://www.conventionalcommits.org/): `feat(cli): ...`, `fix(vm): ...`.
- One logical change per pull request, with its tests and its documentation. Never squash: history is kept as merge commits.
- A command that prints goes through `internal/ui` and follows [docs/cli-design.md](docs/cli-design.md). A new command is in
  a help group (a test checks).
- Say in the description what you verified and what you could not (for example "needs a KVM host"). Parts that need root,
  KVM or a real Podman are marked as unverified in [docs/host-testing.md](docs/host-testing.md) until someone runs them.
- Update [CHANGELOG.md](CHANGELOG.md) under "Unreleased".

## The site

`site/` is the landing page and the documentation (Astro and Starlight), built from the markdown in `docs/` and the tokens in
`site/design/tokens.json` (`site/src/styles/baryon-tokens.css` is generated from it, `pnpm run tokens`). The colours are quarkos's
iris theme, and the token build fails if text falls below 4.5:1 on any ground it is used on.
`mise run site` builds it into `site/dist` and checks that every address inside it resolves; `mise run site-dev` serves it.
Where it is published and where the code lives are in `site/site.config.mjs`. The documentation pages are built but the
landing page does not link to them yet, on purpose.

## Dependencies

Every Go module that ends up in the binary has to pass the policy in [docs/requirements.md](docs/requirements.md) section 8:
not archived, recent activity, a permissive licence, no known advisory. `mise run depcheck` enforces it, including for transitive
modules, so run it after adding or upgrading a module. Record accepted modules in [docs/dependencies.md](docs/dependencies.md).

## Security

Do not report vulnerabilities in public issues or pull requests: see [SECURITY.md](SECURITY.md). Changes that touch the daemon,
the API, file permissions, networking or anything that parses data from a guest or a download get extra care: say in the
description which input is untrusted and what bounds it.

## Licence

By contributing you agree that your contribution is licensed under the [Apache License 2.0](LICENSE).
