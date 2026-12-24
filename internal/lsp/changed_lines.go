package lsp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// lineSet is the lines of one file that count. A nil set is all of them.
type lineSet map[int]bool

func (s lineSet) has(line int) bool { return s == nil || s[line] }

// changedLines finds the lines that the working tree under directory adds or
// changes since it left revision's history, by absolute path. A file git
// does not track yet is all new. A deleted file has no lines, and is absent.
func changedLines(
	ctx context.Context, directory, revision string,
) (map[string]lineSet, error) {
	top, err := gitOutput(ctx, directory, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, refused(fmt.Errorf("find changes: %w", err))
	}
	checkout := strings.TrimSuffix(string(top), "\n")
	// Resolving it to a commit first keeps a revision that starts with a
	// dash from being read as an option.
	commit, err := gitOutput(ctx, checkout,
		"rev-parse", "--verify", "--quiet", "--end-of-options", revision+"^{commit}")
	if err != nil {
		return nil, refused(fmt.Errorf("%q names no commit in %s", revision, checkout))
	}
	// Without the merge base, whatever others added to the revision since
	// this branch left it would look like a change made here.
	base, err := gitOutput(ctx, checkout, "merge-base", strings.TrimSpace(string(commit)), "HEAD")
	if err != nil {
		return nil, refused(fmt.Errorf("%q shares no history with HEAD, or the clone is too "+
			"shallow to show it: %w", revision, err))
	}
	diff, err := gitOutput(ctx, checkout, "-c", "core.quotePath=false", "diff",
		"--unified=0", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames",
		"--ignore-submodules", "--src-prefix=a/", "--dst-prefix=b/",
		strings.TrimSpace(string(base)), "--")
	if err != nil {
		return nil, fmt.Errorf("find changes: %w", err)
	}
	changes, err := parseDiff(diff, checkout)
	if err != nil {
		return nil, fmt.Errorf("find changes: %w", err)
	}
	untracked, err := gitFiles(ctx, checkout, "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	for _, name := range untracked {
		changes[filepath.Join(checkout, name)] = nil
	}
	return changes, nil
}

// parseDiff reads a diff without context lines. It counts through each hunk,
// because an added line can itself look like a header.
func parseDiff(diff []byte, checkout string) (map[string]lineSet, error) {
	changes := make(map[string]lineSet)
	var current lineSet
	body := 0
	reader := bufio.NewReader(bytes.NewReader(diff))
	// Bounded: every pass reads one line of diff.
	for {
		line, err := reader.ReadString('\n')
		if line == "" && err != nil {
			return changes, nil
		}
		line = strings.TrimSuffix(line, "\n")
		switch {
		case strings.HasPrefix(line, `\`):
			// "\ No newline at end of file" is not counted by the hunk.
		case body > 0:
			body--
		case strings.HasPrefix(line, "+++ "):
			name, err := diffPath(strings.TrimPrefix(line, "+++ "))
			if err != nil {
				return nil, err
			}
			current = make(lineSet)
			if name != "" {
				changes[filepath.Join(checkout, name)] = current
			}
		case strings.HasPrefix(line, "@@ "):
			removed, start, added, err := parseHunk(line)
			if err != nil {
				return nil, err
			}
			body = removed + added
			for number := start; number < start+added; number++ {
				current[number] = true
			}
		}
	}
}

// diffPath reads the path of a new file, which is "" for a deleted one. Git
// quotes a path with unusual characters, and ends one with spaces in a tab.
func diffPath(text string) (string, error) {
	text = strings.TrimSuffix(text, "\t")
	if strings.HasPrefix(text, `"`) {
		unquoted, err := strconv.Unquote(text)
		if err != nil {
			return "", fmt.Errorf("read path %s of the diff: %w", text, err)
		}
		text = unquoted
	}
	if text == "/dev/null" {
		return "", nil
	}
	name, found := strings.CutPrefix(text, "b/")
	if !found {
		return "", fmt.Errorf("read path %q of the diff", text)
	}
	return name, nil
}

// parseHunk reads "@@ -10,2 +12,3 @@", where a missing count is 1.
func parseHunk(line string) (removed, start, added int, err error) {
	fields := strings.Fields(line)
	if len(fields) < 3 {
		return 0, 0, 0, fmt.Errorf("read hunk %q of the diff", line)
	}
	_, removed, oldErr := hunkRange(strings.TrimPrefix(fields[1], "-"))
	start, added, newErr := hunkRange(strings.TrimPrefix(fields[2], "+"))
	if err := errors.Join(oldErr, newErr); err != nil {
		return 0, 0, 0, fmt.Errorf("read hunk %q of the diff: %w", line, err)
	}
	return removed, start, added, nil
}

func hunkRange(text string) (start, count int, err error) {
	first, second, hasCount := strings.Cut(text, ",")
	start, err = strconv.Atoi(first)
	if err != nil {
		return 0, 0, fmt.Errorf("start: %w", err)
	}
	if !hasCount {
		return start, 1, nil
	}
	count, err = strconv.Atoi(second)
	if err != nil {
		return 0, 0, fmt.Errorf("count: %w", err)
	}
	return start, count, nil
}

func gitOutput(ctx context.Context, directory string, arguments ...string) ([]byte, error) {
	output, err := exec.CommandContext(ctx, "git",
		append([]string{"-C", directory}, arguments...)...).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return nil, fmt.Errorf("git: %s: %w", bytes.TrimSpace(exit.Stderr), err)
		}
		return nil, fmt.Errorf("git: %w", err)
	}
	return output, nil
}
