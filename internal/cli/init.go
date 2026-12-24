package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/gustavofsantos/waythrough/internal/config"
)

const (
	initSelectionInputSizeMax = 4096
	initConfigFileMode        = 0o600
)

func newInitCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Create the user waythrough config file",
		Long: "Create the configuration file from starter language-server entries. " +
			"Without --server, init asks which ones on stdin.\n\n" +
			"The file is ~/.waythrough.yaml, or the path in " + configPathVariable + ". " +
			"An existing file is never overwritten.",
		Example: "  waythrough init --server gopls,pyright-langserver",
		Args:    cobra.NoArgs,
	}

	servers := cmd.Flags().StringSlice("server", nil,
		"names of the servers to configure, without a prompt: "+
			strings.Join(presetNames(config.Presets()), ", "))
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		configPath, err := userConfigPath()
		if err != nil {
			return err
		}
		return runInit(configPath, *servers, cmd.InOrStdin(), cmd.OutOrStdout())
	}

	return cmd
}

// runInit writes the presets servers names, or, when it names none, the ones
// the user picks at the prompt.
func runInit(configPath string, servers []string, input io.Reader, output io.Writer) error {
	if _, err := os.Stat(configPath); err == nil {
		return fmt.Errorf("config file already exists: %s", configPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check %s: %w", configPath, err)
	}

	presets := config.Presets()
	var selectedIndexes []int
	var err error
	if len(servers) > 0 {
		selectedIndexes, err = presetIndexesNamed(servers, presets)
	} else {
		selectedIndexes, err = selectPresetIndexes(input, output, presets)
	}
	if err != nil {
		return err
	}

	selected := make([]config.LanguageServer, 0, len(selectedIndexes))
	for _, index := range selectedIndexes {
		selected = append(selected, presets[index])
	}
	cfg := config.Config{LanguageServers: selected}
	if err := config.Validate(cfg); err != nil {
		return fmt.Errorf("validate selected presets: %w", err)
	}

	data, err := yaml.Marshal(&cfg)
	if err != nil {
		return fmt.Errorf("encode user config: %w", err)
	}
	if err := writeFileAtomicallyIfAbsent(
		configPath, string(data), initConfigFileMode); err != nil {
		return fmt.Errorf("write %s: %w", configPath, err)
	}

	return nil
}

func presetNames(presets []config.LanguageServer) []string {
	names := make([]string, len(presets))
	for index, preset := range presets {
		names[index] = preset.Name
	}
	return names
}

func presetIndexesNamed(servers []string, presets []config.LanguageServer) ([]int, error) {
	names := presetNames(presets)
	selected := make([]int, 0, len(servers))
	for _, server := range servers {
		index := slices.Index(names, server)
		if index < 0 {
			return nil, fmt.Errorf("--server names %q, which is not one of: %s",
				server, strings.Join(names, ", "))
		}
		if slices.Contains(selected, index) {
			return nil, fmt.Errorf("--server names %q more than once", server)
		}
		selected = append(selected, index)
	}
	return selected, nil
}

func selectPresetIndexes(
	input io.Reader, output io.Writer, presets []config.LanguageServer,
) ([]int, error) {
	if _, err := io.WriteString(output, "Select language servers to configure:\n"); err != nil {
		return nil, fmt.Errorf("write init prompt: %w", err)
	}
	for index, preset := range presets {
		if _, err := fmt.Fprintf(output, "  %d) %s\n", index+1, preset.Name); err != nil {
			return nil, fmt.Errorf("write init prompt: %w", err)
		}
	}
	if _, err := io.WriteString(output,
		"Enter one or more numbers separated by commas, or all: "); err != nil {
		return nil, fmt.Errorf("write init prompt: %w", err)
	}

	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 64), initSelectionInputSizeMax)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return nil, fmt.Errorf("read preset selection: %w", err)
		}
		return nil, errors.New(
			"read preset selection: no selection; without a terminal, " +
				"name the servers with --server")
	}

	selected, err := parsePresetSelection(scanner.Text(), len(presets))
	if err != nil {
		return nil, err
	}
	return selected, nil
}

func parsePresetSelection(input string, presetCount int) ([]int, error) {
	if presetCount == 0 {
		return nil, errors.New("no language-server presets are available")
	}
	selection := strings.TrimSpace(input)
	if selection == "" {
		return nil, errors.New("preset selection is empty")
	}
	if strings.EqualFold(selection, "all") {
		selected := make([]int, presetCount)
		for index := range selected {
			selected[index] = index
		}
		return selected, nil
	}

	parts := strings.Split(selection, ",")
	selected := make([]int, 0, len(parts))
	seen := make(map[int]struct{}, len(parts))
	for _, part := range parts {
		value, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || value < 1 || value > presetCount {
			return nil, fmt.Errorf(
				"invalid preset selection %q: choose numbers from 1 to %d",
				strings.TrimSpace(part), presetCount)
		}
		index := value - 1
		if _, exists := seen[index]; exists {
			return nil, fmt.Errorf("preset %d was selected more than once", value)
		}
		seen[index] = struct{}{}
		selected = append(selected, index)
	}
	return selected, nil
}
