package cli

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/magraef/kiln/internal/version"
	"github.com/spf13/cobra"
)

func newVersionCommand() *cobra.Command {
	var outputFormat string

	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print Kiln CLI version and build metadata",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			info := version.Current()
			switch strings.ToLower(strings.TrimSpace(outputFormat)) {
			case "", "text":
				_, err := fmt.Fprintln(cmd.OutOrStdout(), info.Format("kiln"))
				return err
			case "json":
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(info)
			default:
				return fmt.Errorf("cli: unsupported output format %q (expected text or json)", outputFormat)
			}
		},
	}

	cmd.Flags().StringVarP(&outputFormat, "output", "o", "text", "Output format: text | json")
	return cmd
}
