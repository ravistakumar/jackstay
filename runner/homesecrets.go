package runner

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// homeSecrets are the paths under the home directory a sandboxed shell may
// not read, whichever agent runs it: keys and keychains, cloud, cluster,
// registry and package-index credentials, shell histories, and the agents'
// own logins, settings and transcripts (Claude's and Codex's). The agent
// itself runs outside its shell's sandbox, so its own login still works.
var homeSecrets = []string{
	".ssh", ".gnupg", ".aws", ".azure", ".config/gcloud", ".config/gh", ".config/git/credentials",
	".docker/config.json", ".kube", ".netrc", ".git-credentials", ".npmrc", ".pypirc", ".pgpass", ".vault-token",
	".terraform.d", ".cargo/credentials", ".cargo/credentials.toml", ".gem/credentials", ".local/share/keyrings",
	"Library/Keychains", ".bash_history", ".zsh_history", ".claude", ".claude.json", ".codex",
}

// within reports whether path is dir or inside it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// homeReadable are what a sandboxed shell may read back inside homeSecrets,
// for an agent that needs it: the shell snapshot Claude's Bash tool runs
// before each command. A runner that reads nothing back (Codex) denies
// these with the rest.
var homeReadable = []string{".claude/shell-snapshots"}

// ResolveHomeLinks returns, for each home secret and each path read back
// inside them that exists under home and whose real path (links resolved)
// is not where it is named under home's own real path, that real path, by
// its name relative to home; and, inside each secret directory (bounded by
// HomeWalkDirs and homeWalkDepth), where each link that leads
// out of it leads, by its home path (".ssh/id_ed25519"), since a sandbox
// checks the resolved path. One that does not exist is left out, as is
// one this user may not look into (or under a file) when no link is on
// its way; any other error resolving a secret, or listing a directory
// inside one, is returned.
//
// warnings has one line for each secret directory whose walk was cut short
// by HomeWalkDirs, naming it: the links in the directories left
// unlisted are not denied where they lead. The caller records them with
// the attempt.
func ResolveHomeLinks(home string) (links map[string]string, warnings []string, err error) {
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return nil, nil, fmt.Errorf("runner: %w", err)
	}
	links = map[string]string{}
	for _, p := range slices.Concat(homeSecrets, homeReadable) {
		named := filepath.Join(home, p)
		real, err := filepath.EvalSymlinks(named)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// Nothing there: the named deny stands.
		case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.ENOTDIR):
			// Nothing this user, so the agent, can get through: the named
			// deny stands. A sandboxed agent cannot change that, since it
			// may write only its worktree and temporary space, and the
			// sandbox counts chmod and rename as writes (access: full
			// resolves nothing). That holds only for a plain path: behind
			// a link the stopping point may be somewhere the agent can
			// write, so a link met on the way is refused.
			if link := homeLinkOnTheWay(home, p); link != "" {
				return nil, nil, fmt.Errorf("runner: %s cannot be resolved (%w), and the link %s is on its way, so what it hides may be where the agent can change it; make %s a plain directory, or point it somewhere this user can read", named, err, link, link)
			}
		case err != nil:
			return nil, nil, fmt.Errorf("runner: %s cannot be resolved (%w), so jackstay cannot tell where it leads to deny reading it there; fix or remove it (a link loop, or check its ownership and permissions)", named, err)
		default:
			if real != named {
				links[p] = real
			}
			if slices.Contains(homeSecrets, p) {
				cut, err := innerHomeLinks(links, home, p, real)
				if err != nil {
					return nil, nil, err
				}
				if cut {
					warnings = append(warnings, fmt.Sprintf("%s has more than %d directories below its top level, so the search for links inside it stopped early: a link in a directory that was not listed is not denied where it leads, and the sandboxed shell may read a file kept outside %s through it; reading %s itself stays denied", named, homeWalkDirs, named, named))
				}
			}
		}
	}
	return links, warnings, nil
}

// HomeWalkDirs bounds the directories ResolveHomeLinks lists below
// the top level of each secret directory. Only a listing is charged: its
// plain files and links cost nothing more, since the listing gives each
// entry's type. 4,096 is far more than a key or credential directory has,
// and covers the first levels of a well-used ~/.claude (projects, sessions,
// file history), the one secret expected to reach it. A secret at the
// bound adds about a tenth of a second to a launch (measured warm on the
// development Mac: 4,096 listings in 70 to 100 ms), before a turn that
// takes minutes. Past it the walk stops and the attempt is warned.
const HomeWalkDirs = 4096

// homeWalkDirs is HomeWalkDirs, and homeWalkDepth how
// many levels the walk goes down. Vars so tests can lower them.
var (
	homeWalkDirs  = HomeWalkDirs
	homeWalkDepth = 4
)

// homePaths is the home path p as named, where it leads (t.HomeLinks[p]),
// and, sorted, where the links found inside it lead. With readBack, for a
// runner that reads homeReadable back, the links inside a readable path
// are left out; without, every link inside p counts.
func homePaths(t Turn, p string, readBack bool) []string {
	out := []string{filepath.Join(t.HomeDir, p)}
	if real, ok := t.HomeLinks[p]; ok {
		out = append(out, real)
	}
	var inner []string
	for k := range t.HomeLinks {
		if strings.HasPrefix(k, p+"/") && !(readBack && underReadable(k)) {
			inner = append(inner, k)
		}
	}
	slices.Sort(inner)
	for _, k := range inner {
		out = append(out, t.HomeLinks[k])
	}
	return out
}

// underReadable reports whether the home path k is, or is under, a path
// read back inside the secrets.
func underReadable(k string) bool {
	return slices.ContainsFunc(homeReadable, func(r string) bool { return k == r || strings.HasPrefix(k, r+"/") })
}

// innerHomeLinks adds to links, by home path, where each link inside the
// directory real (the real path of the home path p, under home) leads, when
// that is outside real, and reports whether the walk was cut short. It goes
// breadth first, level by level, at most homeWalkDepth levels: every
// entry at the top of real is always examined, and below it at most
// homeWalkDirs directories are listed, the shallower first, so a big
// early subdirectory cannot hide a later top-level link. A directory that
// would be listed but for that bound makes the walk cut short; one below
// the last level does not (the depth is the documented reach). Listings
// are read in chunks. A dangling or unresolvable link is skipped; a
// directory that cannot be opened or listed is skipped or refused by
// homeWalkErr. What is read back (homeReadable) is walked like the rest:
// homePaths leaves its links out for a runner that reads it back.
func innerHomeLinks(links map[string]string, home, p, real string) (cut bool, err error) {
	type dir struct {
		path, key string
		depth     int
	}
	// The queue never holds more than the top and the directories the
	// bound allows: what is queued is what will be listed.
	queued := 0
	queue := []dir{{real, p, 1}}
	list := func(d dir) error {
		f, err := os.Open(d.path)
		if err != nil {
			return err
		}
		defer f.Close()
		for {
			entries, err := f.ReadDir(256)
			for _, e := range entries {
				path, key := filepath.Join(d.path, e.Name()), d.key+"/"+e.Name()
				switch {
				case e.Type()&fs.ModeSymlink != 0:
					if target, err := filepath.EvalSymlinks(path); err == nil && !within(target, real) {
						links[key] = target
					}
				case e.IsDir() && d.depth < homeWalkDepth:
					if queued >= homeWalkDirs {
						cut = true
						continue
					}
					queued++
					queue = append(queue, dir{path, key, d.depth + 1})
				}
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
		}
	}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		if err := list(d); err != nil {
			if err = homeWalkErr(home, d.key, err); err != nil {
				return false, err
			}
		}
	}
	return cut, nil
}

// homeWalkErr is what an error opening or listing the directory with the
// home path key, inside a secret, means for the walk; nil skips the
// directory. The rule is that of the secrets themselves: one that is gone
// is skipped, and so is one this user may not list (or that is no longer a
// directory) on a plain path, where the agent, the same user, cannot get
// in either; with a link among the components from home down to it, what
// it holds may be where the agent can change it, so it is refused, as is
// any other error.
func homeWalkErr(home, key string, err error) error {
	named := filepath.Join(home, key)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.ENOTDIR):
		if link := homeLinkOnTheWay(home, key); link != "" {
			return fmt.Errorf("runner: %s cannot be listed (%w), and the link %s is on its way, so what it hides may be where the agent can change it; make %s a plain directory, or point it somewhere this user can read", named, err, link, link)
		}
		return nil
	default:
		return fmt.Errorf("runner: %s cannot be listed (%w), so jackstay cannot tell where the links inside it lead to deny reading them there; fix or remove it (check its ownership and permissions, and the disk), or try again", named, err)
	}
}

// homeLinkOnTheWay returns the first link among the components of the
// home path p, from home down to the first that cannot be looked at or is
// not a directory, or "" if there is none.
func homeLinkOnTheWay(home, p string) string {
	cur := home
	for _, c := range strings.Split(p, "/") {
		cur = filepath.Join(cur, c)
		fi, err := os.Lstat(cur)
		switch {
		case err != nil:
			return ""
		case fi.Mode()&fs.ModeSymlink != 0:
			return cur
		case !fi.IsDir():
			return ""
		}
	}
	return ""
}
