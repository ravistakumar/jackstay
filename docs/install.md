# Install

You need git 2.40 or later, on macOS or Linux. Development happens on
macOS; Linux is tested in CI only. Agent stages also need Claude Code
(`claude`) and, for the default pipeline's reviewer, the Codex CLI
(`codex`) on your `PATH`; jackstay has run live with Claude Code 2.1.326
and Codex 0.167.0, and `jackstay doctor` checks the versions you have.
Command stages and gates need neither.

**With Go** (1.25 or later, the version in `go.mod`):

```sh
go install github.com/ravistakumar/jackstay/cmd/jackstay@v0.1.0   # or @latest
export PATH="$(go env GOPATH)/bin:$PATH"   # if jackstay is not found
jackstay version
```

**From a release.** Each [release](https://github.com/ravistakumar/jackstay/releases)
has an archive per system (`jackstay_<version>_<os>_<arch>.tar.gz`, for
`linux` or `darwin` and `amd64` or `arm64`) and a `SHA256SUMS` file. For
v0.1.0 on an Apple silicon Mac, say, that is
`jackstay_v0.1.0_darwin_arm64.tar.gz`. Download yours and `SHA256SUMS`
into one directory, then:

```sh
shasum -a 256 -c --ignore-missing SHA256SUMS   # on Linux: sha256sum -c --ignore-missing SHA256SUMS
tar -xzf jackstay_<version>_<os>_<arch>.tar.gz
mkdir -p ~/.local/bin                          # or use any directory on your PATH
mv jackstay_<version>_<os>_<arch>/jackstay ~/.local/bin/
export PATH="$HOME/.local/bin:$PATH"           # if jackstay is not found
jackstay version                               # jackstay <version> (…)
```

`<version>` is the release's tag, such as `v0.1.0`. The macOS binaries
are not signed or notarized. An archive downloaded with a browser is
quarantined, `tar` passes the flag on to the files it unpacks, and macOS
may then refuse to run `jackstay`. Download with `curl -LO` instead, or,
after checking the sum and before unpacking, clear the flag on the
archive: `xattr -d com.apple.quarantine jackstay_<version>_darwin_<arch>.tar.gz`
(it says `No such xattr` if there was none).

**From source:** `git clone https://github.com/ravistakumar/jackstay`,
then `go install ./cmd/jackstay` in the clone.
