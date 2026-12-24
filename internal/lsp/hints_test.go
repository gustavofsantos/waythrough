package lsp_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gustavofsantos/waythrough/internal/config"
	"github.com/gustavofsantos/waythrough/internal/lsp"
)

var _ = Describe("hints", func() {
	var root string
	write := func(name, content string) {
		GinkgoHelper()
		Expect(os.WriteFile(filepath.Join(root, name), []byte(content), 0o600)).To(Succeed())
	}
	git := func(arguments ...string) {
		GinkgoHelper()
		output, err := exec.Command("git", append([]string{"-C", root, "-c", "user.name=t",
			"-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"},
			arguments...)...).CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(output))
	}
	find := func(options lsp.HintOptions) ([]string, lsp.Hints) {
		GinkgoHelper()
		entry := fakeEntry("-toy-index")
		entry.Hints = []config.Hint{{Pattern: `lookup\(`, Message: "use a table"}}
		manager := lsp.NewManager(root, []config.LanguageServer{entry})
		Expect(manager.Start(context.Background())).To(Succeed())
		DeferCleanup(func() { _ = manager.Shutdown(context.Background()) })
		found, err := manager.Hints(context.Background(), options)
		Expect(err).NotTo(HaveOccurred())
		lines := []string{}
		for _, hint := range found.Hints {
			lines = append(lines, fmt.Sprintf("%s:%d %s %s", filepath.Base(hint.Location.File),
				hint.Location.Line, hint.Kind, hint.Name))
		}
		return lines, found
	}

	BeforeEach(func() {
		root = GinkgoT().TempDir()
		write("jobs.yaml", "a: m/nightly\nb: m/used\nc: m/allowed\n# m/commented\n")
		write("notes.md", "`documented`\n")
		write("code.fake", "def nightly\n\ndef used\n\ndef allowed # waythrough:allow\n\n"+
			"def commented\n\ndef documented\n\ndef unused\n\ndef caller\n  used\n  lookup(name)\n"+
			"  # lookup(name)\n  lookup(name) # waythrough:allow\n")
	})

	It("finds functions reached only by name, and lines that match a pattern", func() {
		lines, found := find(lsp.HintOptions{Files: []string{filepath.Join(root, "code.fake")}})
		Expect(lines).To(Equal([]string{"code.fake:1 hidden_use nightly", "code.fake:15 pattern "}))
		Expect(found.Hints[0].NamedAt).To(Equal(
			lsp.Location{File: filepath.Join(root, "jobs.yaml"), Line: 1, Column: 6}))
		Expect(found.Hints[1].Message).To(Equal("use a table"))
		Expect(found.Gaps).To(BeEmpty())
		Expect(found.Files).To(Equal(1))
	})

	It("leaves alone what was there before the revision", func() {
		git("init", "-q", "-b", "main")
		git("add", "-A")
		git("commit", "-qm", "old")
		write("code.fake", "def first\n  lookup(name)\n\ndef nightly\n\ndef used\n")
		write("new one.fake", "def second\n  used\n")
		write("jobs.yaml", "a: m/nightly\nb: m/first\nc: m/second\n")
		lines, _ := find(lsp.HintOptions{Since: "HEAD"})
		Expect(lines).To(Equal([]string{
			"code.fake:1 hidden_use first", "code.fake:2 pattern ",
			"new one.fake:1 hidden_use second",
		}))

		// What a branch committed counts against the branch it came from, and
		// what that one gained since does not.
		git("checkout", "-qb", "topic")
		git("add", "-A")
		git("commit", "-qm", "new")
		lines, _ = find(lsp.HintOptions{Since: "HEAD"})
		Expect(lines).To(BeEmpty())
		lines, _ = find(lsp.HintOptions{
			Since: "main", Files: []string{filepath.Join(root, "code.fake")},
		})
		Expect(lines).To(HaveLen(2))
	})

	It("refuses what is not a revision, and a file no server handles", func() {
		git("init", "-q")
		manager := lsp.NewManager(root, []config.LanguageServer{fakeEntry()}, lsp.WithDemandStart())
		Expect(manager.Start(context.Background())).To(Succeed())
		DeferCleanup(func() { _ = manager.Shutdown(context.Background()) })
		for _, options := range []lsp.HintOptions{
			{Since: "--output=x"}, {Since: "nope"}, {},
			{Files: []string{filepath.Join(root, "jobs.yaml")}},
		} {
			_, err := manager.Hints(context.Background(), options)
			Expect(err).To(HaveOccurred(), "%+v", options)
		}
		Expect(filepath.Join(root, "x")).NotTo(BeAnExistingFile())
	})
})
