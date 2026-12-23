package cli

// Ingest command — file documents and agent transcripts as memories.

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/embed"
	"github.com/nexusriot/ai-houkai-go/internal/ingest"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/transcripts"
)

var textSuffixes = []string{".md", ".markdown", ".txt", ".rst"}

// expandInputs turns directories into the text files under them, hidden ones
// excluded.
func expandInputs(paths []string) ([]string, error) {
	var out []string
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			out = append(out, p)
			continue
		}
		// WalkDir does not enter a root that is itself a link.
		if p, err = filepath.EvalSymlinks(p); err != nil {
			return nil, err
		}
		err = filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if path != p && strings.HasPrefix(d.Name(), ".") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if slices.Contains(textSuffixes, strings.ToLower(filepath.Ext(path))) {
				if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
					out = append(out, path)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// findTranscripts returns the conversations in data, or nil when it is to be
// read as text.
func findTranscripts(data []byte, format string) ([]transcripts.NormalizedTranscript, error) {
	if format == "markdown" {
		return nil, nil
	}
	formats := transcripts.Formats()
	if format == "auto" {
		// "> " quoting is ordinary markdown, so it takes --format transcript
		// to read a file that way.
		formats = slices.DeleteFunc(slices.Clone(formats), func(f string) bool { return f == "plain" })
	}
	found, err := transcripts.NormalizeTranscripts(data, "", formats...)
	var unknown *transcripts.UnknownTranscriptFormat
	if format == "auto" && errors.As(err, &unknown) {
		return nil, nil
	}
	return found, err
}

type plannedChunk struct {
	label, text string
	importance  float32
}

func listPlan(plan []plannedChunk, inputs int) {
	for i, p := range plan {
		line, _, _ := strings.Cut(strings.TrimSpace(p.text), "\n")
		if r := []rune(line); len(r) > 70 {
			line = string(r[:70])
		}
		fmt.Printf("  [%3d] %.2f  %s: %s\n", i+1, p.importance, p.label, line)
	}
	fmt.Printf("\n%d chunk(s) from %d input(s).\n", len(plan), inputs)
}

func ingestReport(r memory.IngestResult) string {
	text := fmt.Sprintf("%s  %s: %d added, %d kept, %d retired, %d removed",
		r.Source, r.Status, r.Added, r.Kept, r.Retired, r.Removed)
	if !r.Complete {
		text += " (incomplete: run again to continue)"
	}
	if len(r.Transforms) > 0 {
		text += " [" + strings.Join(r.Transforms, ", ") + "]"
	}
	return text
}

// adoptLegacy trashes the untracked rows an older ingest wrote under label.
func adoptLegacy(ctx context.Context, store *memory.MemoryStore, label string) (int, error) {
	rows, err := store.ListRecentPage(ctx, memory.ListRecentOpts{IncludeSuperseded: true, IncludeExpired: true})
	if err != nil {
		return 0, err
	}
	var old []string
	for _, m := range rows {
		if m.Source == label && m.ChunkIndex < 0 {
			old = append(old, m.ID)
		}
	}
	gone, err := store.TrashMany(ctx, old)
	return len(gone), err
}

// ingestJob files one source, using ready-made vectors where it has them.
type ingestJob func(dry bool, vectors map[string][]float32) (memory.IngestResult, error)

// embedAhead embeds the texts of job i together with those of the jobs after
// it, as many as fit one request, so that many small files do not take a
// request each. It returns the vectors to use, had when they still cover job i.
func embedAhead(ctx context.Context, store *memory.MemoryStore, fresh [][]string, i int,
	had map[string][]float32) (map[string][]float32, error) {
	const batch = 128
	if len(fresh[i]) == 0 || had[fresh[i][0]] != nil {
		return had, nil
	}
	var texts []string
	seen, sources := map[string]bool{}, 0
	for _, more := range fresh[i:] {
		if len(texts)+len(more) > batch {
			break
		}
		if len(more) > 0 {
			sources++
		}
		for _, t := range more {
			if !seen[t] {
				seen[t] = true
				texts = append(texts, t)
			}
		}
	}
	if sources < 2 {
		return nil, nil // the job does as well by itself
	}
	vecs, err := store.EmbedTexts(ctx, texts)
	if embed.IsRefused(err) {
		return nil, nil // let the job with the bad text report it
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string][]float32, len(texts))
	for n, t := range texts {
		out[t] = vecs[n]
	}
	return out, nil
}

// confirmIngest asks on the terminal when stdin carried the text.
func confirmIngest(prompt string, fromStdin bool) bool {
	if !fromStdin {
		return Confirm(prompt)
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, "No terminal to confirm on; pass --yes.")
		return false
	}
	defer tty.Close()
	fmt.Fprintf(tty, "%s [y/N] ", prompt)
	answer, _ := bufio.NewReader(tty).ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(answer), "y")
}

func newIngestCmd() *cobra.Command {
	var memType, source, format, onStale, adopt, cardMode string
	var tags []string
	var importance float32
	var autoImportance, dryRun, yes, idempotent, classify, restoreMissing bool
	var maxChars, minChars, maxChunks int
	var model modelFlags

	cmd := &cobra.Command{
		Use:   "ingest [files...]",
		Short: "File documents and transcripts as memories, one per chunk",
		Long: `File documents and transcripts as memories, one per chunk.

Each file is tracked: ingest it again after an edit and only the changed
chunks are written. Documents are split on blank lines, with headings kept
attached and long paragraphs re-packed on sentence boundaries. Transcripts
are split by question and answer, with credentials redacted. Directories
stand for the text files under them. Omit files (or pass '-') to read stdin.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			store, cfg := storeFromCtx(ctx), cfgFromCtx(ctx)
			imp, err := optImportance(cmd, importance)
			if err != nil {
				return err
			}
			if !slices.Contains([]string{"auto", "markdown", "transcript"}, format) {
				return fmt.Errorf("--format must be one of: auto, markdown, transcript")
			}
			if !slices.Contains([]string{"off", "on", "llm"}, cardMode) {
				return fmt.Errorf("--cards must be one of: off, on, llm")
			}
			if source != "" && (adopt != "" || cardMode != "off" || classify || restoreMissing ||
				maxChunks > 0 || format == "transcript" || onStale != memory.StaleTrash) {
				return fmt.Errorf("an untracked --source label cannot be combined with --format transcript, " +
					"--classify, --on-stale, --restore-missing, --max-chunks, --cards or --adopt-legacy")
			}
			common := memory.IngestCommon{Tags: tags, Classify: classify, OnStale: onStale,
				RestoreMissing: restoreMissing, Card: cardMode != "off"}
			if cmd.Flags().Changed("max-chunks") {
				if maxChunks < 1 {
					return fmt.Errorf("--max-chunks must be at least 1")
				}
				common.MaxChunks = &maxChunks
			}
			if cardMode == "llm" && !dryRun {
				m, err := model.build(400, "--cards on")
				if err != nil {
					return err
				}
				common.CardTopics = memory.ModelTopics(m)
			}

			type input struct {
				label, id string
				body      []byte
			}
			var inputs []input
			fromStdin := len(args) == 0 || (len(args) == 1 && args[0] == "-")
			if fromStdin {
				body, err := io.ReadAll(os.Stdin)
				if err != nil {
					return err
				}
				if strings.TrimSpace(string(body)) == "" {
					return fmt.Errorf("no input provided")
				}
				sum := sha256.Sum256(body)
				inputs = append(inputs, input{"stdin", "stdin:" + hex.EncodeToString(sum[:])[:12], body})
			} else {
				files, err := expandInputs(args)
				if err != nil {
					return err
				}
				for _, f := range files {
					body, err := os.ReadFile(f)
					if err != nil {
						return err
					}
					inputs = append(inputs, input{filepath.Base(f), "file:" + sidecar.RealPath(f), body})
				}
			}
			if adopt != "" && len(inputs) != 1 {
				return fmt.Errorf("--adopt-legacy needs exactly one file")
			}

			auto := imp == nil && (autoImportance || cfg.DefaultImportance.Auto)
			fixed := cfg.DefaultImportance.Value
			if imp != nil {
				fixed = *imp
			}
			score := func(text string, t memory.MemoryType) float32 {
				if auto {
					return memory.ScoreImportance(text, t, tags)
				}
				return fixed
			}

			var plan []plannedChunk
			var jobs []ingestJob
			for _, in := range inputs {
				found, err := findTranscripts(in.body, format)
				if err != nil {
					return fmt.Errorf("%s: %w", in.label, err)
				}
				if found != nil && source != "" {
					// Stored as raw text it would keep the credentials in it.
					return fmt.Errorf("%s is a transcript: ingest it without --source, "+
						"or as plain text with --format markdown", in.label)
				}
				if found != nil {
					for _, t := range found {
						chunks, _ := ingest.ChunkExchanges(t.Turns,
							ingest.DefaultMaxChars(ingest.ChunkerExchange), ingest.DefaultMinChars)
						for _, c := range chunks {
							plan = append(plan, plannedChunk{in.label, c.Text, min(
								memory.ScoreImportance(c.Text, memory.Episodic, tags), memory.TranscriptMaxImportance)})
						}
						jobs = append(jobs, func(dry bool, vectors map[string][]float32) (memory.IngestResult, error) {
							o := common
							o.DryRun, o.Vectors = dry, vectors
							return store.IngestTranscript(ctx, t, o)
						})
					}
					continue
				}
				text := strings.ToValidUTF8(string(in.body), "\uFFFD")
				for _, c := range ingest.ChunkText(text, maxChars, max(minChars, 1)) {
					plan = append(plan, plannedChunk{in.label, c, score(c, memory.MemoryType(memType))})
				}
				jobs = append(jobs, func(dry bool, vectors map[string][]float32) (memory.IngestResult, error) {
					o := memory.IngestOpts{IngestCommon: common, Source: in.id,
						Type: memory.MemoryType(memType), AutoImportance: auto,
						Trust: memory.TrustTrusted, MaxChars: &maxChars, MinChars: &minChars}
					if !auto {
						o.Importance = &fixed
					}
					o.DryRun, o.Vectors = dry, vectors
					return store.Ingest(ctx, text, o)
				})
			}

			if source != "" {
				return ingestUntracked(ctx, store, plan, source, memory.MemoryType(memType), tags,
					len(inputs), idempotent, dryRun, yes, fromStdin)
			}

			var fresh [][]string // per job, the texts to embed
			run := func(dry bool) (added, removed int, complete bool, lines []string, err error) {
				complete = true
				var vectors map[string][]float32
				for i, job := range jobs {
					if dry {
						vectors = nil
					} else if vectors, err = embedAhead(ctx, store, fresh, i, vectors); err != nil {
						return added, removed, false, lines, err
					}
					r, err := job(dry, vectors)
					if err != nil {
						return added, removed, false, lines, err
					}
					if dry {
						fresh = append(fresh, r.NewTexts)
					}
					added, removed, complete = added+r.Added, removed+r.Removed, complete && r.Complete
					lines = append(lines, ingestReport(r))
				}
				return
			}
			added, removed, _, lines, err := run(true)
			if err != nil {
				return err
			}
			if len(plan) == 0 && removed == 0 {
				fmt.Println("Nothing to ingest (all chunks below --min-chars?).")
				return nil
			}
			listPlan(plan, len(inputs))
			for _, l := range lines {
				fmt.Println("  " + l)
			}
			if dryRun {
				fmt.Println("Dry-run — nothing written.")
				return nil
			}
			if added+removed > 0 && !yes && !confirmIngest(
				fmt.Sprintf("Store %d memories and retire %d?", added, removed), fromStdin) {
				fmt.Println("Aborted.")
				return nil
			}
			added, _, complete, _, err := run(false)
			if err != nil {
				return err
			}
			fmt.Printf("Stored %d memories.\n", added)
			if !complete {
				fmt.Println("Not finished: run the same command again to continue.")
			} else if adopt != "" {
				defer store.AsActor("ingest")()
				n, err := adoptLegacy(ctx, store, adopt)
				if err != nil {
					return err
				}
				fmt.Printf("Trashed %d untracked memories labelled %q.\n", n, adopt)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVarP(&memType, "type", "t", "episodic", "episodic|semantic|procedural|feedback")
	f.StringSliceVarP(&tags, "tag", "g", nil, "Tag (repeatable)")
	// No -s shorthand: it would collide with the persistent --store flag.
	f.StringVar(&source, "source", "",
		"Store untracked chunks under this label instead of tracking the file; a repeat run stores them again")
	f.Float32VarP(&importance, "importance", "i", 0, "Importance 0.0–1.0")
	f.BoolVar(&autoImportance, "auto-importance", false, "Score each chunk heuristically")
	f.BoolVar(&idempotent, "idempotent", false,
		"With --source: skip chunks whose normalised text already exists (tracked files always do)")
	f.IntVar(&maxChars, "max-chars", 500, "Max chunk size")
	f.IntVar(&minChars, "min-chars", 30, "Drop chunks shorter than this")
	f.StringVar(&format, "format", "auto",
		"auto | markdown | transcript. auto recognises agent transcripts and chat exports")
	f.BoolVar(&classify, "classify", false, "Tag decisions, preferences, milestones and problems")
	f.StringVar(&onStale, "on-stale", memory.StaleTrash,
		"What to do with chunks no longer in the source: trash | supersede | keep")
	f.BoolVar(&restoreMissing, "restore-missing", false, "File again the chunks that decay or a merge has removed")
	f.IntVar(&maxChunks, "max-chunks", 0, "Add at most this many chunks per input")
	f.StringVar(&adopt, "adopt-legacy", "",
		"Then trash the untracked chunks an older ingest stored under this label (e.g. ingest:notes.md)")
	f.StringVar(&cardMode, "cards", "off",
		"Keep one index memory per source: off | on | llm (topics written by a model)")
	model.register(cmd, "provider:model for --cards llm (default: [llm] model)", "Agree to send the text off this machine")
	f.BoolVar(&dryRun, "dry-run", false, "Show chunks without writing")
	f.BoolVarP(&yes, "yes", "y", false, "Skip confirmation")
	return cmd
}

// ingestUntracked is a plain bulk write under a caller-chosen label: no
// ledger, no update.
func ingestUntracked(ctx context.Context, store *memory.MemoryStore, plan []plannedChunk, source string,
	memType memory.MemoryType, tags []string, inputs int, idempotent, dryRun, yes, fromStdin bool) error {

	if len(plan) == 0 {
		fmt.Println("Nothing to ingest (all chunks below --min-chars?).")
		return nil
	}
	listPlan(plan, inputs)
	if dryRun {
		fmt.Println("Dry-run — nothing written.")
		return nil
	}
	if !yes && !confirmIngest(fmt.Sprintf("Store %d memories?", len(plan)), fromStdin) {
		fmt.Println("Aborted.")
		return nil
	}
	defer store.AsActor("ingest")()
	batch := make([]memory.RememberItem, len(plan))
	for i, p := range plan {
		batch[i] = memory.RememberItem{Text: p.text, RememberOpts: memory.RememberOpts{
			Type: memType, Tags: tags, Importance: memory.Float32Ptr(p.importance), Source: source}}
	}
	// PolicyIgnore: near-duplicate chunks (shared headings, boilerplate) are
	// normal in source material and are not assertions to reconcile.
	if _, err := store.RememberMany(ctx, batch, 128, memory.PolicyIgnore, idempotent); err != nil {
		return err
	}
	fmt.Printf("Stored %d memories.\n", len(plan))
	return nil
}
