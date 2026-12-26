package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/inflight"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// The other end of every link, kept on the row it points at.
//
// A link is stored on its source, inside a JSON string the backend cannot
// search, so "who points here?" used to mean reading every row. Each
// destination now also carries its incoming links (links_in). The links on
// the sources remain the truth: this is an index over them and can always be
// built again.
//
// A sidecar (links.<key>.json) says that the index covers the whole
// collection. Without one, reads fall back to the scan. The gateway compares
// the links of every row before and after a write and updates the other
// ends, so no operation has to remember to.

// InboundCap is how many incoming links a row lists. A row with more stops
// listing them and is answered by a scan: its metadata would otherwise
// outgrow its text many times over.
const InboundCap = 512

// inboundCap is InboundCap, lower in tests.
var inboundCap = InboundCap

const (
	linkIndexVersion = 1
	// linksRecheckAfter is how many journal entries are looked at on open
	// before the record is moved forward.
	linksRecheckAfter = 1000
	// linksSeenCap bounds the gateway's memory of the links it read.
	linksSeenCap = 1 << 16

	metaLinksIn         = "links_in"
	metaLinksInCount    = "links_in_count"
	metaLinksInOverflow = "links_in_overflow"
)

// linklessOps cannot have changed a link.
var linklessOps = map[string]bool{"export": true, "rebuild_vectors": true, "backup": true, "feedback": true}

// InLink is a link as its destination sees it.
type InLink struct {
	Src string `json:"from"`
	Rel string `json:"rel"`
}

// edge is one link: src → dst, of kind rel.
type edge struct{ src, dst, rel string }

// LinkIndexReport is what LinksReindex found.
type LinkIndexReport struct {
	Edges      int `json:"edges"`
	Overflowed int `json:"overflowed"`
	// Differing are the rows whose stored list was not what the links say:
	// repaired, or with check only reported.
	Differing []string `json:"differing"`
	Built     bool     `json:"built"`
	Elapsed   float64  `json:"elapsed"`
}

// LinkIndexPath is the record that says a collection's incoming links are
// indexed.
func LinkIndexPath(storePath, collection string) string {
	return filepath.Join(sidecar.StoreParent(storePath),
		"links."+sidecar.StoreKey(storePath, collection)+".json")
}

// DeleteLinkIndexRecord forgets that a collection was indexed: for one that
// was deleted, so that a new one of its name starts afresh.
func DeleteLinkIndexRecord(storePath, collection string) error {
	return removeIfExists(LinkIndexPath(storePath, collection))
}

// linkIndex is what a store knows about the record without reading it again.
type linkIndex struct {
	mu sync.Mutex
	// distrusted is set by a read-only store that found the index stale: it
	// cannot remove the record.
	distrusted bool
	stamp      [2]int64 // mtime and size of the record last read
	read, ok   bool
	// counted caches LinksStatus for one state of the journal.
	countedAt  [2]int64
	counted    map[string]any
	startAsked atomic.Bool
}

// seenLinks is what the gateway remembers of a row it read.
type seenLinks struct {
	links   string // its "links" as stored
	inbound bool   // whether it listed incoming links
}

// linkCache holds the links of the rows that went through the gateway, so a
// write of one knows what its links were without reading it again. A row not
// in it is read. It is as fresh as the caller's own copy of the row: whoever
// rewrites a row read it first.
type linkCache struct {
	mu sync.Mutex
	m  map[string]seenLinks
}

func (c *linkCache) put(id string, meta map[string]string) {
	if c.m == nil || len(c.m) >= linksSeenCap {
		c.m = make(map[string]seenLinks, 64)
	}
	c.m[id] = seenLinks{links: meta["links"],
		inbound: meta[metaLinksIn] != "" || meta[metaLinksInOverflow] == "true"}
}

func (c *linkCache) note(items []vector.Item) {
	if len(items) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, it := range items {
		c.put(it.ID, it.Metadata)
	}
}

func (c *linkCache) noteHits(hits []vector.Hit) {
	if len(hits) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, h := range hits {
		c.put(h.ID, h.Metadata)
	}
}

// wrote records the links a patch has just stored.
func (c *linkCache) wrote(patches []vector.MetadataPatch) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range patches {
		if links, ok := p.Meta["links"]; ok {
			if was, known := c.m[p.ID]; known {
				was.links = links
				c.m[p.ID] = was
			}
		}
	}
}

func (c *linkCache) get(id string) (seenLinks, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.m[id]
	return v, ok
}

func (c *linkCache) forget(ids []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range ids {
		delete(c.m, id)
	}
}

// parseInbound reads the incoming links recorded in a row's metadata.
func parseInbound(raw string) []InLink {
	if raw == "" {
		return nil
	}
	var out []InLink
	if json.Unmarshal([]byte(raw), &out) != nil {
		return nil
	}
	return out
}

// inbound is who points at m, as recorded on its row when it was read.
func (m Memory) inbound() []InLink { return parseInbound(m.linksIn) }

// InboundOverflow reports a memory with more incoming links than a row
// lists (InboundCap): what points at it is found by reading every memory.
func (m Memory) InboundOverflow() bool { return m.linksInOverflow }

// inboundMetadata is what a row stores for these incoming links.
func inboundMetadata(edges []InLink) map[string]string {
	over := len(edges) > inboundCap
	list := ""
	if !over && len(edges) > 0 {
		raw, _ := json.Marshal(edges)
		list = string(raw)
	}
	return map[string]string{
		metaLinksIn:         list,
		metaLinksInCount:    strconv.Itoa(len(edges)),
		metaLinksInOverflow: strconv.FormatBool(over),
	}
}

func parseLinks(raw string) []Link {
	if raw == "" || raw == "[]" || raw == "null" {
		return nil
	}
	var out []Link
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

// diffEdges is what changed between two stored "links" values of one row.
func diffEdges(id, before, after string) (added, removed []edge) {
	if before == after {
		return nil, nil
	}
	was, now := map[Link]bool{}, map[Link]bool{}
	for _, l := range parseLinks(before) {
		was[l] = true
	}
	for _, l := range parseLinks(after) {
		if now[l] {
			continue
		}
		now[l] = true
		if !was[l] {
			added = append(added, edge{id, l.To, l.Rel})
		}
	}
	for _, l := range parseLinks(before) {
		if !now[l] && was[l] {
			was[l] = false // once, however often it was listed
			removed = append(removed, edge{id, l.To, l.Rel})
		}
	}
	return added, removed
}

func (s *MemoryStore) linksRecordPath() string {
	return LinkIndexPath(s.cfg.Path, s.cfg.Collection)
}

func (s *MemoryStore) linksLockPath() string {
	return filepath.Join(sidecar.StoreParent(s.cfg.Path),
		"links."+sidecar.StoreKey(s.cfg.Path, s.cfg.Collection)+".lock")
}

// linksIndexed reports whether every row's incoming links are known to be
// recorded.
func (s *MemoryStore) linksIndexed() bool {
	s.links.mu.Lock()
	defer s.links.mu.Unlock()
	if s.links.distrusted {
		return false
	}
	st, err := os.Stat(s.linksRecordPath())
	if err != nil {
		s.links.read = false
		return false
	}
	stamp := [2]int64{st.ModTime().UnixNano(), st.Size()}
	if !s.links.read || s.links.stamp != stamp {
		record, _ := sidecar.ReadJSON(s.linksRecordPath())
		version, _ := record["version"].(float64)
		s.links.stamp, s.links.read, s.links.ok = stamp, true, int(version) == linkIndexVersion
	}
	return s.links.ok
}

func (s *MemoryStore) journalHead() int64 {
	if s.journal == nil {
		return 0
	}
	return s.journal.Head()
}

func (s *MemoryStore) linksMarkBuilt(edges int) {
	if s.readOnly.Load() {
		return
	}
	now, head := nowFloat(), s.journalHead()
	err := sidecar.WriteJSON(s.linksRecordPath(), map[string]any{
		"version": linkIndexVersion, "built_at": now, "built_seq": head,
		"checked_at": now, "checked_seq": head, "edges": edges,
		// Without a journal there is no telling whether an older version
		// wrote here since.
		"unverifiable": s.journal == nil,
	})
	if err != nil {
		log.Printf("ai-houkai: the link index of collection %q could not be recorded: %v",
			s.cfg.Collection, err)
	}
}

// linksMarkStale goes back to scanning until the index is built again.
func (s *MemoryStore) linksMarkStale(reason string) {
	if s.readOnly.Load() {
		s.links.mu.Lock()
		s.links.distrusted = true
		s.links.mu.Unlock()
	} else {
		_ = os.Remove(s.linksRecordPath())
	}
	log.Printf("ai-houkai: the link index of collection %q is out of date (%s); reads scan "+
		"the collection until `houkai links reindex` or the next maintenance run rebuilds it",
		s.cfg.Collection, reason)
}

// unnumberedAfter calls fn with the entries of this scope that carry no
// number and were written after number seq: what a version from before
// entries were numbered, which does not maintain the index either, leaves.
func (j *Journal) unnumberedAfter(seq int64, fn func(JournalEntry) bool) {
	type part struct {
		path   string
		offset int64
	}
	var parts []part
	first := j.firstSeq(j.Path)
	if first == 0 {
		first = seq + 1
	}
	if seq+1 < first {
		for _, p := range j.archives() {
			parts = append(parts, part{p, 0})
		}
	}
	parts = append(parts, part{j.Path, j.offsetAfter(seq)})
	for _, p := range parts {
		more := true
		j.lines(p.path, p.offset, func(line []byte) bool {
			if lineSeq(line) != 0 {
				return true
			}
			if e, ok := j.decode(line); ok && (j.Scope == "" || e.Scope == j.Scope) {
				more = fn(e)
			}
			return more
		})
		if !more {
			return
		}
	}
}

// linksCheckOnOpen drops the index if something that does not maintain it
// wrote here: a process that died while writing, or a version from before the
// index existed, which also writes its journal entries without a number.
func (s *MemoryStore) linksCheckOnOpen() {
	if !s.linksIndexed() {
		return
	}
	if s.lastExit == "unclean" || len(inflight.Abandoned(s.cfg.Path, s.cfg.Collection)) > 0 {
		s.linksMarkStale("a process died while writing")
		return
	}
	if s.journal == nil {
		return
	}
	record, _ := sidecar.ReadJSON(s.linksRecordPath())
	if record == nil {
		return
	}
	sinceF, _ := record["checked_seq"].(float64)
	checkedAt, _ := record["checked_at"].(float64)
	since := int64(sinceF)
	stale := false
	s.journal.unnumberedAfter(since, func(e JournalEntry) bool {
		links, _ := e.After["links"].([]any)
		if e.TS > checkedAt && !linklessOps[e.Op] && !(e.Op == "remember" && len(links) == 0) {
			stale = true
		}
		return !stale
	})
	if stale {
		s.linksMarkStale("written to by a version that does not maintain it")
		return
	}
	if head := s.journal.Head(); head-since > linksRecheckAfter && !s.readOnly.Load() {
		record["checked_at"], record["checked_seq"] = nowFloat(), head
		_ = sidecar.WriteJSON(s.linksRecordPath(), record)
	}
}

// linksStartEmpty marks an empty collection as indexed, as it stands. Asked
// before a store's first write, so new stores never need a build.
func (s *MemoryStore) linksStartEmpty(ctx context.Context) {
	if s.links.startAsked.Swap(true) || s.linksIndexed() {
		return
	}
	s.links.mu.Lock()
	distrusted := s.links.distrusted
	s.links.mu.Unlock()
	if n, err := s.rawBackend.Count(ctx); err == nil && n == 0 && !distrusted {
		s.linksMarkBuilt(0)
	}
}

type (
	// edgeBufferKey marks a context whose link changes are applied later, in
	// one step (see deferEdges).
	edgeBufferKey struct{}
	// noEdgesKey marks a context whose deletions need no upkeep of the index:
	// every row goes.
	noEdgesKey struct{}
)

type edgeBuffer struct {
	mu  sync.Mutex
	net map[edge]bool // true: added last, false: removed last
	seq []edge        // in the order first seen
}

// put notes changes in the order they were made: a link added and then
// removed again within one operation must come out removed.
func (b *edgeBuffer) put(added, removed []edge) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.net == nil {
		b.net = map[edge]bool{}
	}
	note := func(edges []edge, add bool) {
		for _, e := range edges {
			if _, seen := b.net[e]; !seen {
				b.seq = append(b.seq, e)
			}
			b.net[e] = add
		}
	}
	// One write removes a row's old links and adds its new ones.
	note(removed, false)
	note(added, true)
}

func (b *edgeBuffer) take() (added, removed []edge) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, e := range b.seq {
		if b.net[e] {
			added = append(added, e)
		} else {
			removed = append(removed, e)
		}
	}
	b.net, b.seq = nil, nil
	return added, removed
}

// deferEdges collects the link changes of the writes made with the returned
// context and applies them when flush is called: for an operation that writes
// rows in parts and links between them, whose destinations may come later.
func (s *MemoryStore) deferEdges(ctx context.Context) (context.Context, func(ctx context.Context)) {
	buf := &edgeBuffer{}
	return context.WithValue(ctx, edgeBufferKey{}, buf), func(ctx context.Context) {
		added, removed := buf.take()
		s.applyEdgeChanges(context.WithValue(ctx, edgeBufferKey{}, nil), added, removed)
	}
}

func bufferedEdges(ctx context.Context) *edgeBuffer {
	buf, _ := ctx.Value(edgeBufferKey{}).(*edgeBuffer)
	return buf
}

// linksOfAdd is what the gateway needs to know before it writes rows: the
// links that change, and for a row written over one that lists incoming
// links, that list, which the new metadata does not carry.
func (s *MemoryStore) linksOfAdd(ctx context.Context, items []vector.Item) ([]vector.Item, []edge, []edge) {
	if !s.linksIndexed() {
		return items, nil, nil
	}
	var added, removed []edge
	var carry []string
	for _, it := range items {
		was, known := s.linksSeen.get(it.ID)
		a, r := diffEdges(it.ID, was.links, it.Metadata["links"])
		added, removed = append(added, a...), append(removed, r...)
		if _, has := it.Metadata[metaLinksIn]; known && was.inbound && !has {
			carry = append(carry, it.ID)
		}
	}
	if len(carry) > 0 {
		rows, err := s.rawBackend.Get(ctx, carry)
		if err != nil {
			s.linksMarkStale(err.Error())
			return items, nil, nil
		}
		keep := make(map[string]map[string]string, len(rows))
		for _, row := range rows {
			keep[row.ID] = row.Metadata
		}
		out := make([]vector.Item, len(items))
		copy(out, items)
		for i, it := range out {
			old, ok := keep[it.ID]
			if _, has := it.Metadata[metaLinksIn]; !ok || has {
				continue
			}
			meta := make(map[string]string, len(it.Metadata)+3)
			for k, v := range it.Metadata {
				meta[k] = v
			}
			for _, k := range []string{metaLinksIn, metaLinksInCount, metaLinksInOverflow} {
				if v, ok := old[k]; ok {
					meta[k] = v
				}
			}
			out[i].Metadata = meta
		}
		items = out
	}
	return items, added, removed
}

// linksOfDelete is the links that go with the rows of ids.
func (s *MemoryStore) linksOfDelete(ctx context.Context, ids []string) []edge {
	if ctx.Value(noEdgesKey{}) != nil || !s.linksIndexed() {
		return nil
	}
	var removed []edge
	var unknown []string
	for _, id := range ids {
		if was, ok := s.linksSeen.get(id); ok {
			_, r := diffEdges(id, was.links, "")
			removed = append(removed, r...)
		} else {
			unknown = append(unknown, id)
		}
	}
	if len(unknown) > 0 {
		rows, err := s.rawBackend.Get(ctx, unknown)
		if err != nil {
			s.linksMarkStale(err.Error())
			return nil
		}
		for _, row := range rows {
			_, r := diffEdges(row.ID, row.Metadata["links"], "")
			removed = append(removed, r...)
		}
	}
	return removed
}

// patchWithEdges writes metadata patches, and with them the other end of
// every link they add or remove: a link and its index entry are one write.
// It returns how many of the caller's patches were written.
func (s *MemoryStore) patchWithEdges(ctx context.Context, patches []vector.MetadataPatch) (int, error) {
	plain := func() (int, error) {
		n, err := s.rawBackend.UpdateMetadataMany(ctx, patches)
		s.linksSeen.wrote(patches[:n])
		return n, err
	}
	if !s.linksIndexed() {
		return plain()
	}
	var unknown []string
	for _, p := range patches {
		if _, has := p.Meta["links"]; has {
			if _, ok := s.linksSeen.get(p.ID); !ok {
				unknown = append(unknown, p.ID)
			}
		}
	}
	if len(unknown) > 0 {
		rows, err := s.rawBackend.Get(ctx, unknown)
		if err != nil {
			return 0, err
		}
		s.linksSeen.note(rows)
	}
	var added, removed []edge
	for _, p := range patches {
		if links, has := p.Meta["links"]; has {
			if was, ok := s.linksSeen.get(p.ID); ok { // a row that is gone has no links to change
				a, r := diffEdges(p.ID, was.links, links)
				added, removed = append(added, a...), append(removed, r...)
			}
		}
	}
	if len(added)+len(removed) == 0 {
		return plain()
	}
	if buf := bufferedEdges(ctx); buf != nil {
		buf.put(added, removed)
		return plain()
	}
	// Two processes adding to one destination must not lose either.
	unlock, err := sidecar.Lock(s.linksLockPath())
	if err != nil {
		s.linksMarkStale(err.Error())
		return plain()
	}
	defer unlock()
	inbound, err := s.applyEdges(ctx, added, removed)
	if err != nil {
		s.linksMarkStale(err.Error())
		return plain()
	}
	merged := make([]vector.MetadataPatch, len(patches), len(patches)+len(inbound))
	for i, p := range patches {
		merged[i] = p
		if extra, ok := inbound[p.ID]; ok {
			meta := make(map[string]string, len(p.Meta)+len(extra))
			for k, v := range p.Meta {
				meta[k] = v
			}
			for k, v := range extra {
				meta[k] = v
			}
			merged[i].Meta = meta
			delete(inbound, p.ID)
		}
	}
	for id, meta := range inbound {
		merged = append(merged, vector.MetadataPatch{ID: id, Meta: meta})
	}
	n, err := s.rawBackend.UpdateMetadataMany(ctx, merged)
	if n >= len(patches) {
		if err != nil {
			// The caller's rows are written; only the index is behind.
			s.linksMarkStale(err.Error())
		}
		s.linksSeen.wrote(patches)
		return len(patches), nil
	}
	// Some other ends may be written for links that are not.
	s.linksMarkStale(fmt.Sprintf("a write of %d rows stopped after %d", len(patches), n))
	s.linksSeen.wrote(patches[:n])
	return n, err
}

// edgesChanged brings the destinations' lists in line with links just
// written or removed. One read and one write whatever the number of edges.
// The rows are already written, so a failure here costs the index and not
// the caller. ctx is the gateway's.
func (s *MemoryStore) edgesChanged(ctx context.Context, added, removed []edge) {
	if len(added)+len(removed) == 0 {
		return
	}
	if buf := bufferedEdges(ctx); buf != nil {
		buf.put(added, removed)
		return
	}
	if !s.linksIndexed() {
		return
	}
	unlock, err := sidecar.Lock(s.linksLockPath())
	if err != nil {
		s.linksMarkStale(err.Error())
		return
	}
	defer unlock()
	inbound, err := s.applyEdges(ctx, added, removed)
	if err == nil && len(inbound) > 0 {
		patches := make([]vector.MetadataPatch, 0, len(inbound))
		for id, meta := range inbound {
			patches = append(patches, vector.MetadataPatch{ID: id, Meta: meta})
		}
		_, err = s.rawBackend.UpdateMetadataMany(ctx, patches)
	}
	if err != nil {
		s.linksMarkStale(err.Error())
	}
}

// applyEdgeChanges is edgesChanged for a caller outside the gateway.
func (s *MemoryStore) applyEdgeChanges(ctx context.Context, added, removed []edge) {
	if len(added)+len(removed) == 0 || s.readOnly.Load() {
		return
	}
	ctx, done, err := s.gate(ctx, false)
	if err != nil {
		s.linksMarkStale(err.Error())
		return
	}
	defer done()
	s.edgesChanged(ctx, added, removed)
}

// applyEdges works out the destinations' new lists, read afresh: the caller
// holds the index lock, so nobody changes them meanwhile.
func (s *MemoryStore) applyEdges(ctx context.Context, added, removed []edge) (map[string]map[string]string, error) {
	type delta struct {
		plus  []InLink
		minus map[InLink]bool
	}
	deltas := map[string]*delta{}
	var dsts []string
	of := func(dst string) *delta {
		d, ok := deltas[dst]
		if !ok {
			d = &delta{minus: map[InLink]bool{}}
			deltas[dst], dsts = d, append(dsts, dst)
		}
		return d
	}
	for _, e := range added {
		d := of(e.dst)
		d.plus = append(d.plus, InLink{e.src, e.rel})
	}
	for _, e := range removed {
		of(e.dst).minus[InLink{e.src, e.rel}] = true
	}
	// A destination that is gone has nowhere to list its links.
	rows, err := s.rawBackend.Get(ctx, dsts)
	if err != nil {
		return nil, err
	}
	patches := map[string]map[string]string{}
	for _, row := range rows {
		if row.Metadata[metaLinksInOverflow] == "true" {
			continue
		}
		d := deltas[row.ID]
		now := parseInbound(row.Metadata[metaLinksIn])
		then := make([]InLink, 0, len(now)+len(d.plus))
		seen := map[InLink]bool{}
		for _, e := range now {
			if !d.minus[e] && !seen[e] {
				seen[e], then = true, append(then, e)
			}
		}
		for _, e := range d.plus {
			if !seen[e] {
				seen[e], then = true, append(then, e)
			}
		}
		if !sameInLinks(now, then) {
			patches[row.ID] = inboundMetadata(then)
		}
	}
	return patches, nil
}

func sameInLinks(a, b []InLink) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// incomingScan reads who points at each memory from the links themselves:
// one pass over the collection.
func (s *MemoryStore) incomingScan(ctx context.Context) (map[string][]InLink, error) {
	return s.incomingScanOf(ctx, s.backend)
}

// incomingScanOf is incomingScan over rows: the scope's for an answer, every
// row for the upkeep of the index.
func (s *MemoryStore) incomingScanOf(ctx context.Context, rows vector.Backend) (map[string][]InLink, error) {
	items, err := rows.All(ctx)
	if err != nil {
		return nil, err
	}
	index := map[string][]InLink{}
	for _, it := range items {
		for _, l := range parseLinks(it.Metadata["links"]) {
			index[l.To] = append(index[l.To], InLink{it.ID, l.Rel})
		}
	}
	return index, nil
}

// incomingLinks answers who points at a memory, over the length of one walk:
// from the rows, or from a single scan.
type incomingLinks struct {
	s    *MemoryStore
	scan map[string][]InLink
}

func (s *MemoryStore) incoming(ctx context.Context) (*incomingLinks, error) {
	in := &incomingLinks{s: s}
	if s.linksIndexed() {
		return in, nil
	}
	var err error
	in.scan, err = s.incomingScan(ctx)
	return in, err
}

// of is who points at the memory with this id, given its row if known.
func (in *incomingLinks) of(ctx context.Context, id string, m *Memory) ([]InLink, error) {
	if in.scan == nil {
		if m == nil {
			return nil, nil
		}
		if !m.linksInOverflow {
			return m.inbound(), nil
		}
		scan, err := in.s.incomingScan(ctx)
		if err != nil {
			return nil, err
		}
		in.scan = scan
	}
	return in.scan[id], nil
}

// linksRestore records the links that already point at rows just added under
// ids: a row that comes back finds the links it left behind.
func (s *MemoryStore) linksRestore(ctx context.Context, ids []string) {
	if len(ids) == 0 || !s.linksIndexed() {
		return
	}
	// Every row, whatever the scope: the index is the collection's.
	scan, err := s.incomingScanOf(ctx, s.wholeBackend())
	if err != nil {
		s.linksMarkStale(err.Error())
		return
	}
	var added []edge
	for _, id := range ids {
		for _, e := range scan[id] {
			added = append(added, edge{e.Src, id, e.Rel})
		}
	}
	s.applyEdgeChanges(ctx, added, nil)
}

// LinksReindex builds the incoming-link index, or with check only compares
// it with the links.
//
// Until a collection has been indexed, asking what points at a memory reads
// every row. Safe to repeat; a build that is cut short leaves the collection
// unindexed, which is slower and not wrong.
func (s *MemoryStore) LinksReindex(ctx context.Context, check bool) (LinkIndexReport, error) {
	started := time.Now()
	var report LinkIndexReport
	if err := s.refuseWithinScope("links_reindex"); err != nil {
		return report, err
	}
	var err error
	if check {
		report, err = s.linksCompare(ctx, false)
	} else {
		if err := s.refuseIfReadOnly(); err != nil {
			return report, err
		}
		// Alone, so that no link is written between the scan and the record.
		err = s.WithExclusiveWrites(ctx, -1, func(ctx context.Context) error {
			_ = os.Remove(s.linksRecordPath())
			var err error
			if report, err = s.linksCompare(ctx, true); err != nil {
				return err
			}
			s.linksMarkBuilt(report.Edges)
			return nil
		})
	}
	report.Built = s.linksIndexed()
	report.Elapsed = time.Since(started).Seconds()
	return report, err
}

func (s *MemoryStore) linksCompare(ctx context.Context, repair bool) (LinkIndexReport, error) {
	report := LinkIndexReport{Differing: []string{}}
	items, err := s.backend.All(ctx)
	if err != nil {
		return report, err
	}
	wanted := map[string][]InLink{}
	seen := map[edge]bool{}
	for _, it := range items {
		for _, l := range parseLinks(it.Metadata["links"]) {
			if e := (edge{it.ID, l.To, l.Rel}); !seen[e] {
				seen[e] = true
				wanted[l.To] = append(wanted[l.To], InLink{it.ID, l.Rel})
			}
		}
	}
	var patches []vector.MetadataPatch
	for _, it := range items {
		edges := wanted[it.ID]
		report.Edges += len(edges)
		over := it.Metadata[metaLinksInOverflow] == "true"
		if len(edges) > inboundCap {
			report.Overflowed++
		}
		if over && !repair {
			continue // complete by way of the scan
		}
		if over != (len(edges) > inboundCap) || !over && !sameInLinkSet(parseInbound(it.Metadata[metaLinksIn]), edges) {
			patches = append(patches, vector.MetadataPatch{ID: it.ID, Meta: inboundMetadata(edges)})
			report.Differing = append(report.Differing, it.ID)
		}
	}
	if repair && len(patches) > 0 {
		for start := 0; start < len(patches); start += embedBatch {
			part := patches[start:min(start+embedBatch, len(patches))]
			if _, err := s.backend.UpdateMetadataMany(ctx, part); err != nil {
				return report, err
			}
		}
	}
	return report, nil
}

func sameInLinkSet(a, b []InLink) bool {
	set := make(map[InLink]bool, len(a))
	for _, e := range a {
		set[e] = true
	}
	other := make(map[InLink]bool, len(b))
	for _, e := range b {
		if !set[e] {
			return false
		}
		other[e] = true
	}
	return len(set) == len(other)
}

// LinksStatus says whether incoming links are indexed, how many there are,
// and how many rows have too many to list.
func (s *MemoryStore) LinksStatus(ctx context.Context) (map[string]any, error) {
	if !s.linksIndexed() {
		return map[string]any{"indexed": false, "edges": 0, "overflowed": 0}, nil
	}
	// Counting reads every row: once for each state of the journal.
	var key [2]int64
	if s.journal != nil {
		if st, err := os.Stat(s.journal.Path); err == nil {
			key = [2]int64{st.ModTime().UnixNano(), st.Size() + 1}
		}
	}
	s.links.mu.Lock()
	cached := s.links.counted
	if key == ([2]int64{}) || s.links.countedAt != key {
		cached = nil
	}
	s.links.mu.Unlock()
	if cached == nil {
		items, err := s.wholeBackend().All(ctx)
		if err != nil {
			return nil, err
		}
		edges, overflowed := 0, 0
		for _, it := range items {
			n, _ := strconv.Atoi(it.Metadata[metaLinksInCount])
			edges += n
			if it.Metadata[metaLinksInOverflow] == "true" {
				overflowed++
			}
		}
		cached = map[string]any{"indexed": true, "edges": edges, "overflowed": overflowed}
		s.links.mu.Lock()
		s.links.countedAt, s.links.counted = key, cached
		s.links.mu.Unlock()
	}
	out := make(map[string]any, len(cached))
	for k, v := range cached {
		out[k] = v
	}
	return out, nil
}

// linksForget takes ids out of every list of incoming links, whether or not
// the index is trusted: a list that nothing reads still names them. An
// erasure calls it, holding the store exclusively.
func (s *MemoryStore) linksForget(ctx context.Context, ids map[string]bool) error {
	items, err := s.rawBackend.All(ctx)
	if err != nil {
		return err
	}
	var patches []vector.MetadataPatch
	for _, it := range items {
		listed := parseInbound(it.Metadata[metaLinksIn])
		kept := listed[:0:0]
		for _, in := range listed {
			if !ids[in.Src] {
				kept = append(kept, in)
			}
		}
		if len(kept) != len(listed) {
			patches = append(patches, vector.MetadataPatch{ID: it.ID, Meta: inboundMetadata(kept)})
		}
	}
	for start := 0; start < len(patches); start += 500 {
		if _, err := s.rawBackend.UpdateMetadataMany(ctx, patches[start:min(start+500, len(patches))]); err != nil {
			return err
		}
	}
	return nil
}
