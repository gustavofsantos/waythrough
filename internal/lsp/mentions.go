package lsp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	// maxTextFiles bounds the files one text search reads.
	maxTextFiles = 500_000
	// maxMentionsPerName bounds the occurrences kept of one name. A name
	// past it is too common for its occurrences to be checked one by one.
	maxMentionsPerName = 5_000
	// searchBatchFiles is how many files are searched before what they hold
	// is merged.
	searchBatchFiles = 256
	// binaryProbeBytes is how much of a file decides whether it is text.
	binaryProbeBytes = 8_000
	// mentionTextRunesMax bounds the source line kept for a mention.
	mentionTextRunesMax = 200
)

// mention is one occurrence of a name in a file's text. What it means is
// for a language server to say.
type mention struct {
	name  string
	place Location
	text  string
	// hyphenated means the name is joined to another word by a hyphen, so
	// in some languages it is part of a longer name.
	hyphenated bool
}

// mentionScan is what one text search found.
type mentionScan struct {
	// byName holds each name's mentions, ordered by file and position.
	byName map[string][]mention
	// truncated names had more than maxMentionsPerName.
	truncated []string
	// files holds, in order, every file with a mention, those of truncated
	// names included.
	files []string
	// unread holds the files that exist and could not be searched.
	unread []string
}

// checkoutText is the text that a question about a server's project searches.
// It is the whole checkout, not just the server's root, because a name in a
// deployment file or another project uses the code too.
type checkoutText struct {
	directory string
	files     []string
	stamps    map[string]fileStamp
}

func newCheckoutText(ctx context.Context, proc *serverProcess) (checkoutText, error) {
	text := checkoutText{directory: proc.root}
	if proc.checkout != "" {
		text.directory = proc.checkout
	}
	var err error
	text.files, err = projectTextFiles(ctx, text.directory)
	if err != nil {
		return checkoutText{}, err
	}
	text.stamps = stampFiles(text.files)
	return text, nil
}

// changed tells whether a file was added, removed, or edited since text was
// listed.
func (t checkoutText) changed(ctx context.Context) (bool, error) {
	files, err := projectTextFiles(ctx, t.directory)
	if err != nil {
		return false, err
	}
	return !maps.Equal(t.stamps, stampFiles(files)), nil
}

// stampFiles stamps the files that exist. It makes one stat for each.
func stampFiles(files []string) map[string]fileStamp {
	stamps := make(map[string]fileStamp, len(files))
	for _, file := range files {
		if info, err := os.Lstat(file); err == nil {
			stamps[file] = stampOf(info)
		}
	}
	return stamps
}

// projectTextFiles lists the files under directory worth searching. Git
// knows which are generated, such as compiled output, so it is asked first;
// without it, every file outside a hidden or dependency directory counts.
func projectTextFiles(ctx context.Context, directory string) ([]string, error) {
	files, err := checkoutFiles(ctx, directory)
	if err != nil && ctx.Err() == nil {
		files, err = walkedFiles(ctx, directory)
	}
	if err != nil {
		return nil, fmt.Errorf("list files of %s: %w", directory, err)
	}
	if len(files) > maxTextFiles {
		return nil, fmt.Errorf("%s has more than %d files to search", directory, maxTextFiles)
	}
	return files, nil
}

// checkoutFiles lists the tracked files of a checkout and its submodules,
// and the untracked ones git does not ignore. An untracked file in a hidden
// directory does not count: those are caches, which repeat the names in the
// code they were made from.
func checkoutFiles(ctx context.Context, directory string) ([]string, error) {
	names, err := gitFiles(ctx, directory, "--cached", "--recurse-submodules")
	if err != nil {
		return nil, err
	}
	untracked, err := gitFiles(ctx, directory, "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	for _, name := range untracked {
		parents := strings.Split(filepath.Dir(name), "/")
		if !slices.ContainsFunc(parents, func(parent string) bool {
			return parent != "." && isSkippedDirectory(parent)
		}) {
			names = append(names, name)
		}
	}
	files := make([]string, len(names))
	for index, name := range names {
		files[index] = filepath.Join(directory, name)
	}
	// A file in a merge conflict is listed once for each side.
	slices.Sort(files)
	return slices.Compact(files), nil
}

func walkedFiles(ctx context.Context, directory string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(directory+string(filepath.Separator),
		func(path string, entry fs.DirEntry, walkErr error) error {
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("stopped: %w", err)
			}
			if walkErr != nil {
				return nil //nolint:nilerr // What cannot be listed cannot be read.
			}
			if entry.IsDir() {
				if filepath.Clean(path) != directory && isSkippedDirectory(entry.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if len(files) > maxTextFiles {
				return filepath.SkipAll
			}
			if entry.Type().IsRegular() {
				files = append(files, filepath.Clean(path))
			}
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("walk: %w", err)
	}
	return files, nil
}

func gitFiles(ctx context.Context, directory string, which ...string) ([]string, error) {
	arguments := append([]string{"-C", directory, "ls-files", "-z"}, which...)
	output, err := exec.CommandContext(ctx, "git", arguments...).Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	return strings.FieldsFunc(string(output), func(character rune) bool {
		return character == 0
	}), nil
}

// findMentions searches files for whole-word occurrences of names. It goes
// through the files of directory in batches, and once a name has as many mentions as are
// kept, only the files that hold it are noted. So its memory does not grow
// with the text of the project.
func findMentions(
	ctx context.Context, directory string, files, names []string,
) (mentionScan, error) {
	scan := mentionScan{byName: make(map[string][]mention, len(names))}
	for batch := range slices.Chunk(files, searchBatchFiles) {
		results := make([]fileMentions, len(batch))
		next := make(chan int)
		var workers sync.WaitGroup
		for range min(runtime.GOMAXPROCS(0), len(batch)) {
			workers.Add(1)
			go func() {
				defer workers.Done()
				for index := range next {
					results[index] = searchFile(ctx, directory, batch[index], names, scan.truncated)
				}
			}()
		}
		for index := range batch {
			next <- index
		}
		close(next)
		workers.Wait()
		if err := ctx.Err(); err != nil {
			return mentionScan{}, fmt.Errorf("search text: %w", err)
		}
		for index, result := range results {
			scan.add(batch[index], result)
		}
	}
	return scan, nil
}

// fileMentions is what a search found in one file.
type fileMentions struct {
	mentions []mention
	isUnread bool
}

func (s *mentionScan) add(file string, result fileMentions) {
	if result.isUnread {
		s.unread = append(s.unread, file)
	}
	if len(result.mentions) > 0 {
		s.files = append(s.files, file)
	}
	for _, one := range result.mentions {
		if len(s.byName[one.name]) < maxMentionsPerName {
			s.byName[one.name] = append(s.byName[one.name], one)
		} else if !slices.Contains(s.truncated, one.name) {
			s.truncated = append(s.truncated, one.name)
		}
	}
}

// searchFile searches one file. A binary file holds no mention, and neither
// does one that is gone. A link to something inside directory adds nothing,
// since that is searched under its own name.
func searchFile(
	ctx context.Context, directory, file string, names, truncated []string,
) fileMentions {
	info, err := os.Lstat(file)
	if err != nil {
		return fileMentions{isUnread: !errors.Is(err, fs.ErrNotExist)}
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := filepath.EvalSymlinks(file)
		if err != nil || pathWithin(target, directory) {
			return fileMentions{isUnread: err != nil && !errors.Is(err, fs.ErrNotExist)}
		}
	}
	content, err := readSourceFile(ctx, file)
	if err != nil {
		return fileMentions{isUnread: !errors.Is(err, fs.ErrNotExist)}
	}
	if isBinary(content) {
		return fileMentions{}
	}
	return fileMentions{mentions: mentionsInFile(file, content, names, truncated)}
}

func isBinary(content []byte) bool {
	return bytes.IndexByte(content[:min(len(content), binaryProbeBytes)], 0) >= 0
}

// mentionsInFile lists the mentions of names in content, and only the first
// for a truncated name.
func mentionsInFile(file string, content []byte, names, truncated []string) []mention {
	var mentions []mention
	for _, name := range names {
		if name == "" || !bytes.Contains(content, []byte(name)) {
			continue
		}
		// One past the maximum is what marks the name truncated.
		keptMax := maxMentionsPerName + 1
		if slices.Contains(truncated, name) {
			keptMax = 1
		}
		kept := 0
		lineNumber := 0
		for line := range bytes.Lines(content) {
			lineNumber++
			if !bytes.Contains(line, []byte(name)) {
				continue
			}
			text := strings.TrimRight(string(line), "\r\n")
			for _, begin := range wholeWords(text, name) {
				if kept >= keptMax {
					break
				}
				kept++
				mentions = append(mentions, mention{
					name: name,
					place: Location{
						File: file, Line: lineNumber, Column: utf16Column(text, begin),
					},
					text:       mentionText(text, begin),
					hyphenated: joinedByHyphen(text, begin, begin+len(name)),
				})
			}
		}
	}
	return mentions
}

// mentionText is the line around begin, without its indentation.
func mentionText(line string, begin int) string {
	const contextBytes = 80
	if len(line) > 4*mentionTextRunesMax && begin > contextBytes {
		line = line[begin-contextBytes:]
	}
	line = line[:min(len(line), 4*mentionTextRunesMax)]
	text := []rune(strings.TrimSpace(strings.ToValidUTF8(line, "")))
	return string(text[:min(len(text), mentionTextRunesMax)])
}

// wholeWords returns the byte offsets of name in line where no letter,
// digit, or underscore continues it.
func wholeWords(line, name string) []int {
	var offsets []int
	// Bounded: every pass moves start forward by at least one byte.
	for start := 0; start < len(line) && name != ""; {
		offset := strings.Index(line[start:], name)
		if offset < 0 {
			break
		}
		begin := start + offset
		end := begin + len(name)
		before, _ := utf8.DecodeLastRuneInString(line[:begin])
		after, _ := utf8.DecodeRuneInString(line[end:])
		if !isNameRune(before) && !isNameRune(after) {
			offsets = append(offsets, begin)
		}
		start = end
	}
	return offsets
}

func joinedByHyphen(line string, begin, end int) bool {
	if head, found := strings.CutSuffix(line[:begin], "-"); found {
		if before, _ := utf8.DecodeLastRuneInString(head); isNameRune(before) {
			return true
		}
	}
	tail, found := strings.CutPrefix(line[end:], "-")
	after, _ := utf8.DecodeRuneInString(tail)
	return found && isNameRune(after)
}

func isNameRune(character rune) bool {
	return unicode.IsLetter(character) || unicode.IsDigit(character) ||
		character == '_' || character == '$'
}

// utf16Column is the 1-based column of a byte offset, as LSP counts it.
func utf16Column(line string, offset int) int {
	return len(utf16.Encode([]rune(line[:offset]))) + 1
}

// byteOffset is the inverse of utf16Column, clamped to the line.
func byteOffset(line string, column int) int {
	units := 1
	for offset, character := range line {
		if units >= column {
			return offset
		}
		units += max(utf16.RuneLen(character), 1)
	}
	return len(line)
}

var errNoSourceLine = errors.New("the file has no such line")
