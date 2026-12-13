package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/magraef/kiln/internal/pipeline"
	"github.com/magraef/kiln/internal/pkgmodel"
	"github.com/spf13/cobra"
	"sigs.k8s.io/kustomize/kyaml/fn/framework"
	sigsyaml "sigs.k8s.io/yaml"
)

func newValidateCommand(runner *pipeline.Runner) *cobra.Command {
	var (
		outputFormat string
		ovFlags      overrideFlags
		wFlags       wasmFlags
	)

	cmd := &cobra.Command{
		Use:   "validate <pkg-dir>",
		Short: "Execute Kptfile mutators and validators and report structured diagnostics",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pkg, err := pkgmodel.LoadPackage(args[0])
			if err != nil {
				return err
			}

			overrides, err := ovFlags.build(pkg)
			if err != nil {
				return err
			}

			wasmResolver, wasmCleanup, err := wFlags.buildResolver(cmd.Context())
			if err != nil {
				return err
			}
			defer wasmCleanup()

			res, runErr := runner.Run(cmd.Context(), pkg, pipeline.RunOptions{
				Overrides: overrides,
				Resolver:  wasmResolver,
			})
			if runErr != nil {
				valErr, ok := errors.AsType[*pipeline.ValidationError](runErr)
				if !ok {
					return runErr
				}
				if writeErr := writeValidationResults(cmd.OutOrStdout(), valErr.Results, outputFormat); writeErr != nil {
					return writeErr
				}
				return runErr
			}

			if err := writeValidationResults(cmd.OutOrStdout(), res.Results, outputFormat); err != nil {
				return err
			}
			return nil
		},
	}

	ovFlags.bind(cmd.Flags())
	wFlags.bind(cmd.Flags())
	cmd.Flags().StringVarP(&outputFormat, "output", "o", "text", "Output format: text | yaml | json")
	return cmd
}

type validationOutput struct {
	Valid   bool              `json:"valid"`
	Results framework.Results `json:"results,omitempty"`
}

func writeValidationResults(w io.Writer, results framework.Results, format string) error {
	hasErr := false
	for _, r := range results {
		if r != nil && r.Severity == framework.Error {
			hasErr = true
			break
		}
	}

	payload := validationOutput{
		Valid:   !hasErr,
		Results: results,
	}

	switch strings.ToLower(strings.TrimSpace(format)) {
	case "json":
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(payload)
	case "yaml":
		raw, err := sigsyaml.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshaling validation results: %w", err)
		}
		_, err = w.Write(raw)
		return err
	case "", "text":
		if len(results) == 0 {
			_, err := fmt.Fprintln(w, "Validation passed (0 diagnostics).")
			return err
		}
		for _, r := range results {
			if r == nil {
				continue
			}
			sev := strings.ToUpper(string(r.Severity))
			if sev == "" {
				sev = "INFO"
			}
			loc := formatDiagnosticLocation(r)
			if loc != "" {
				_, _ = fmt.Fprintf(w, "[%s] %s: %s\n", sev, loc, r.Message)
			} else {
				_, _ = fmt.Fprintf(w, "[%s] %s\n", sev, r.Message)
			}
		}
		return nil
	default:
		return fmt.Errorf("cli: unsupported --output format %q (expected text, yaml, or json)", format)
	}
}

func formatDiagnosticLocation(r *framework.Result) string {
	var parts []string
	if r.File != nil && r.File.Path != "" {
		parts = append(parts, r.File.Path)
	}
	if r.ResourceRef != nil && r.ResourceRef.Kind != "" {
		parts = append(parts, r.ResourceRef.Kind+"/"+r.ResourceRef.Name)
	}
	if r.Field != nil && r.Field.Path != "" {
		parts = append(parts, r.Field.Path)
	}
	return strings.Join(parts, " ")
}
