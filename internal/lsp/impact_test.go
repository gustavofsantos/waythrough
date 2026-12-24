package lsp_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gustavofsantos/waythrough/internal/config"
	"github.com/gustavofsantos/waythrough/internal/lsp"
)

// toyProject writes files, by path and content, and returns a manager whose
// server indexes only the files it is sent.
func toyProject(files map[string]string) (*lsp.Manager, string) {
	GinkgoHelper()
	root := GinkgoT().TempDir()
	for name, content := range files {
		path := filepath.Join(root, name)
		Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
		Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
	}
	manager := lsp.NewManager(root, []config.LanguageServer{fakeEntry("-toy-index")})
	Expect(manager.Start(context.Background())).To(Succeed())
	DeferCleanup(func() { _ = manager.Shutdown(context.Background()) })
	return manager, root
}

// affectedLines renders each finding as one line, for a readable failure.
func affectedLines(root string, impact lsp.Impact) []string {
	lines := []string{}
	for _, one := range impact.Affected {
		relative, err := filepath.Rel(root, one.Location.File)
		Expect(err).NotTo(HaveOccurred())
		line := fmt.Sprintf("%d %s %s via %s", one.Depth, one.Name, relative, one.Via)
		if one.EntryPoint {
			line += " entry"
		}
		if one.Test {
			line += " test"
		}
		lines = append(lines, line)
	}
	return lines
}

var allImpact = lsp.ImpactOptions{SymbolsMax: lsp.DefaultImpactSymbols}

var _ = Describe("impact", func() {
	It("follows users to the entry points, through files the server had not read", func() {
		manager, root := toyProject(map[string]string{
			"money.fake": "def round\n  round\n",
			"billing.fake": "def invoice\n  round\n\n" +
				"def pay\n  invoice\n  loop\n\ndef loop\n  pay\n",
			"tests/billing.fake":   "def checks\n  invoice\n",
			"start.fake":           "invoice\n",
			"unrelated/other.fake": "def alone\n",
		})
		impact, err := manager.Impact(context.Background(), "fake",
			filepath.Join(root, "money.fake"), 1, 5, allImpact)
		Expect(err).NotTo(HaveOccurred())
		Expect(impact.Targets).To(HaveLen(1))
		// The cycle between pay and loop has no entry point, and ends.
		Expect(affectedLines(root, impact)).To(Equal([]string{
			"1 invoice billing.fake via round",
			"2 pay billing.fake via invoice",
			"2 (top level) start.fake via invoice entry",
			"2 checks tests/billing.fake via invoice entry test",
			"3 loop billing.fake via pay",
		}))
		Expect(impact.Gaps).To(BeEmpty())
		Expect(impact.Learned).To(BeNumerically(">=", 2))
	})

	It("lists what the server cannot explain, and nothing it can", func() {
		manager, root := toyProject(map[string]string{
			"money.fake":            "def round\n",
			"use.fake":              "def use\n  round # round is quoted here\n",
			"jobs.yaml":             "job: money/round\nother: round-trip rounded\n",
			"binary.dat":            "\x00 round",
			"node_modules/x/a.yaml": "round",
		})
		impact, err := manager.Impact(context.Background(), "fake",
			filepath.Join(root, "use.fake"), 2, 3, allImpact)
		Expect(err).NotTo(HaveOccurred())
		var places []string
		for _, mention := range impact.Mentions {
			places = append(places, fmt.Sprintf("%s:%d:%d", filepath.Base(mention.Location.File),
				mention.Location.Line, mention.Location.Column))
		}
		Expect(places).To(Equal([]string{"jobs.yaml:1:12", "use.fake:2:11"}))
	})

	It("says what its limits left out", func() {
		var many strings.Builder
		for index := range 30 {
			fmt.Fprintf(&many, "def user%d\n  round\n", index)
		}
		manager, root := toyProject(map[string]string{
			"money.fake": "def round\n", "many.fake": many.String(),
			"notes.txt": strings.Repeat("user1\n", 50),
		})
		target := filepath.Join(root, "money.fake")
		impact, err := manager.Impact(context.Background(), "fake", target, 1, 5,
			lsp.ImpactOptions{SymbolsMax: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(impact.Affected).To(HaveLen(10))
		Expect(impact.Gaps).To(ContainElement(ContainSubstring("10 affected symbols")))

		impact, err = manager.Impact(context.Background(), "fake", target, 1, 5,
			lsp.ImpactOptions{SymbolsMax: 100, DepthMax: 1})
		Expect(err).NotTo(HaveOccurred())
		Expect(impact.Affected).To(HaveLen(30))
		Expect(impact.Gaps).To(ConsistOf(ContainSubstring("depth 1")))

		impact, err = manager.Impact(context.Background(), "fake", target, 1, 5, allImpact)
		Expect(err).NotTo(HaveOccurred())
		Expect(impact.Mentions).To(HaveLen(10))
		Expect(impact.Gaps).To(ConsistOf(ContainSubstring("user1")))
	})

	It("says that a file could not be searched, or changed meanwhile", func() {
		manager, root := toyProject(map[string]string{
			"money.fake": "def round\n", "big.json": strings.Repeat("x", 17<<20),
		})
		impact, err := manager.Impact(context.Background(), "fake",
			filepath.Join(root, "money.fake"), 1, 5, allImpact)
		Expect(err).NotTo(HaveOccurred())
		Expect(impact.Gaps).To(ConsistOf(ContainSubstring("big.json")))
	})

	It("refuses a server that cannot list symbols, and a place with no symbol", func() {
		manager, file := fakeManager(context.Background(), "target()")
		_, err := manager.Impact(context.Background(), "fake", file, 1, 1, allImpact)
		Expect(err).To(MatchError(ContainSubstring("does not list the symbols")))

		toy, root := toyProject(map[string]string{"a.fake": "def a\n  ( )\n"})
		_, err = toy.Impact(context.Background(), "fake", filepath.Join(root, "a.fake"), 2, 4,
			allImpact)
		Expect(err).To(MatchError(ContainSubstring("no symbol at")))
	})
})

var _ = Describe("a project the server has not indexed", func() {
	files := map[string]string{
		"money.fake": "def round\n", "use.fake": "def use\n  round\n", "other.fake": "def other\n",
	}

	It("is covered by references, and by definition", func() {
		manager, root := toyProject(files)
		locations, err := manager.References(context.Background(), "fake",
			filepath.Join(root, "money.fake"), 1, 5)
		Expect(err).NotTo(HaveOccurred())
		Expect(locations).To(ConsistOf(
			lsp.Location{File: filepath.Join(root, "use.fake"), Line: 2, Column: 3}))

		manager, root = toyProject(files)
		locations, err = manager.Definition(context.Background(), "fake",
			filepath.Join(root, "use.fake"), 2, 3)
		Expect(err).NotTo(HaveOccurred())
		Expect(locations).To(ConsistOf(
			lsp.Location{File: filepath.Join(root, "money.fake"), Line: 1, Column: 5}))
	})
})

var _ = Describe("project questions", func() {
	It("outlines a file and finds a symbol by name", func() {
		manager, root := toyProject(map[string]string{"a.fake": "def one\n  x\n\ndef two\n"})
		outline, err := manager.Outline(context.Background(), "fake", filepath.Join(root, "a.fake"))
		Expect(err).NotTo(HaveOccurred())
		Expect(outline).To(HaveLen(2))
		Expect(outline[0].Name).To(Equal("one"))
		Expect(outline[0].EndLine).To(Equal(2))

		symbols, skipped, err := manager.FindSymbols(context.Background(), "", "", "tw")
		Expect(err).NotTo(HaveOccurred())
		Expect(skipped).To(BeEmpty())
		Expect(symbols).To(HaveLen(1))
		Expect(symbols[0].Location.Line).To(Equal(4))
	})

	It("starts one server for projects side by side, and names the others", func() {
		root := GinkgoT().TempDir()
		for _, name := range []string{"a/x.fake", "a/nested/x.fake", "b/x.fake"} {
			path := filepath.Join(root, name)
			Expect(os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
			Expect(os.WriteFile(path, nil, 0o600)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(filepath.Dir(path), "marker"), nil, 0o600)).
				To(Succeed())
		}
		entry := fakeEntry()
		entry.RootMarkers = config.RootMarkers{{"marker"}}
		manager := lsp.NewManager(root, []config.LanguageServer{entry}, lsp.WithDemandStart())
		Expect(manager.Start(context.Background())).To(Succeed())
		DeferCleanup(func() { _ = manager.Shutdown(context.Background()) })

		servers, skipped, err := manager.WaitUntilReady(context.Background(), "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(servers).To(HaveLen(1))
		Expect(servers[0].Root).To(Equal(filepath.Join(root, "a")))
		Expect(skipped).To(ConsistOf(
			lsp.ProjectRoot{Server: "fake", Root: filepath.Join(root, "b")}))
	})

	It("waits for the servers the project has files for, and no other", func() {
		root := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(root, "a.fake"), nil, 0o600)).To(Succeed())
		unused := fakeEntry()
		unused.Name, unused.Filetypes = "unused", map[string]string{".unused": "unused"}
		manager := lsp.NewManager(root, []config.LanguageServer{fakeEntry(), unused},
			lsp.WithDemandStart())
		Expect(manager.Start(context.Background())).To(Succeed())
		DeferCleanup(func() { _ = manager.Shutdown(context.Background()) })

		servers, _, err := manager.WaitUntilReady(context.Background(), "", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(servers).To(HaveLen(1))
		Expect(servers[0].Name).To(Equal("fake"))
		Expect(manager.Status("unused")).To(Equal(lsp.StatusIdle))
	})
})
