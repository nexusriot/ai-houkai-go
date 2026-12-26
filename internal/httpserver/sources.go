package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/nexusriot/ai-houkai-go/internal/drain"
	"github.com/nexusriot/ai-houkai-go/internal/hooks"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/sanitize"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
)

// Serve is ListenAndServe that also files what client hooks queue.
func (s *Server) Serve(ctx context.Context, host string, port int, cfg hooks.Config) error {
	s.afterCall = func(ctx context.Context) {
		if err := drain.KeepSnapshot(ctx, s.whole, func() int { return cfg.WakeupTokenBudget }); err != nil {
			log.Printf("ai-houkai: could not refresh the wake-up snapshot: %v", err)
		}
	}
	service := drain.Start(s.whole, &s.storeMu, cfg.SpoolInterval, cfg.WakeupTokenBudget)
	defer service.Close()
	return s.ListenAndServe(ctx, host, port)
}

func (s *Server) sourceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /ingest", s.wrap(s.ingest))
	mux.HandleFunc("GET /sources", s.wrap(s.sources))
	mux.HandleFunc("POST /sources/forget", s.wrap(s.forgetSource))
	mux.HandleFunc("POST /checkpoint", s.wrap(s.checkpoint))
	mux.HandleFunc("POST /diary", s.wrap(s.diaryWrite))
	mux.HandleFunc("GET /diary", s.wrap(s.diaryRead))
	mux.HandleFunc("GET /wakeup", s.wrap(s.wakeup))
	mux.HandleFunc("GET /spool", s.wrap(s.spoolStatus))
	mux.HandleFunc("POST /links/suggest", s.wrap(s.suggestLinks))
	mux.HandleFunc("POST /links/apply", s.wrap(s.applyLinks))
	mux.HandleFunc("POST /facts", s.wrap(s.factAssert))
	mux.HandleFunc("POST /facts/retract", s.wrap(s.factRetract))
	mux.HandleFunc("GET /facts", s.wrap(s.factQuery))
	mux.HandleFunc("GET /facts/timeline", s.wrap(s.factTimeline))
}

// optStr reads an optional string field; a value of another type is a 400.
func optStr(b map[string]any, key string) string {
	switch v := b[key].(type) {
	case nil:
		return ""
	case string:
		return v
	}
	panic(errStatus(400, "%s: must be a string", key))
}

// strList reads an optional list of strings; nil when absent, so an empty list
// still means "none".
func strList(b map[string]any, key string) []string {
	if _, lone := b[key].(string); lone {
		panic(errStatus(400, "%s: must be a list of strings", key))
	}
	return bodyStrSlice(b, key)
}

func intPtr(b map[string]any, key string) *int {
	if b[key] == nil {
		return nil
	}
	n := bodyInt(b, key, 0)
	return &n
}

// timePtr reads an optional moment: epoch seconds, ISO-8601 or a span.
func timePtr(v any) *float64 {
	if v == nil || v == "" {
		return nil
	}
	ts, err := parseTimeVal(v)
	if err != nil {
		panic(errStatus(400, "%s", err.Error()))
	}
	return &ts
}

func sanitizeBody(b map[string]any) bool {
	return bodyBoolDef(b, "sanitize_query", sanitize.RemoteDefault())
}

func (s *Server) ingest(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	text, err := requireStr(b, "text")
	if err != nil {
		return 0, nil, err
	}
	source, err := requireStr(b, "source")
	if err != nil {
		return 0, nil, err
	}
	limit := min(bodyInt(b, "max_chunks", memory.IngestRemoteMaxChunks), memory.IngestRemoteMaxChunks)
	res, err := s.store.Ingest(r.Context(), text, memory.IngestOpts{
		IngestCommon: memory.IngestCommon{
			Tags: bodyStrSlice(b, "tags"), Classify: bodyBool(b, "classify"),
			OnStale: optStr(b, "on_stale"), RestoreMissing: bodyBool(b, "restore_missing"),
			DryRun: bodyBool(b, "dry_run"), Card: bodyBool(b, "card"), MaxChunks: &limit,
		},
		Source: source, Type: memory.MemoryType(optStr(b, "type")),
		Importance: bodyFloatPtr(b, "importance"), Trust: memory.TrustLevel(optStr(b, "trust")),
		Chunker: optStr(b, "chunker"), MaxChars: intPtr(b, "max_chars"), MinChars: intPtr(b, "min_chars"),
	})
	return 200, res, err
}

func (s *Server) sources(r *http.Request) (int, any, error) {
	found, err := s.store.ListSources(qsStr(r, "prefix", ""))
	if found == nil {
		found = []memory.SourceStatus{}
	}
	return 200, map[string]any{"sources": found}, err
}

func (s *Server) forgetSource(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	source, err := requireStr(b, "source")
	if err != nil {
		return 0, nil, err
	}
	dry, key := bodyBoolDef(b, "dry_run", true), "removed"
	if dry {
		key = "would_remove"
	}
	n, err := s.store.ForgetSource(r.Context(), source, dry, bodyBool(b, "hard"))
	return 200, map[string]any{"source": source, "dry_run": dry, key: n}, err
}

func (s *Server) checkpoint(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	raw, ok := b["items"].([]any)
	if !ok && b["items"] != nil {
		return 0, nil, errStatus(400, "items: must be a list")
	}
	if _, ok := b["diary"].(map[string]any); !ok && b["diary"] != nil {
		return 0, nil, errStatus(400, "diary: must be an object")
	}
	items := make([]json.RawMessage, len(raw))
	for i, it := range raw {
		items[i], _ = json.Marshal(it) // it came from JSON
	}
	diary, _ := json.Marshal(b["diary"])
	threshold := float32(memory.CheckpointDedup)
	if t := bodyFloatPtr(b, "dedup_threshold"); t != nil {
		threshold = *t
	}
	res, err := s.store.CheckpointJSON(r.Context(), items, diary, threshold)
	return 200, res, err
}

func (s *Server) diaryWrite(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	agent, err := requireStr(b, "agent")
	if err != nil {
		return 0, nil, err
	}
	entry, err := requireStr(b, "entry")
	if err != nil {
		return 0, nil, err
	}
	m, created, err := s.store.DiaryWrite(r.Context(), memory.DiaryEntry{
		Agent: agent, Entry: entry, Topic: optStr(b, "topic"), Project: optStr(b, "project"),
		Importance: bodyFloatPtr(b, "importance"), IdempotencyKey: optStr(b, "idempotency_key")})
	if err != nil {
		return 0, nil, err
	}
	out := memDict(m)
	out["stored"] = created
	if created {
		return 201, out, nil
	}
	return 200, out, nil
}

func (s *Server) diaryRead(r *http.Request) (int, any, error) {
	agent := qsStr(r, "agent", "")
	if agent == "" {
		return 0, nil, errStatus(400, "missing required parameter: agent")
	}
	since, _, err := qsSinceUntil(r)
	if err != nil {
		return 0, nil, err
	}
	mems, err := s.store.DiaryRead(r.Context(), agent, qsInt(r, "last_n", 10), qsStr(r, "project", ""), since)
	out := make([]map[string]any, len(mems))
	for i, m := range mems {
		out[i] = memDict(m)
	}
	return 200, map[string]any{"entries": out}, err
}

func (s *Server) wakeup(r *http.Request) (int, any, error) {
	pack, err := s.store.WakeupPack(r.Context(), memory.WakeupOpts{
		TokenBudget: qsInt(r, "token_budget", memory.WakeupBudget),
		Project:     qsStr(r, "project", ""), MinTrust: memory.TrustLevel(qsStr(r, "min_trust", ""))})
	return 200, packResponse(pack), err
}

func (s *Server) spoolStatus(*http.Request) (int, any, error) {
	cfg := s.store.Config()
	st, err := spool.GetStatus(cfg.Path, cfg.Collection)
	return 200, st, err
}

func (s *Server) suggestLinks(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	basis := bodyStr(b, "basis", "entities")
	if basis != "entities" && basis != "corecall" {
		return 0, nil, errStatus(400, "basis: must be 'entities' or 'corecall'")
	}
	plan, err := s.store.SuggestLinks(r.Context(), basis, bodyInt(b, "min_count", memory.CorecallMinCount),
		bodyInt(b, "max_links", memory.AutolinkMaxLinks), bodyInt(b, "max_per_memory", memory.AutolinkMaxPerMemory))
	return 200, plan, err
}

func (s *Server) applyLinks(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	raw, ok := b["plan"].(map[string]any)
	if !ok {
		return 0, nil, errStatus(400, "plan: must be the object /links/suggest returned")
	}
	var plan memory.LinkPlan
	data, _ := json.Marshal(raw)
	if err := json.Unmarshal(data, &plan); err != nil {
		return 0, nil, errStatus(400, "plan: %v", err)
	}
	applied, skipped, err := s.store.ApplyLinkPlan(r.Context(), plan, bodyBool(b, "force"))
	var stale *memory.StalePlanError
	if errors.As(err, &stale) {
		return 0, nil, errStatus(409, "%s", err.Error())
	}
	return 200, map[string]any{"applied": applied, "skipped": skipped}, err
}

func factDict(m memory.Memory) map[string]any {
	out := memDict(m)
	out["fact_subject"], out["fact_predicate"], out["fact_object"] = m.FactSubject, m.FactPredicate, m.FactObject
	return out
}

func (s *Server) factAssert(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	var part [3]string
	for i, key := range []string{"subject", "predicate", "object"} {
		if part[i], err = requireStr(b, key); err != nil {
			return 0, nil, err
		}
	}
	var single *bool
	if v := b["single_valued"]; v != nil {
		flag, ok := v.(bool)
		if !ok {
			return 0, nil, errStatus(400, "single_valued: must be true or false")
		}
		single = &flag
	}
	res, err := s.store.FactAssert(r.Context(), part[0], part[1], part[2], memory.FactOpts{
		ValidFrom: timePtr(b["valid_from"]), SingleValued: single,
		Importance: bodyFloatPtr(b, "importance"), Trust: memory.TrustLevel(optStr(b, "trust")),
		Source: optStr(b, "source")})
	if err != nil {
		return 0, nil, err
	}
	status := 201
	if res.Action == "unchanged" {
		status = 200
	}
	return status, res.ToMap(factDict), nil
}

func (s *Server) factRetract(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	subject, err := requireStr(b, "subject")
	if err != nil {
		return 0, nil, err
	}
	predicate, err := requireStr(b, "predicate")
	if err != nil {
		return 0, nil, err
	}
	n, err := s.store.FactRetract(r.Context(), subject, predicate, optStr(b, "object"), timePtr(b["ended"]))
	return 200, map[string]any{"retracted": n}, err
}

func (s *Server) factQuery(r *http.Request) (int, any, error) {
	res, err := s.store.FactQuery(r.Context(), memory.FactQueryOpts{
		Subject: qsStr(r, "subject", ""), Predicate: qsStr(r, "predicate", ""),
		AsOf: timePtr(qsStr(r, "as_of", "")), IncludeHistory: qsBool(r, "include_history"),
		MinTrust: memory.TrustLevel(qsStr(r, "min_trust", ""))})
	if err != nil {
		return 0, nil, err
	}
	return 200, res.ToMap(factDict), nil
}

func (s *Server) factTimeline(r *http.Request) (int, any, error) {
	subject := qsStr(r, "subject", "")
	if subject == "" {
		return 0, nil, errStatus(400, "missing required parameter: subject")
	}
	mems, err := s.store.FactTimeline(r.Context(), subject, qsInt(r, "limit", memory.FactTimelineLimit))
	out := make([]map[string]any, len(mems))
	for i, m := range mems {
		out[i] = factDict(m)
	}
	return 200, map[string]any{"facts": out}, err
}
