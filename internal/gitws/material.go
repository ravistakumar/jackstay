package gitws

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// FileStat is one file's line in the numstat of a diff.
type FileStat struct {
	// Path is the file's path at head (for a deleted file, at base).
	Path string
	// OldPath is the file's path at base when it was renamed or copied, else "".
	OldPath string
	// Added and Deleted count lines. They are zero for a binary file.
	Added, Deleted int
	// Binary is set when git cannot count lines because the file is binary.
	Binary bool
}

// Material is what a gate shows and what an approval is bound to.
type Material struct {
	// Base and Head are the full SHAs of the two commits compared.
	Base, Head string
	// Numstat has one entry per changed file, with renames detected.
	Numstat []FileStat
	// Behind counts the commits on the base branch since Base. It is zero when
	// GateMaterial was given no base ref.
	Behind int
	// Conflicts is set when merging Head into the base branch's tip would
	// conflict. It is false when GateMaterial was given no base ref.
	Conflicts bool
}

// diffFlags pin everything about diff output that user config or the
// repository could otherwise change: colour, external drivers, textconv,
// prefixes, algorithm, the quoting of unusual paths, blank context lines, file
// order and how submodules are shown. They do not ask for a patch, so they can
// be combined with --numstat alone. (Attributes are pinned separately, with
// GIT_ATTR_SOURCE.)
var diffFlags = []string{
	"-c", "core.quotePath=true", "-c", "diff.suppressBlankEmpty=false",
	"diff", "--no-color", "--no-ext-diff", "--no-textconv",
	"--src-prefix=a/", "--dst-prefix=b/", "--diff-algorithm=myers", "-M",
	"-O/dev/null", "--ignore-submodules=none", "--submodule=short",
}

// patchFlags are the extra flags for the patch: fixed context, and binary
// files carried in full. (A context option makes git print a patch, so these
// stay out of the numstat command.)
var patchFlags = []string{"--binary", "--full-index", "--unified=3", "--inter-hunk-context=0"}

var oidRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// resolveCommit turns a revision into a full commit SHA.
func resolveCommit(ctx context.Context, repo, rev string) (string, error) {
	if rev == "" || strings.HasPrefix(rev, "-") {
		return "", fmt.Errorf("gitws: invalid revision %q", rev)
	}
	out, err := call{dir: repo}.run(ctx, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		if exitCode(err) == 1 {
			return "", fmt.Errorf("gitws: %q is not a commit in %s", rev, repo)
		}
		return "", err
	}
	return oneLine(out), nil
}

// GateMaterial computes what a gate shows for the change base..head in repo:
// the per-file numstat with renames detected, and, when patch is not nil, the
// patch, streamed to patch as git writes it so that no change, however large,
// is held in memory. The patch is the whole change as `git diff --binary
// --full-index -M`, so that `git apply --binary` on a checkout of Base
// reproduces Head's tree; its bytes are independent of the user's diff
// settings, since they are what gets stored as a blob and hashed. Base and
// head are resolved to full SHAs.
//
// repo must be the user's repository, not the run's worktree. Git reads
// attributes (-diff, binary, merge=union) from the checkout it runs in, and
// the run's worktree is the agent's to write. GateMaterial also reads
// attributes from an empty tree (GIT_ATTR_SOURCE), so a .gitattributes the run
// committed cannot hide a change from the approver even when repo is a
// worktree; that is a second line of defence, not a licence to pass one. It
// needs git 2.40 or later and returns an error on an older one (CheckVersion).
//
// When baseRef (the branch the run will be merged into, such as "main") is
// non-empty it also reports how far that branch has moved since base: Behind
// is `git rev-list --count base..baseRef`, and Conflicts is the result of
// `git merge-tree --write-tree` for head against the tip of baseRef, which
// needs git 2.38 (2.40 is required anyway). The probe writes objects but
// changes no ref, index or working tree.
func GateMaterial(ctx context.Context, repo, base, head, baseRef string, patch io.Writer) (Material, error) {
	if err := CheckVersion(ctx); err != nil {
		return Material{}, err
	}
	var m Material
	var err error
	if m.Base, err = resolveCommit(ctx, repo, base); err != nil {
		return Material{}, err
	}
	if m.Head, err = resolveCommit(ctx, repo, head); err != nil {
		return Material{}, err
	}
	// The empty tree, spelled for this repository's hash algorithm, as the only
	// source of attributes.
	emptyTree, err := call{dir: repo}.run(ctx, "hash-object", "-t", "tree", "/dev/null")
	if err != nil {
		return Material{}, err
	}
	g := call{dir: repo, env: []string{"GIT_ATTR_SOURCE=" + oneLine(emptyTree)}}

	stat, err := g.run(ctx, append(append([]string{}, diffFlags...), "--numstat", "-z", m.Base, m.Head, "--")...)
	if err != nil {
		return Material{}, err
	}
	if m.Numstat, err = parseNumstat(stat); err != nil {
		return Material{}, err
	}
	if patch != nil {
		if err := g.stream(ctx, patch, append(append(append([]string{}, diffFlags...), patchFlags...), m.Base, m.Head, "--")...); err != nil {
			return Material{}, err
		}
	}

	if baseRef == "" {
		return m, nil
	}
	tip, err := resolveCommit(ctx, repo, baseRef)
	if err != nil {
		return Material{}, err
	}
	out, err := g.run(ctx, "rev-list", "--count", m.Base+".."+tip)
	if err != nil {
		return Material{}, err
	}
	if m.Behind, err = strconv.Atoi(oneLine(out)); err != nil {
		return Material{}, fmt.Errorf("gitws: cannot read commit count %q: %w", out, err)
	}
	if m.Conflicts, err = mergeConflicts(ctx, g, tip, m.Head); err != nil {
		return Material{}, err
	}
	return m, nil
}

// mergeConflicts asks `git merge-tree --write-tree` whether merging b into a
// would conflict, running as g (which carries the attribute pinning). It exits
// 0 for a clean merge and 1 for conflicts, and prints the resulting tree's ID
// first in both cases; exit 1 without that line is an error (an unknown
// revision also exits 1).
func mergeConflicts(ctx context.Context, g call, a, b string) (bool, error) {
	out, err := g.run(ctx, "merge-tree", "--write-tree", a, b)
	if err == nil {
		return false, nil
	}
	first, _, _ := strings.Cut(string(out), "\n")
	if exitCode(err) == 1 && oidRE.MatchString(first) {
		return true, nil
	}
	return false, fmt.Errorf("%w (merge-tree --write-tree needs git 2.38 or later; this package needs 2.40)", err)
}

// parseNumstat reads `git diff --numstat -z`. A plain entry is
// "added\tdeleted\tpath\0"; a rename or copy is "added\tdeleted\t\0old\0new\0".
func parseNumstat(out []byte) ([]FileStat, error) {
	var res []FileStat
	toks := bytes.Split(out, []byte{0})
	for i := 0; i < len(toks); {
		tok := string(toks[i])
		i++
		if tok == "" {
			continue
		}
		parts := strings.SplitN(tok, "\t", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("gitws: cannot read numstat entry %q", tok)
		}
		var fs FileStat
		if parts[0] == "-" && parts[1] == "-" {
			fs.Binary = true
		} else {
			var err1, err2 error
			fs.Added, err1 = strconv.Atoi(parts[0])
			fs.Deleted, err2 = strconv.Atoi(parts[1])
			if err1 != nil || err2 != nil {
				return nil, fmt.Errorf("gitws: cannot read numstat counts in %q", tok)
			}
		}
		if parts[2] != "" {
			fs.Path = parts[2]
		} else {
			if i+2 > len(toks) {
				return nil, fmt.Errorf("gitws: numstat rename entry %q is cut short", tok)
			}
			fs.OldPath, fs.Path = string(toks[i]), string(toks[i+1])
			i += 2
		}
		res = append(res, fs)
	}
	return res, nil
}
