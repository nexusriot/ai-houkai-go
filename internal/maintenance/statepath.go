package maintenance

import (
	"path/filepath"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

// StatePathFor derives the per-store state file from the configured
// statePath, mirroring Python's ai_houkai.maintenance.state.state_path_for
// exactly so Python and Go tickers on one store share one state file.
//
// Run history belongs to one collection in one store: a single shared file
// let whichever ticker ran first stamp last_decay_at/last_purge_at for every
// other collection, which then never got decay, TTL purge or trash
// retention. key = sha256("<realpath(expanduser(storePath))>\n<collection>")
// hex[:12]; the file becomes <dir>/<stem>.<key><suffix or .json>. The lock
// file is derived from the state path, so it follows.
func StatePathFor(statePath, storePath, collection string) string {
	if statePath == "" {
		return statePath
	}
	p := sidecar.ExpandUser(statePath)
	if storePath == "" || collection == "" {
		return p
	}
	key := sidecar.SharedKey(storePath, collection)
	dir, name := filepath.Split(p)
	stem, suffix := pySplitSuffix(name)
	if suffix == "" {
		suffix = ".json"
	}
	return dir + stem + "." + key + suffix
}

// pySplitSuffix splits a file name like pathlib's PurePath.stem/.suffix: a
// leading dot does not start a suffix (".state" has none), and neither does
// a trailing dot.
func pySplitSuffix(name string) (stem, suffix string) {
	i := strings.LastIndex(name, ".")
	if i <= 0 || i == len(name)-1 || strings.TrimLeft(name[:i], ".") == "" {
		return name, ""
	}
	return name[:i], name[i:]
}
