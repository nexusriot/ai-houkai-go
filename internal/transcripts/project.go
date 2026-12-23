package transcripts

import (
	"os"
	"os/user"
	"regexp"
	"runtime"
	"strings"
	"unicode/utf8"
)

var (
	worktreeLeaf = regexp.MustCompile(`-*(?:claude-)?-*worktrees-`)
	notNameChars = regexp.MustCompile(`[^a-z0-9._-]+`)
)

// ProjectFromCWD returns a short project name for a working directory, or "".
//
// It is the directory's own name, except that a worktree belongs to the
// repository it was made from and the home directory is called "workstation".
func ProjectFromCWD(cwd string) string {
	if cwd == "" {
		return ""
	}
	// A transcript may come from another machine, so the separator decides
	// which path rules apply, not the platform this runs on.
	split, sep := splitPosix, "/"
	if strings.Contains(cwd, `\`) {
		split, sep = splitWindows, `\`
	}
	anchor, names := split(cwd)
	if home := homeDir(); home != "" {
		if a, n := split(home); a+strings.Join(n, sep) == anchor+strings.Join(names, sep) {
			return "workstation"
		}
	}
	// The repository has to be more than the bare root of the path.
	first := 2
	if anchor != "" {
		first = 1
	}
	for i := len(names) - 2; i >= first; i-- {
		if names[i] == "worktrees" && names[i-1] == ".claude" {
			names = names[:i-1]
			break
		}
	}
	if len(names) == 0 {
		return ""
	}
	leaf := names[len(names)-1]
	if strings.Contains(leaf, "--") && strings.Contains(leaf, "worktrees-") {
		if m := worktreeLeaf.FindStringIndex(leaf); m != nil && m[0] > 0 {
			leaf = leaf[:m[0]]
		}
	}
	return strings.Trim(notNameChars.ReplaceAllString(lower(leaf), "-"), "-")
}

func homeDir() string {
	if runtime.GOOS != "windows" {
		// An empty HOME is the root directory to Python, an error to os.
		if home, ok := os.LookupEnv("HOME"); ok {
			if home == "" {
				return "/"
			}
			return home
		}
	} else if home, err := os.UserHomeDir(); err == nil {
		return home
	}
	if u, err := user.Current(); err == nil {
		return u.HomeDir
	}
	return ""
}

func pathNames(s, sep string) []string {
	var out []string
	for _, name := range strings.Split(s, sep) {
		if name != "" && name != "." {
			out = append(out, name)
		}
	}
	return out
}

func splitPosix(s string) (anchor string, names []string) {
	switch {
	case strings.HasPrefix(s, "//") && !strings.HasPrefix(s, "///"):
		anchor = "//" // POSIX gives exactly two slashes their own meaning
	case strings.HasPrefix(s, "/"):
		anchor = "/"
	}
	return anchor, pathNames(s, "/")
}

func splitWindows(s string) (anchor string, names []string) {
	s = strings.ReplaceAll(s, "/", `\`)
	if strings.HasPrefix(s, `\\`) {
		// \\server\share is a drive of its own.
		from := 2
		if len(s) >= 8 && strings.EqualFold(s[:8], `\\?\UNC\`) {
			from = 8
		}
		server := strings.Index(s[from:], `\`)
		if server < 0 {
			return s, nil
		}
		share := from + server + 1
		end := strings.Index(s[share:], `\`)
		if end < 0 {
			return s, nil
		}
		return s[:share+end+1], pathNames(s[share+end:], `\`)
	}
	if strings.HasPrefix(s, `\`) {
		return `\`, pathNames(s, `\`)
	}
	if _, size := utf8.DecodeRuneInString(s); strings.HasPrefix(s[size:], ":") {
		drive, rest := s[:size+1], s[size+1:]
		if strings.HasPrefix(rest, `\`) {
			drive += `\`
		}
		return drive, pathNames(rest, `\`)
	}
	return "", pathNames(s, `\`)
}
