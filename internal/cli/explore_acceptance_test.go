package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// newToyWorkspace is a checkout in the fake server's toy language, whose
// server indexes only the files it is sent.
func newToyWorkspace() sharedWorkspace {
	GinkgoHelper()
	workspace := newQueryWorkspace()
	workspace.writeConfig("toy", "-toy-index", "-call-hierarchy",
		`-diagnostics={"kind":"full","items":[{"severity":1,"message":"bad\ncall","code":"E1",`+
			`"range":{"start":{"line":1,"character":2},"end":{"line":1,"character":4}}}]}`,
		"-pull-diagnostics")
	for name, content := range map[string]string{
		"main.fake": "def round\n",
		"use.fake":  "def invoice\n  round\n\ndef pay\n  invoice\n",
		"jobs.yaml": "job: money/round\n",
	} {
		Expect(os.WriteFile(filepath.Join(workspace.root, name), []byte(content), 0o600)).
			To(Succeed())
	}
	return workspace
}

var _ = Describe("impact", func() {
	It("prints each finding on a line, and what to read on stderr", func() {
		workspace := newToyWorkspace()
		result := workspace.run(workspace.root, nil, "impact", "main.fake:1:round")
		Expect(result.code).To(Equal(0), result.stderr)
		Expect(result.stdout).To(Equal("0 round main.fake:1:5\n" +
			"1 invoice use.fake:1:5 via round at use.fake:2:3\n" +
			"2 pay use.fake:4:5 [entry] via invoice at use.fake:5:3\n" +
			"unresolved round jobs.yaml:1:12: job: money/round\n"))
		Expect(result.stderr).To(And(
			ContainSubstring("2 affected symbols, 1 of them entry points"),
			ContainSubstring("had not indexed 1 of the files")))

		result = workspace.run(workspace.root, nil, "impact", "main.fake:1:round", "--depth=1")
		Expect(result.code).To(Equal(0), result.stderr)
		Expect(result.stderr).To(ContainSubstring("incomplete: stopped at depth 1"))
	})

	It("keeps the same findings in JSON and CSV", func() {
		workspace := newToyWorkspace()
		result := workspace.run(workspace.root, nil, "impact", "main.fake:1:round", "--json")
		Expect(result.code).To(Equal(0), result.stderr)
		var answer struct {
			Affected []struct {
				Name       string
				File       string
				EntryPoint bool `json:"entry_point"`
			}
			Mentions []struct{ File string } `json:"unresolved_mentions"`
			Gaps     []string
		}
		Expect(json.Unmarshal([]byte(result.stdout), &answer)).To(Succeed())
		Expect(answer.Affected).To(HaveLen(2))
		Expect(answer.Affected[1].EntryPoint).To(BeTrue())
		Expect(answer.Affected[1].File).To(Equal(filepath.Join(workspace.root, "use.fake")))
		Expect(answer.Mentions).To(HaveLen(1))
		Expect(answer.Gaps).NotTo(BeNil())

		result = workspace.run(workspace.root, nil, "impact", "main.fake:1:round", "--format=csv")
		Expect(result.code).To(Equal(0), result.stderr)
		Expect(strings.Split(strings.TrimSpace(result.stdout), "\n")).To(HaveExactElements(
			HavePrefix("finding,depth,name,"), HavePrefix("target,0,round,"),
			HavePrefix("affected,1,invoice,"), HavePrefix("affected,2,pay,"),
			HavePrefix("unresolved,0,round,")))
	})
})

var _ = Describe("commands about a project and its files", func() {
	It("outlines, finds by name, and checks", func() {
		workspace := newToyWorkspace()
		run := func(arguments ...string) string {
			GinkgoHelper()
			result := workspace.run(workspace.root, nil, arguments...)
			Expect(result.code).To(Equal(0), result.stderr)
			return result.stdout
		}
		Expect(run("outline", "use.fake")).To(Equal(
			"use.fake:1:5: function invoice (to line 2)\n" +
				"use.fake:4:5: function pay (to line 5)\n"))
		Expect(run("symbols", "inv")).To(Equal("use.fake:1:5: function invoice\n"))
		Expect(run("symbols", "inv", "--file=use.fake", "--format=csv")).
			To(HavePrefix("name,kind,"))
		// A message with a line break stays on one line.
		Expect(run("check", "use.fake")).To(MatchRegexp(`^2:3: error: bad\S* ?call \[E1\]\n$`))
		Expect(run("calls", "main.fake:1:round")).To(BeEmpty())
	})

	It("says that a server cannot find implementations", func() {
		workspace := newToyWorkspace()
		result := workspace.run(workspace.root, nil, "impls", "main.fake:1:round")
		Expect(result.code).To(Equal(1))
		Expect(result.stderr).To(ContainSubstring("does not support finding implementations"))
	})
})

var _ = Describe("wait", func() {
	// slowServer makes the server report its first index with progress.
	slowServer := func(workspace sharedWorkspace, delay string) {
		GinkgoHelper()
		workspace.writeConfig("slow", "-progress", "-progress-delay="+delay)
		path := filepath.Join(workspace.home, ".waythrough.yaml")
		content, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(path, []byte(strings.Replace(
			string(content), "    readiness: handshake\n", "", 1)), 0o600)).To(Succeed())
	}

	It("blocks until the server can answer, with no file or with one", func() {
		workspace := newQueryWorkspace()
		slowServer(workspace, "1500ms")
		started := time.Now()
		result := workspace.run(workspace.root, nil, "wait")
		Expect(result.code).To(Equal(0), result.stderr)
		Expect(time.Since(started)).To(BeNumerically(">=", 1500*time.Millisecond))
		Expect(result.stdout).To(HavePrefix("fake: ready, root " + workspace.root))

		result = workspace.run(workspace.root, nil, "wait", "main.fake", "--format=csv")
		Expect(result.code).To(Equal(0), result.stderr)
		Expect(result.stdout).To(HavePrefix("server,status,root,startup_ms\nfake,ready,"))
		Expect(workspace.languageServerPIDs()).To(HaveLen(1))
	})

	It("exits 1 when the timeout passes, and leaves the server starting", func() {
		workspace := newQueryWorkspace()
		slowServer(workspace, "4s")
		Expect(workspace.run(workspace.root, nil, "wait", "--timeout=2s").code).To(Equal(1))
		Expect(workspace.run(workspace.root, nil, "wait").code).To(Equal(0))
		Expect(workspace.languageServerPIDs()).To(HaveLen(1))
	})

	It("exits 1 with the cause when a server fails", func() {
		workspace := newQueryWorkspace()
		workspace.writeConfig("broken", "-crash", "-stderr-line=no such project")
		result := workspace.run(workspace.root, nil, "wait", "--timeout=60s")
		Expect(result.code).To(Equal(1))
		Expect(result.stderr).To(ContainSubstring("no such project"))
	})

	It("says that no server handles the project", func() {
		workspace := newQueryWorkspace()
		Expect(os.Remove(workspace.file)).To(Succeed())
		result := workspace.run(workspace.root, nil, "wait")
		Expect(result.code).To(Equal(1))
		Expect(result.stderr).To(ContainSubstring("no file in"))
	})
})

var _ = Describe("hints", func() {
	It("prints what to change, and fails only when told to", func() {
		workspace := newToyWorkspace()
		result := workspace.run(workspace.root, nil, "hints", "main.fake")
		Expect(result.code).To(Equal(0), result.stderr)
		Expect(result.stdout).To(BeEmpty())

		Expect(os.WriteFile(filepath.Join(workspace.root, "use.fake"), nil, 0o600)).To(Succeed())
		result = workspace.run(workspace.root, nil, "hints", "main.fake", "--fail")
		Expect(result.code).To(Equal(1))
		Expect(result.stdout).To(And(HavePrefix("main.fake:1:5: hidden_use: no use of round"),
			HaveSuffix("(named at jobs.yaml:1:12: job: money/round)\n")))

		for _, format := range []string{"json", "csv"} {
			result = workspace.run(workspace.root, nil, "hints", "main.fake", "--format", format)
			Expect(result.code).To(Equal(0), result.stderr)
			Expect(result.stdout).To(ContainSubstring("hidden_use"))
		}
	})
})
