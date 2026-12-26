package mcpserver

import (
	"context"
	"encoding/json"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/sanitize"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
	"github.com/nexusriot/ai-houkai-go/internal/timeparse"
)

// typed adapts a handler with decoded arguments. An error is reported as a
// result with "error" added to onErr, so the model can read and correct it.
func typed[T any](onErr map[string]any, fn func(context.Context, T) (any, error)) server.ToolHandlerFunc {
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args T
		err := req.BindArguments(&args)
		var out any
		if err == nil {
			out, err = fn(ctx, args)
		}
		if err != nil {
			if _, full := memory.AsQuotaExceeded(err); full {
				return errResult(err), nil // the same on every tool that writes
			}
			res := map[string]any{"error": err.Error()}
			for k, v := range onErr {
				res[k] = v
			}
			return jsonText(res), nil
		}
		return jsonText(out), nil
	}
}

func or[T any](v *T, def T) T {
	if v == nil {
		return def
	}
	return *v
}

func sanitizeArg(req mcp.CallToolRequest) bool {
	return req.GetBool("sanitize_query", sanitize.RemoteDefault())
}

func stringItems() mcp.PropertyOption { return mcp.Items(map[string]any{"type": "string"}) }

// addSourceTools registers filing of long texts, the diary, checkpoints and
// what a session starts with.
func addSourceTools(s *server.MCPServer, store *memory.MemoryStore) {
	type ingestArgs struct {
		Text           string            `json:"text"`
		Source         string            `json:"source"`
		Type           memory.MemoryType `json:"type"`
		Tags           []string          `json:"tags"`
		Importance     *float32          `json:"importance"`
		Trust          memory.TrustLevel `json:"trust"`
		Chunker        string            `json:"chunker"`
		MaxChars       *int              `json:"max_chars"`
		MinChars       *int              `json:"min_chars"`
		Classify       bool              `json:"classify"`
		OnStale        string            `json:"on_stale"`
		RestoreMissing bool              `json:"restore_missing"`
		MaxChunks      *int              `json:"max_chunks"`
		Card           bool              `json:"card"`
		DryRun         bool              `json:"dry_run"`
	}
	s.AddTool(mcp.NewTool("ingest",
		mcp.WithDescription("File a long text as many memories, or refresh one filed before. Call it "+
			"again with the same source after the text changes: only new chunks are stored, unchanged "+
			"ones keep their ids, and stale ones go to the trash. A large text returns complete=false: "+
			"repeat the same call until it is true."),
		mcp.WithString("text", mcp.Required(), mcp.Description("The content itself; no file is read")),
		mcp.WithString("source", mcp.Required(), mcp.Description("A name you choose, as \"text:<id>\" (e.g. \"text:runbook\"). Only a label")),
		mcp.WithString("type", mcp.Description("episodic (default) | semantic | procedural | feedback")),
		mcp.WithArray("tags", mcp.Description("Tags for every chunk"), stringItems()),
		mcp.WithNumber("importance", mcp.Description("0.0–1.0")),
		mcp.WithString("trust", mcp.Description("trusted | reported (default) | untrusted")),
		mcp.WithString("chunker", mcp.Description("markdown (default, by paragraph) | exchange (by question and answer, where lines starting \"> \" are the user's)")),
		mcp.WithNumber("max_chars", mcp.Description("Longest chunk, in characters")),
		mcp.WithNumber("min_chars", mcp.Description("Shortest chunk kept (default: 30)")),
		mcp.WithBoolean("classify", mcp.Description("Tag decisions, preferences, milestones and problems")),
		mcp.WithString("on_stale", mcp.Description("trash (default) | supersede | keep")),
		mcp.WithBoolean("restore_missing", mcp.Description("Also store chunks again that decay or a merge removed")),
		mcp.WithNumber("max_chunks", mcp.Description("Most chunks to store in this call")),
		mcp.WithBoolean("card", mcp.Description("Also keep one short index memory for the source, linked to its chunks")),
		mcp.WithBoolean("dry_run", mcp.Description("Report without writing")),
	), typed(map[string]any{"complete": false}, func(ctx context.Context, a ingestArgs) (any, error) {
		limit := min(or(a.MaxChunks, memory.IngestRemoteMaxChunks), memory.IngestRemoteMaxChunks)
		return store.Ingest(ctx, a.Text, memory.IngestOpts{
			IngestCommon: memory.IngestCommon{Tags: a.Tags, Classify: a.Classify, OnStale: a.OnStale,
				RestoreMissing: a.RestoreMissing, DryRun: a.DryRun, MaxChunks: &limit, Card: a.Card},
			Source: a.Source, Type: a.Type, Importance: a.Importance, Trust: a.Trust,
			Chunker: a.Chunker, MaxChars: a.MaxChars, MinChars: a.MinChars,
		})
	}))

	type listArgs struct {
		Prefix string `json:"prefix"`
	}
	s.AddTool(mcp.NewTool("list_sources",
		mcp.WithDescription("Sources filed with ingest, most recent first."),
		mcp.WithString("prefix", mcp.Description("Only sources starting with this, e.g. \"text:\"")),
	), typed(nil, func(_ context.Context, a listArgs) (any, error) {
		found, err := store.ListSources(a.Prefix)
		if found == nil {
			found = []memory.SourceStatus{}
		}
		return found, err
	}))

	type forgetArgs struct {
		Source string `json:"source"`
		DryRun *bool  `json:"dry_run"`
		Hard   bool   `json:"hard"`
	}
	s.AddTool(mcp.NewTool("forget_source",
		mcp.WithDescription("Remove every memory filed from one source. Reports the count only unless "+
			"dry_run=false. Removed memories go to the trash; hard=true deletes them for good."),
		mcp.WithString("source", mcp.Required(), mcp.Description("The source, as list_sources shows it")),
		mcp.WithBoolean("dry_run", mcp.Description("Only count (default: true)")),
		mcp.WithBoolean("hard", mcp.Description("Delete instead of trashing")),
	), typed(map[string]any{"removed": 0}, func(ctx context.Context, a forgetArgs) (any, error) {
		dry := or(a.DryRun, true)
		n, err := store.ForgetSource(ctx, a.Source, dry, a.Hard)
		key := "removed"
		if dry {
			key = "would_remove"
		}
		return map[string]any{"source": a.Source, "dry_run": dry, key: n}, err
	}))

	type checkpointArgs struct {
		Items     []json.RawMessage `json:"items"`
		Diary     json.RawMessage   `json:"diary"`
		Threshold *float32          `json:"dedup_threshold"`
	}
	s.AddTool(mcp.NewTool("checkpoint",
		mcp.WithDescription("Save what a session produced: several memories and one diary entry. An item "+
			"the store already has, exactly or nearly (dedup_threshold), is counted under duplicates; one "+
			"that seems to contradict a memory is stored and listed under conflicts for you to resolve "+
			"with supersede."),
		mcp.WithArray("items", mcp.Required(), mcp.Description("Objects with \"text\" and the other remember fields"),
			mcp.Items(map[string]any{"type": "object"})),
		mcp.WithObject("diary", mcp.Description("{agent, entry, topic?, project?, importance?, idempotency_key?}")),
		mcp.WithNumber("dedup_threshold", mcp.Description("Similarity that counts as the same memory (default: 0.90)")),
	), typed(map[string]any{"added": 0}, func(ctx context.Context, a checkpointArgs) (any, error) {
		return store.CheckpointJSON(ctx, a.Items, a.Diary, or(a.Threshold, memory.CheckpointDedup))
	}))

	type diaryArgs struct {
		Agent          string   `json:"agent"`
		Entry          string   `json:"entry"`
		Topic          string   `json:"topic"`
		Project        string   `json:"project"`
		Importance     *float32 `json:"importance"`
		IdempotencyKey string   `json:"idempotency_key"`
	}
	s.AddTool(mcp.NewTool("diary_write",
		mcp.WithDescription("Append an entry to an agent's diary: what you did, learned or left open."),
		mcp.WithString("agent", mcp.Required(), mcp.Description("Whose diary, e.g. your client's name")),
		mcp.WithString("entry", mcp.Required(), mcp.Description("The text")),
		mcp.WithString("topic", mcp.Description("What it is about")),
		mcp.WithString("project", mcp.Description("The project it belongs to")),
		mcp.WithNumber("importance", mcp.Description("0.0–1.0")),
		mcp.WithString("idempotency_key", mcp.Description("Repeat a call with the same key and nothing is added")),
	), typed(map[string]any{"stored": false}, func(ctx context.Context, a diaryArgs) (any, error) {
		m, created, err := store.DiaryWrite(ctx, memory.DiaryEntry{Agent: a.Agent, Entry: a.Entry,
			Topic: a.Topic, Project: a.Project, Importance: a.Importance, IdempotencyKey: a.IdempotencyKey})
		return map[string]any{"id": m.ID, "stored": created, "source": m.Source}, err
	}))

	type diaryReadArgs struct {
		Agent   string `json:"agent"`
		LastN   *int   `json:"last_n"`
		Project string `json:"project"`
		Since   string `json:"since"`
	}
	s.AddTool(mcp.NewTool("diary_read",
		mcp.WithDescription("An agent's latest diary entries, newest first."),
		mcp.WithString("agent", mcp.Required(), mcp.Description("Whose diary")),
		mcp.WithNumber("last_n", mcp.Description("How many (default: 10)")),
		mcp.WithString("project", mcp.Description("Only entries of this project")),
		mcp.WithString("since", mcp.Description("Epoch seconds, an ISO-8601 date, or a span like \"7d\"")),
	), typed(nil, func(ctx context.Context, a diaryReadArgs) (any, error) {
		since, _, err := timeparse.Parse(a.Since)
		if err != nil {
			return nil, err
		}
		mems, err := store.DiaryRead(ctx, a.Agent, or(a.LastN, 10), a.Project, since)
		out := make([]map[string]any, len(mems))
		for i, m := range mems {
			out[i] = map[string]any{"id": m.ID, "created_at": m.CreatedAt, "text": m.Text,
				"tags": m.Tags, "trust": memory.TrustOrDefault(m.Trust)}
		}
		return out, err
	}))

	type wakeupArgs struct {
		TokenBudget *int              `json:"token_budget"`
		Project     string            `json:"project"`
		MinTrust    memory.TrustLevel `json:"min_trust"`
	}
	s.AddTool(mcp.NewTool("wakeup",
		mcp.WithDescription("Context to start a session with: who the user is, their standing "+
			"instructions, the strongest memories and the last diary entry. Call it once, first, unless "+
			"the client already showed you this block."),
		mcp.WithNumber("token_budget", mcp.Description("Size of the block (default: 400)")),
		mcp.WithString("project", mcp.Description("Leave out memories tagged for a different project")),
		mcp.WithString("min_trust", mcp.Description("trusted | reported (default) | untrusted")),
	), typed(nil, func(ctx context.Context, a wakeupArgs) (any, error) {
		p, err := store.WakeupPack(ctx, memory.WakeupOpts{
			TokenBudget: or(a.TokenBudget, memory.WakeupBudget), Project: a.Project, MinTrust: a.MinTrust})
		return map[string]any{"text": p.Text, "used_tokens": p.UsedTokens,
			"overhead_tokens": p.OverheadTokens, "truncated": p.Truncated, "ids": p.IDs()}, err
	}))

	s.AddTool(mcp.NewTool("spool_status",
		mcp.WithDescription("Is what the client hooks saved being filed? Counts of waiting and failed "+
			"jobs, whether a server is draining them, and when that last happened."),
	), typed(nil, func(context.Context, struct{}) (any, error) {
		cfg := store.Config()
		return spool.GetStatus(cfg.Path, cfg.Collection)
	}))
}

// addLinkPlanTools registers linking by shared names, in two steps.
func addLinkPlanTools(s *server.MCPServer, store *memory.MemoryStore) {
	type suggestArgs struct {
		MaxLinks     *int   `json:"max_links"`
		MaxPerMemory *int   `json:"max_per_memory"`
		Basis        string `json:"basis"`
		MinCount     *int   `json:"min_count"`
	}
	s.AddTool(mcp.NewTool("suggest_links",
		mcp.WithDescription("Propose links between memories that mention the same names; writes nothing. "+
			"Review the plan, drop what does not belong together, and pass the rest to apply_links. An "+
			"empty plan usually means no entities are recorded. basis=\"corecall\" proposes instead from "+
			"use: pairs that recalls returned together at least min_count times. Empty unless the store "+
			"counts that (corecall = true in the config file, or AI_HOUKAI_CORECALL=1)."),
		mcp.WithNumber("max_links", mcp.Description("Most links to propose")),
		mcp.WithNumber("max_per_memory", mcp.Description("Most links for one memory")),
		mcp.WithString("basis", mcp.Description("entities (default) | corecall")),
		mcp.WithNumber("min_count", mcp.Description("With basis=corecall: times seen together (default: 3)")),
	), typed(map[string]any{"links": []any{}}, func(ctx context.Context, a suggestArgs) (any, error) {
		return store.SuggestLinks(ctx, a.Basis, or(a.MinCount, memory.CorecallMinCount),
			or(a.MaxLinks, memory.AutolinkMaxLinks), or(a.MaxPerMemory, memory.AutolinkMaxPerMemory))
	}))

	type applyArgs struct {
		Plan  memory.LinkPlan `json:"plan"`
		Force bool            `json:"force"`
	}
	s.AddTool(mcp.NewTool("apply_links",
		mcp.WithDescription("Create the links in a plan from suggest_links. Refused when memories changed "+
			"since the plan was made; force=true applies what still can be. Each link is journaled and can "+
			"be undone on its own."),
		mcp.WithObject("plan", mcp.Required(), mcp.Description("The plan, possibly with links removed")),
		mcp.WithBoolean("force", mcp.Description("Apply although the store changed")),
	), typed(map[string]any{"applied": 0}, func(ctx context.Context, a applyArgs) (any, error) {
		applied, skipped, err := store.ApplyLinkPlan(ctx, a.Plan, a.Force)
		return map[string]any{"applied": applied, "skipped": skipped}, err
	}))
}

func factRecord(m memory.Memory) map[string]any {
	out := memRecord(m)
	out["fact_subject"], out["fact_predicate"], out["fact_object"] = m.FactSubject, m.FactPredicate, m.FactObject
	return out
}

// addFactTools registers values that replace each other over time.
func addFactTools(s *server.MCPServer, store *memory.MemoryStore) {
	type assertArgs struct {
		Subject      string            `json:"subject"`
		Predicate    string            `json:"predicate"`
		Object       string            `json:"object"`
		ValidFrom    *float64          `json:"valid_from"`
		SingleValued *bool             `json:"single_valued"`
		Importance   *float32          `json:"importance"`
		Trust        memory.TrustLevel `json:"trust"`
		Source       string            `json:"source"`
	}
	s.AddTool(mcp.NewTool("fact_assert",
		mcp.WithDescription("State a value that replaces the previous one, e.g. (\"api\", \"owns\", \"Ana\"). "+
			"The old value ends when this one starts and stays answerable by as_of. Prefer a known "+
			"predicate: works_on, owns, depends_on, uses, decided, status, located_in, prefers, measured. "+
			"If predicate_in_vocabulary is false, consider one of the suggestions next time."),
		mcp.WithString("subject", mcp.Required(), mcp.Description("What the fact is about")),
		mcp.WithString("predicate", mcp.Required(), mcp.Description("The relation")),
		mcp.WithString("object", mcp.Required(), mcp.Description("The value")),
		mcp.WithNumber("valid_from", mcp.Description("Unix time it became true (default: now); not before the open value")),
		mcp.WithBoolean("single_valued", mcp.Description("false adds beside the values already there")),
		mcp.WithNumber("importance", mcp.Description("0.0–1.0")),
		mcp.WithString("trust", mcp.Description("trusted (default) | reported | untrusted")),
		mcp.WithString("source", mcp.Description("Provenance label")),
	), typed(map[string]any{"action": "rejected"}, func(ctx context.Context, a assertArgs) (any, error) {
		r, err := store.FactAssert(ctx, a.Subject, a.Predicate, a.Object, memory.FactOpts{
			ValidFrom: a.ValidFrom, SingleValued: a.SingleValued, Importance: a.Importance,
			Trust: a.Trust, Source: a.Source})
		if err != nil {
			return nil, err
		}
		return r.ToMap(factRecord), nil
	}))

	type retractArgs struct {
		Subject   string   `json:"subject"`
		Predicate string   `json:"predicate"`
		Object    string   `json:"object"`
		Ended     *float64 `json:"ended"`
	}
	s.AddTool(mcp.NewTool("fact_retract",
		mcp.WithDescription("End a fact that no longer holds and has no new value; deletes nothing."),
		mcp.WithString("subject", mcp.Required(), mcp.Description("What the fact is about")),
		mcp.WithString("predicate", mcp.Required(), mcp.Description("The relation")),
		mcp.WithString("object", mcp.Description("The value; omit to end every open one")),
		mcp.WithNumber("ended", mcp.Description("Unix time it stopped being true (default: now)")),
	), typed(map[string]any{"retracted": 0}, func(ctx context.Context, a retractArgs) (any, error) {
		n, err := store.FactRetract(ctx, a.Subject, a.Predicate, a.Object, a.Ended)
		return map[string]any{"retracted": n}, err
	}))

	type queryArgs struct {
		Subject        string            `json:"subject"`
		Predicate      string            `json:"predicate"`
		AsOf           *float64          `json:"as_of"`
		IncludeHistory bool              `json:"include_history"`
		MinTrust       memory.TrustLevel `json:"min_trust"`
	}
	s.AddTool(mcp.NewTool("fact_query",
		mcp.WithDescription("Facts that hold now, or held at as_of. If the subject is ambiguous, "+
			"candidates lists the full names to choose from."),
		mcp.WithString("subject", mcp.Description("What the facts are about")),
		mcp.WithString("predicate", mcp.Description("Only this relation")),
		mcp.WithNumber("as_of", mcp.Description("Unix time to answer for (default: now)")),
		mcp.WithBoolean("include_history", mcp.Description("Also return what no longer holds, or not yet")),
		mcp.WithString("min_trust", mcp.Description("trusted | reported | untrusted")),
	), typed(map[string]any{"active": []any{}}, func(ctx context.Context, a queryArgs) (any, error) {
		r, err := store.FactQuery(ctx, memory.FactQueryOpts{Subject: a.Subject, Predicate: a.Predicate,
			AsOf: a.AsOf, IncludeHistory: a.IncludeHistory, MinTrust: a.MinTrust})
		if err != nil {
			return nil, err
		}
		return r.ToMap(factRecord), nil
	}))

	type timelineArgs struct {
		Subject string `json:"subject"`
		Limit   *int   `json:"limit"`
	}
	s.AddTool(mcp.NewTool("fact_timeline",
		mcp.WithDescription("Every fact recorded about a subject, oldest first, ended ones included."),
		mcp.WithString("subject", mcp.Required(), mcp.Description("What the facts are about")),
		mcp.WithNumber("limit", mcp.Description("Most facts to return (default: 100)")),
	), typed(nil, func(ctx context.Context, a timelineArgs) (any, error) {
		mems, err := store.FactTimeline(ctx, a.Subject, or(a.Limit, memory.FactTimelineLimit))
		out := make([]map[string]any, len(mems))
		for i, m := range mems {
			out[i] = factRecord(m)
		}
		return out, err
	}))
}

// entityWeight sets the entity channel on w, starting from the defaults when w
// is unset.
func entityWeight(w memory.HybridWeights, entity *float32) memory.HybridWeights {
	if entity == nil {
		return w
	}
	if w == (memory.HybridWeights{}) {
		w = memory.DefaultWeights()
	}
	w.Entity = *entity
	return w
}
