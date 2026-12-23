# Bundled ccdt

`ccdt` 0.3.30, the terminal client of CC Desk Tunnel, pinned so every Linger
Computer runs the same client as the CC Desk Tunnel service it signs in to.

`ccdt.json` names the official release package of each supported target and
its SHA-256 from the release's `SHA256SUMS`. Packaging
(`scripts/ccdt-distribution.mjs`) downloads the package once into
`.linger-runtime/ccdt-distributions/` (or `LINGER_CCDT_DISTRIBUTION_CACHE`),
refuses one whose checksum differs, and unpacks it to `ccdt/` beside the
Computer's `runtime/`:

- Windows (`win32-x64`): `ccdt.mjs`, its PowerShell helpers, and
  `vendor/openssh` and `vendor/pwsh`. On Windows, ccdt lets the service run
  commands on the Computer through its bundled OpenSSH server
  (`ccdt-sshd.exe`) and PowerShell 7, which Windows does not ship.
- macOS (`darwin-arm64`, `darwin-x64`): `ccdt.mjs` and its JavaScript SSH
  modules; it needs nothing from the system.

ccdt's own Node and its installer scripts are left out: Linger runs
`ccdt.mjs` with its own Node (`runtime/bin/node`) and a private
`CCDT_CONFIG_DIR` under the Computer's state, apart from the person's own
ccdt and CC Desk Tunnel client. Other targets carry no ccdt, and the Computer
reports the ccdt Runtime as not installed there.

To update, point `ccdt.json` at a newer release and copy the checksums from
its `SHA256SUMS`.
