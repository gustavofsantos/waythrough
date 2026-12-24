package editor_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/gustavofsantos/waythrough/internal/lsp"
)

var _ = Describe("wait_until_ready", func() {
	It("blocks past the time the manager gives one request", func() {
		ctx := context.Background()
		cfg := fakeConfig("-progress", "-progress-delay=700ms")
		cfg.LanguageServers[0].Readiness = ""
		root := checkoutDirectory()
		file := writeFile(root, "main.fake", "x")
		manager := lsp.NewManager(root, cfg.LanguageServers,
			lsp.WithReadinessTimeout(100*time.Millisecond))
		Expect(manager.Start(ctx)).To(Succeed())
		DeferCleanup(func() { _ = manager.Shutdown(ctx) })

		result, err := connect(ctx, manager, cfg).CallTool(ctx, &mcp.CallToolParams{
			Name: "wait_until_ready", Arguments: map[string]any{"file": file},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.IsError).To(BeFalse())
	})
})
