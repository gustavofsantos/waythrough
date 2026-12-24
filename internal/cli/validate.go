package cli

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/gustavofsantos/waythrough/internal/config"
)

func newValidateCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Validate the user waythrough config file",
		Long: "Check the configuration file's syntax and fields. It starts nothing, so it " +
			"cannot tell whether a server works: doctor does that.",
		Args: cobra.NoArgs,
	}

	format := addFormatFlags(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		chosen, err := format()
		if err != nil {
			return err
		}
		return runValidate(cmd.OutOrStdout(), chosen)
	}

	return cmd
}

func runValidate(stdout io.Writer, format outputFormat) error {
	cfg, path, err := loadUserConfig()
	if err != nil {
		return err
	}
	if err := config.Validate(cfg); err != nil {
		return fmt.Errorf("%s is invalid:\n%w", path, err)
	}
	switch format {
	case formatJSON:
		return writeJSON(stdout, struct {
			Config string `json:"config"`
			Valid  bool   `json:"valid"`
		}{Config: path, Valid: true})
	case formatCSV:
		return writeCSV(stdout, []string{"config", "valid"}, [][]string{{path, "true"}})
	case formatText:
	}
	if _, err := fmt.Fprintf(stdout, "ok: %s is valid; run waythrough doctor FILE to test it\n",
		path); err != nil {
		return fmt.Errorf("write result: %w", err)
	}
	return nil
}
