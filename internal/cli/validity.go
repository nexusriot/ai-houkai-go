package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/prometheus"
	"github.com/nexusriot/ai-houkai-go/internal/timeparse"
)

// moment reads a --since-style option as a Unix timestamp: an ISO date, an
// epoch or a span such as 7d. It is nil when the option was not given, which
// is not the same as a 0 that was.
func moment(value, flag string) (*float64, error) {
	ts, given, err := timeparse.Parse(value)
	if err != nil {
		return nil, fmt.Errorf("invalid value for %s: %w", flag, err)
	}
	if !given {
		return nil, nil
	}
	return &ts, nil
}

// asOfMoment is moment for --as-of, where not given and 0 both mean now.
func asOfMoment(value string) (float64, error) {
	ts, err := moment(value, "--as-of")
	if err != nil || ts == nil {
		return 0, err
	}
	return *ts, nil
}

// validity is the pair of options that say when a memory was true in the
// world, shared by the commands that take them.
type validity struct{ from, until string }

func (v *validity) flags(cmd *cobra.Command, fromHelp, untilHelp string) {
	cmd.Flags().StringVar(&v.from, "valid-from", "", fromHelp)
	cmd.Flags().StringVar(&v.until, "valid-until", "", untilHelp)
}

func (v *validity) given() bool { return v.from != "" || v.until != "" }

func (v *validity) moments() (from, until *float64, err error) {
	if from, err = moment(v.from, "--valid-from"); err != nil {
		return nil, nil, err
	}
	until, err = moment(v.until, "--valid-until")
	return from, until, err
}

// editValidity sets a memory's validity window and nothing else: with these
// options `edit` leaves the editor closed.
func editValidity(cmd *cobra.Command, id string, v *validity) error {
	from, until, err := v.moments()
	if err != nil {
		return err
	}
	m, err := storeFromCtx(cmd.Context()).Edit(cmd.Context(), id,
		memory.EditOpts{ValidFrom: from, ValidUntil: until})
	if err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), m.ID)
	return nil
}

// printPrometheus writes the store's metrics in the Prometheus text format.
func printPrometheus(cmd *cobra.Command, metrics map[string]any) error {
	quota, err := storeFromCtx(cmd.Context()).QuotaStatus(cmd.Context())
	if err != nil {
		return err
	}
	_, err = fmt.Fprint(cmd.OutOrStdout(), prometheus.Render(metrics, quota))
	return err
}
