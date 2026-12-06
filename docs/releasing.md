# Releasing jackstay

For the maintainer. A release is a tag `vX.Y.Z` on `main`. Pushing it runs
[`.github/workflows/release.yml`](../.github/workflows/release.yml), which
runs the CI checks again, builds the archives and creates a **draft**
release. Nothing is published until you publish the draft.

Versions follow [Semantic Versioning](https://semver.org/): `vX.Y.Z`, or
`vX.Y.Z-suffix` (`v0.1.0-rc.1`) for a pre-release, which the workflow
marks as one. Nothing else is accepted, by the workflow or by `make dist`.

## Before the first release

The journal format's version 1 is frozen by the first tagged release
(see "Versions" in [journal-format.md](journal-format.md)). Read that
section once more before you tag.

## Steps

1. **Check that `main` is green** in CI, and that your checkout is `main`
   at the commit CI tested: `git switch main && git pull --ff-only`.
2. **Write the release notes.** In `CHANGELOG.md`, add a heading under
   `## [Unreleased]` for the version, without the `v`, and today's date,
   and move the entries under it:

   ```markdown
   ## [Unreleased]

   ## [0.1.0] - 2027-01-15

   ### M2: agents inside the harness
   ...
   ```

   Keep `## [Unreleased]`, empty, for what comes next. The draft's notes
   are everything between `## [0.1.0] …` and the next `## ` heading, so
   read that section as a stranger would.
3. **Commit and push**, through a pull request if `main` is protected:
   `git commit -am "changelog: 0.1.0"`, then push and merge.
4. **Tag the merged commit and push the tag:**

   ```sh
   git switch main && git pull --ff-only
   git tag -a v0.1.0 -m "jackstay v0.1.0"
   git push origin v0.1.0
   ```

5. **Wait for the Release workflow** (Actions tab). Its first job is the
   CI test job on Linux and macOS; its second checks that the tag has a
   `## [0.1.0]` heading in `CHANGELOG.md` (and stops with an error naming
   the heading if not), runs `make dist VERSION=v0.1.0`, checks the sums
   and creates the draft.
6. **Check the draft** (Releases, "Draft"):
   - four archives, `jackstay_v0.1.0_{linux,darwin}_{amd64,arm64}.tar.gz`,
     and `SHA256SUMS`;
   - the notes are the CHANGELOG section, and nothing else;
   - optionally, download one archive and `SHA256SUMS`, then
     `shasum -a 256 -c --ignore-missing SHA256SUMS`, unpack it and run
     `./jackstay_v0.1.0_darwin_arm64/jackstay version`: it prints
     `jackstay v0.1.0 (…)`.
7. **Publish** the draft. Whether it is "latest" is your choice when you
   publish; the workflow never sets it.

If something is wrong after the tag is pushed: delete the draft and the
tag (`git push origin :refs/tags/v0.1.0`, `git tag -d v0.1.0`), fix it on
`main`, and tag again. The Go module proxy may already have recorded the
tag's commit (anyone's `go install …@v0.1.0` does that), and it keeps it
for good; if that is possible, make a new version instead. Once a release
is published, never move its tag.

`go install github.com/ravistakumar/jackstay/cmd/jackstay@latest` picks
up the new tag from the Go module proxy by itself; a build that way
reports the tag as its version.

## Checking a build locally

```sh
make dist VERSION=v0.0.0-dev
cd dist && shasum -a 256 -c SHA256SUMS     # sha256sum -c SHA256SUMS on Linux
```

`make dist` builds for linux/amd64, linux/arm64, darwin/amd64 and
darwin/arm64 into `dist/` (git-ignored; each run replaces it), and checks
that the binary for your own machine reports the version. It refuses a
`VERSION` that is not `vX.Y.Z[-suffix]`. Remove `dist/` when you are done.

## Reproducibility

The same commit, built with the same Go version, gives the same binaries
(Go's builds are reproducible; `-trimpath` and CGO off keep the build
machine out of them, and the version is set with `-ldflags`). A tree with
uncommitted changes builds differently (Go records `vcs.modified`).

The archives list their entries in a fixed order, with owner `root` (0),
modes 0755 and 0644, and every time set to `SOURCE_DATE_EPOCH`, which is
the commit time of `HEAD` unless you set it; they are ustar, compressed
with `gzip -n`. Two runs of `make dist` on one machine give the same
`SHA256SUMS` (checked on macOS; on Linux the workflow is the first run). A Linux machine (GNU tar and gzip, as the workflow uses)
and a Mac (bsdtar and Apple's gzip) compress differently, so their
archives' sums differ even where the files inside are the same: compare
the release with a build on Linux.
