package eval

import (
	"cmp"
	"math"
	"slices"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// HarvestedCase is one gold-set line made from use: the question, and either
// the memories that answer it or, when some were called wrong, a grade for
// each. It is written in the format LoadGoldset reads.
type HarvestedCase struct {
	Query       string         `json:"query"`
	RelevantIDs []string       `json:"relevant_ids,omitempty"`
	Judgments   map[string]int `json:"judgments,omitempty"`
	Tags        []string       `json:"tags,omitempty"`
}

// implicitHow is how a signal nobody gave outright was drawn ("opened", ...),
// or "".
func implicitHow(meta map[string]any) string {
	via, _ := meta["via"].(string)
	how, drawn := strings.CutPrefix(via, "implicit:")
	if !drawn {
		return ""
	}
	return how
}

// CasesFromFeedback makes gold-set lines from journaled feedback, one per
// question, in the order the questions were first asked.
//
// Memories that helped are what the question should find; those that were
// wrong are graded 0. The last word on a memory counts, and what was taken
// back does not. Memories not in known (deleted since) are left out, and so
// is a question nothing is known to answer. Feedback the store drew from use
// is left out unless implicit: a set made of it cannot check it.
func CasesFromFeedback(entries []memory.JournalEntry, known map[string]bool, implicit bool) []HarvestedCase {
	type word struct {
		id            string
		ts            float64
		query, signal string
		takenBack     bool
	}
	var said []word
	for _, e := range entries {
		switch {
		case e.Op == "feedback":
			query, _ := e.Meta["query"].(string)
			if query == "" || (!implicit && implicitHow(e.Meta) != "") {
				continue
			}
			signal, _ := e.Meta["signal"].(string)
			said = append(said, word{id: e.ID, ts: e.TS, query: query, signal: signal})
		case e.Op == "undo" && e.Meta["of_op"] == "feedback":
			of, _ := e.Meta["of"].(float64)
			for i := range said {
				if said[i].id == e.ID && said[i].ts == of {
					said[i].takenBack = true
				}
			}
		}
	}

	var queries []string
	verdicts := map[string]map[string]string{}
	order := map[string][]string{} // the memories of a question, first named first
	for _, w := range said {
		if w.takenBack || !known[w.id] {
			continue
		}
		if verdicts[w.query] == nil {
			verdicts[w.query] = map[string]string{}
			queries = append(queries, w.query)
		}
		if _, seen := verdicts[w.query][w.id]; !seen {
			order[w.query] = append(order[w.query], w.id)
		}
		verdicts[w.query][w.id] = w.signal
	}

	cases := []HarvestedCase{}
	for _, query := range queries {
		var helped, wrong []string
		for _, id := range order[query] {
			switch verdicts[query][id] {
			case string(memory.FeedbackHelpful):
				helped = append(helped, id)
			case string(memory.FeedbackWrong):
				wrong = append(wrong, id)
			}
		}
		switch {
		case len(helped) > 0 && len(wrong) > 0:
			grades := make(map[string]int, len(helped)+len(wrong))
			for _, id := range helped {
				grades[id] = 1
			}
			for _, id := range wrong {
				grades[id] = 0
			}
			cases = append(cases, HarvestedCase{Query: query, Judgments: grades})
		case len(helped) > 0:
			cases = append(cases, HarvestedCase{Query: query, RelevantIDs: helped})
		}
	}
	return cases
}

// CasesFromGaps makes gold-set lines from the gaps somebody closed by hand:
// the question, and the memory chosen as its answer. A gap the store closed by
// itself is left out (it is what such a set is there to check), and so is one
// reopened since or whose answer is gone (not in known).
//
// questions gives the text of gaps by id, for those opened before the first of
// entries: a gap closed within a window may be older than it.
func CasesFromGaps(entries []memory.JournalEntry, known map[string]bool, questions map[string]string) []HarvestedCase {
	asked := make(map[string]string, len(questions))
	for id, text := range questions {
		asked[id] = text
	}
	answers := map[string]string{}
	var order []string // the gaps closed, in the order they were last closed
	drop := func(gap string) {
		if _, closed := answers[gap]; closed {
			delete(answers, gap)
			order = slices.DeleteFunc(order, func(id string) bool { return id == gap })
		}
	}
	for _, e := range entries {
		switch {
		case e.Op == "remember" && e.After["source"] == memory.GapSource:
			asked[e.ID], _ = e.After["text"].(string)
		case e.Op == "supersede" && e.Actor != memory.GapActor:
			if _, isGap := asked[e.ID]; isGap {
				if _, closed := answers[e.ID]; !closed {
					order = append(order, e.ID)
				}
				answers[e.ID], _ = e.Meta["new_id"].(string)
			}
		case e.Op == "restore":
			drop(e.ID)
		}
	}
	cases := []HarvestedCase{}
	for _, gap := range order {
		if answer := answers[gap]; known[answer] && asked[gap] != "" {
			cases = append(cases, HarvestedCase{
				Query: asked[gap], RelevantIDs: []string{answer}, Tags: []string{memory.GapTag}})
		}
	}
	return cases
}

// SignalRow is how one kind of drawn signal compares with what was said
// outright. Rate is nil where there is nothing to compare.
type SignalRow struct {
	Signals  int      `json:"signals"`
	Compared int      `json:"compared"`
	Agree    int      `json:"agree"`
	Rate     *float64 `json:"rate"`
}

// SignalReport is what SignalAgreement found.
type SignalReport struct {
	Explicit int                  `json:"explicit"`
	Implicit int                  `json:"implicit"`
	By       map[string]SignalRow `json:"by"`
	Compared int                  `json:"compared"`
	Agree    int                  `json:"agree"`
	Rate     *float64             `json:"rate"`
}

// signalsAgainst are the drawn signals that speak against a memory.
var signalsAgainst = []string{"reasked", "superseded", "forgotten"}

// SignalAgreement reports how often feedback drawn from use says what people
// said outright.
//
// For every memory that has both, each kind of drawn signal is held against
// the last thing said outright about that memory: "opened", "linked" and
// "echoed" agree with "helpful"; "reasked", "superseded" and "forgotten" with
// "unhelpful" or "wrong". Feedback that was taken back does not count.
func SignalAgreement(entries []memory.JournalEntry) SignalReport {
	type moment struct {
		id string
		ts float64
	}
	standing := map[moment]memory.JournalEntry{}
	var order []moment
	for _, e := range entries {
		switch {
		case e.Op == "feedback":
			at := moment{e.ID, e.TS}
			if _, again := standing[at]; !again {
				order = append(order, at)
			}
			standing[at] = e
		case e.Op == "undo" && e.Meta["of_op"] == "feedback":
			of, _ := e.Meta["of"].(float64)
			delete(standing, moment{e.ID, of})
		}
	}
	said := make([]memory.JournalEntry, 0, len(standing))
	for _, at := range order {
		if e, ok := standing[at]; ok {
			said = append(said, e)
		}
	}
	slices.SortStableFunc(said, func(a, b memory.JournalEntry) int { return cmp.Compare(a.TS, b.TS) })

	outright := map[string]string{}
	drawn := map[string][]string{}
	report := SignalReport{By: map[string]SignalRow{}}
	for _, e := range said {
		if how := implicitHow(e.Meta); how != "" {
			drawn[how] = append(drawn[how], e.ID)
			report.Implicit++
		} else {
			outright[e.ID], _ = e.Meta["signal"].(string)
		}
	}
	report.Explicit = len(outright)
	rate := func(same, of int) *float64 {
		if of == 0 {
			return nil
		}
		r := math.Round(float64(same)/float64(of)*1e4) / 1e4
		return &r
	}
	for how, ids := range drawn {
		row := SignalRow{Signals: len(ids)}
		for _, id := range ids {
			verdict, both := outright[id]
			if !both {
				continue
			}
			row.Compared++
			if (verdict == string(memory.FeedbackHelpful)) == !slices.Contains(signalsAgainst, how) {
				row.Agree++
			}
		}
		row.Rate = rate(row.Agree, row.Compared)
		report.By[how] = row
		report.Compared, report.Agree = report.Compared+row.Compared, report.Agree+row.Agree
	}
	report.Rate = rate(report.Agree, report.Compared)
	return report
}
