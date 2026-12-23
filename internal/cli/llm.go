package cli

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/nexusriot/ai-houkai-go/internal/llm"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/timeparse"
)

// modelFlags choose the language model of a command that may ask one.
type modelFlags struct {
	spec           string
	acceptExternal bool
}

func (f *modelFlags) register(cmd *cobra.Command, specHelp, consentHelp string) {
	cmd.Flags().StringVar(&f.spec, "llm", "", specHelp)
	cmd.Flags().BoolVar(&f.acceptExternal, "accept-external-llm", false, consentHelp)
}

// build returns the model named by the flag or the config file. It fails when
// there is none, or when it would send memories off this machine without the
// user's agreement.
func (f *modelFlags) build(maxTokens int, otherwise string) (llm.LLM, error) {
	cfg, err := llm.LoadConfig()
	if err != nil {
		return nil, err
	}
	spec := f.spec
	if spec == "" {
		spec = cfg.Model
	}
	model, err := llm.Build(spec, maxTokens)
	if err != nil {
		return nil, err
	}
	if model == nil {
		return nil, fmt.Errorf("no model configured: pass --llm provider:model, or %s", otherwise)
	}
	return model, llm.RequireConsent(model, f.acceptExternal || cfg.AllowExternal)
}

// writePlan saves the plan of a two-step command.
func writePlan(path string, plan any, next string) error {
	if err := sidecar.WriteJSON(path, plan); err != nil {
		return err
	}
	fmt.Printf("Wrote %s. Review or edit it, then run: %s %s\n", path, next, path)
	return nil
}

func readPlan(path string, plan any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, plan); err != nil {
		return fmt.Errorf("%s is not a valid plan: %w", path, err)
	}
	return nil
}

// optTime parses a time flag; nil when it is empty.
func optTime(value string) (*float64, error) {
	ts, ok, err := timeparse.Parse(value)
	if err != nil || !ok {
		return nil, err
	}
	return &ts, nil
}

// optImportance is the value of --importance; nil when it was not given.
func optImportance(cmd *cobra.Command, value float32) (*float32, error) {
	if !cmd.Flags().Changed("importance") {
		return nil, nil
	}
	if !(value >= 0 && value <= 1) {
		return nil, fmt.Errorf("--importance must be between 0 and 1")
	}
	return &value, nil
}
