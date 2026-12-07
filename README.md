# mautrix-imessage
A Matrix-iMessage puppeting bridge.

This is a personal fork of [mautrix/imessage](https://github.com/mautrix/imessage)
by Tulir and contributors, licensed under AGPL-3.0. Fork changes focus on
BlueBubbles support and portable macOS builds.

- Setup & usage docs: [docs.mau.fi](https://docs.mau.fi/bridges/go/imessage/index.html)
- Matrix room: [#imessage:maunium.net](https://matrix.to/#/#imessage:maunium.net)
- Build & test: `./build.sh` (see script header for portable cross-macOS builds with `./build-olm.sh`) and `./test.sh`

## Linting

`./lint.sh` runs [golangci-lint](https://golangci-lint.run/) with the rules in
`.golangci.yml`. Extra arguments go to `golangci-lint run` (default `./...`).
The script pins the linter version, CI reads it from there, and the script
refuses to run a different version and prints the install command instead.

Errors discarded with `_ =` count as unchecked. Handle or log them; the few
deliberate exceptions are listed, with reasons, under `errcheck` in
`.golangci.yml`.

The config enforces exhaustive switches over sealed `//sumtype:decl` unions and
local enums, checked errors, and size limits. Fix findings rather than
silencing them. When a finding can't be fixed yet, add a path-scoped exclusion
in `.golangci.yml` with a comment naming the change that removes it. A
`//nolint` must name its linter and give a reason.
