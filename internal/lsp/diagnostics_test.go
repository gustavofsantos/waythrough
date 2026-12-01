package lsp_test

import (
	"context"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gustavofsantos/waythrough/internal/config"
	"github.com/gustavofsantos/waythrough/internal/lsp"
)

// diagnosticsManager starts a manager whose "fake" server runs with args,
// and returns it with the path of the file every spec below asks about.
func diagnosticsManager(ctx context.Context, args ...string) (*lsp.Manager, string) {
	return fakeManager(ctx, "greet()", args...)
}

var _ = Describe("Manager.Diagnostics", func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
	})

	AfterEach(func() { cancel() })

	When("the server never advertised pull diagnostics but publishes them", func() {
		It("answers from what the server published, without asking it", func() {
			requestLog := filepath.Join(GinkgoT().TempDir(), "requests.log")
			// The fake would answer a pull request with a clean report, so a
			// call that asked anyway would come back empty rather than with
			// the published problem.
			manager, file := diagnosticsManager(ctx,
				"-request-log="+requestLog,
				"-publish-diagnostics="+`[{
					"range": {
						"start": {"line": 0, "character": 0},
						"end": {"line": 0, "character": 5}
					},
					"severity": 1,
					"source": "clj-kondo",
					"message": "unresolved symbol greet"
				}]`)

			diagnostics, err := manager.Diagnostics(ctx, "fake", file)
			Expect(err).NotTo(HaveOccurred())
			Expect(diagnostics).To(Equal([]lsp.Diagnostic{{
				StartLine: 1, StartColumn: 1,
				EndLine: 1, EndColumn: 6,
				Severity: "error",
				Message:  "unresolved symbol greet",
				Source:   "clj-kondo",
			}}))

			// The handshake entry proves the log records what the fake was
			// asked. Without it, an empty log would pass the next line while
			// proving nothing.
			Expect(logLines(requestLog)).To(ContainElement("initialize"))
			Expect(logLines(requestLog)).NotTo(ContainElement("textDocument/diagnostic"),
				"a server that never offered pull diagnostics must not be asked for them")
		})

		It("tells the server it reads the version a publication names", func() {
			initializeLog := filepath.Join(GinkgoT().TempDir(), "initialize.log")
			diagnosticsManager(ctx, "-initialize-log="+initializeLog)

			Expect(logLines(initializeLog)).To(ConsistOf(
				ContainSubstring(`"publishDiagnostics":{"versionSupport":true}`)))
		})

		It("reports a clean file as an empty list when the server publishes none", func() {
			manager, file := diagnosticsManager(ctx, "-publish-diagnostics=[]")

			diagnostics, err := manager.Diagnostics(ctx, "fake", file)
			Expect(err).NotTo(HaveOccurred())
			Expect(diagnostics).NotTo(BeNil())
			Expect(diagnostics).To(BeEmpty())
		})

		It("waits for the publication about the content on disk now, not an earlier one", func() {
			// The fake publishes, late and with no version, a diagnostic that
			// repeats the text it was sent. A call that answered from the
			// publication it already held would repeat the old text.
			manager, file := diagnosticsManager(ctx,
				"-publish-echo-text", "-publish-delay=100ms")

			diagnostics, err := manager.Diagnostics(ctx, "fake", file)
			Expect(err).NotTo(HaveOccurred())
			Expect(diagnostics).To(HaveLen(1))
			Expect(diagnostics[0].Message).To(Equal("greet()"))

			Expect(os.WriteFile(file, []byte("farewell()"), 0o644)).To(Succeed())
			diagnostics, err = manager.Diagnostics(ctx, "fake", file)
			Expect(err).NotTo(HaveOccurred())
			Expect(diagnostics).To(HaveLen(1))
			Expect(diagnostics[0].Message).To(Equal("farewell()"))
		})

		It("answers at once when the file has not changed since its last publication", func() {
			manager, file := diagnosticsManager(ctx, "-publish-echo-text")

			_, err := manager.Diagnostics(ctx, "fake", file)
			Expect(err).NotTo(HaveOccurred())

			// Nothing new is sent to the server, so nothing new is published.
			// Waiting for a publication here would wait out the whole timeout.
			diagnostics, err := manager.Diagnostics(ctx, "fake", file)
			Expect(err).NotTo(HaveOccurred())
			Expect(diagnostics).To(HaveLen(1))
			Expect(diagnostics[0].Message).To(Equal("greet()"))
		})

		It("drops a publication the server says describes another version", func() {
			// Each real publication follows, after a pause, one for the
			// version before it. That one arrives after the sync, so it
			// passes on ordering alone; only its version gives it away.
			manager, file := diagnosticsManager(ctx,
				"-publish-echo-text", "-publish-version", "-publish-stale-first",
				"-publish-delay=100ms")

			diagnostics, err := manager.Diagnostics(ctx, "fake", file)
			Expect(err).NotTo(HaveOccurred())
			Expect(diagnostics).To(HaveLen(1))
			Expect(diagnostics[0].Message).To(Equal("greet()"))
		})
	})

	When("the server neither offers pull diagnostics nor publishes any", func() {
		It("fails when the wait runs out, rather than call an unchecked file clean", func() {
			root := GinkgoT().TempDir()
			file := filepath.Join(root, "main.fake")
			Expect(os.WriteFile(file, []byte("greet()"), 0o644)).To(Succeed())
			manager := lsp.NewManager(root, []config.LanguageServer{fakeEntry()},
				lsp.WithPushDiagnosticsTimeout(100*time.Millisecond))
			Expect(manager.Start(ctx)).To(Succeed())
			Expect(manager.WaitReady(ctx, "fake", time.Second)).To(Succeed())

			_, err := manager.Diagnostics(ctx, "fake", file)
			Expect(err).To(MatchError(ContainSubstring(`"fake" published no diagnostics`)))
		})
	})

	When("the server finds nothing wrong with the file", func() {
		It("reports a clean file, rather than failing the call", func() {
			manager, file := diagnosticsManager(ctx, "-pull-diagnostics")

			diagnostics, err := manager.Diagnostics(ctx, "fake", file)
			Expect(err).NotTo(HaveOccurred())
			Expect(diagnostics).To(BeEmpty())
		})
	})

	When("the server leaves out a diagnostic's severity, source and code", func() {
		It("leaves each one blank, rather than inventing a severity", func() {
			manager, file := diagnosticsManager(ctx, "-pull-diagnostics", "-diagnostics="+`{
				"kind": "full",
				"items": [{
					"range": {
						"start": {"line": 0, "character": 0},
						"end": {"line": 0, "character": 5}
					},
					"message": "something is wrong"
				}]
			}`)

			diagnostics, err := manager.Diagnostics(ctx, "fake", file)
			Expect(err).NotTo(HaveOccurred())
			Expect(diagnostics).To(Equal([]lsp.Diagnostic{{
				StartLine: 1, StartColumn: 1,
				EndLine: 1, EndColumn: 6,
				Message: "something is wrong",
			}}))
		})
	})

	When("the server sends a numbered code and a message written as markup", func() {
		It("hands the agent text for both, since an agent reads text", func() {
			manager, file := diagnosticsManager(ctx, "-pull-diagnostics", "-diagnostics="+`{
				"kind": "full",
				"items": [{
					"range": {
						"start": {"line": 0, "character": 0},
						"end": {"line": 0, "character": 5}
					},
					"severity": 3,
					"code": 2304,
					"message": {"kind": "markdown", "value": "cannot find name **greet**"}
				}]
			}`)

			diagnostics, err := manager.Diagnostics(ctx, "fake", file)
			Expect(err).NotTo(HaveOccurred())
			Expect(diagnostics[0].Code).To(Equal("2304"))
			Expect(diagnostics[0].Message).To(Equal("cannot find name **greet**"))
			Expect(diagnostics[0].Severity).To(Equal("information"))
		})
	})

	When("the server answers that its last report still stands", func() {
		It("fails, because Waythrough asked for a fresh report and holds no last one", func() {
			// Waythrough never sends a previousResultId, so a server may not
			// send this. Treating it as a clean file would hide real problems.
			manager, file := diagnosticsManager(ctx, "-pull-diagnostics",
				"-diagnostics="+`{"kind":"unchanged","resultId":"1"}`)

			_, err := manager.Diagnostics(ctx, "fake", file)
			Expect(err).To(MatchError(ContainSubstring("previousResultId")))
		})
	})
})
