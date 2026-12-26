package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

// suggestCorecallLinks is `links suggest --corecall`: links proposed from
// which memories recalls returned together.
func suggestCorecallLinks(cmd *cobra.Command, minCount, maxLinks, maxPerMemory int, out string) error {
	p, err := storeFromCtx(cmd.Context()).PlanCorecallLinks(cmd.Context(), minCount, maxLinks, maxPerMemory)
	if err != nil {
		return err
	}
	for _, l := range p.Links {
		fmt.Printf("%4dx  %s %s\n       %s %s\n", l.Count, fmtID(l.Src), l.PreviewSrc, fmtID(l.Dst), l.PreviewDst)
	}
	if len(p.Links) == 0 {
		recalls := 0
		if p.Recalls != nil {
			recalls = *p.Recalls
		}
		fmt.Printf("Nothing to suggest from %d counted recall(s). Counting is off unless corecall = true "+
			"in the config file (or AI_HOUKAI_CORECALL=1).\n", recalls)
		return nil
	}
	if out == "" {
		return nil
	}
	return writePlan(out, p, "houkai links apply")
}
