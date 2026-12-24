package cli_test

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("doctor", func() {
	writeEntry := func(workspace sharedWorkspace, fields string) {
		Expect(os.WriteFile(filepath.Join(workspace.home, ".waythrough.yaml"),
			[]byte("language_servers:\n  - {name: fake, readiness: handshake, "+fields+"}\n"),
			0o600)).To(Succeed())
	}

	DescribeTable("names the cause of a broken configuration, and exits 1",
		func(fields, cause string) {
			workspace := newQueryWorkspace()
			writeEntry(workspace, fields)
			result := workspace.run(workspace.root, nil, "doctor", "main.fake")
			Expect(result.code).To(Equal(1))
			Expect(result.stdout).To(And(ContainSubstring("FAIL"), ContainSubstring(cause)))
			Expect(result.stderr).To(ContainSubstring("help config"))
		},
		Entry("a misspelled field", "comand: x, filetypes: {.fake: fake}",
			"valid fields of an entry in language_servers: name, command"),
		Entry("a missing command", "command: absent-server, filetypes: {.fake: fake}",
			"absent-server"),
		Entry("an extension with no dot", "command: x, filetypes: {fake: fake}", `".fake"`),
		Entry("an extension that never matches", "command: x, filetypes: {.d.fake: fake}",
			`".fake"`),
		Entry("a file no server handles", "command: x, filetypes: {.other: other}",
			"configured extensions: .other"),
		Entry("a server that cannot start",
			`command: sh, args: [-c, "echo bad setting >&2; exit 3"], filetypes: {.fake: fake}`,
			"exit status 3; its last stderr output: bad setting"),
	)

	It("reports a server that refuses the handshake but keeps running", func() {
		workspace := newQueryWorkspace()
		workspace.writeConfig("refuses", "-reject-initialize=unknown setting")
		result := workspace.run(workspace.root, nil, "doctor", "main.fake", "--timeout=20s")
		Expect(result.code).To(Equal(1))
		Expect(result.stdout).To(ContainSubstring("unknown setting"))
	})

	It("reports a server that crashes after it was ready", func() {
		workspace := newQueryWorkspace()
		workspace.writeConfig("crashes", "-exit-on-open")
		result := workspace.run(workspace.root, nil, "doctor", "main.fake", "--timeout=20s")
		Expect(result.code).To(Equal(1), result.stdout)
		Expect(result.stdout).To(ContainSubstring("exit status 4"))
	})

	It("passes a server that works, and leaves nothing running", func() {
		workspace := newQueryWorkspace()
		result := workspace.run(workspace.root, nil, "doctor", "main.fake")
		Expect(result.code).To(Equal(0), result.stdout)
		Expect(result.stdout).To(And(
			ContainSubstring("ok    fake: ready in"), ContainSubstring("root "+workspace.root)))
		Expect(workspace.daemonPIDs()).To(BeEmpty())
		pids := workspace.languageServerPIDs()
		Expect(pids).To(HaveLen(1))
		Expect(processAlive(pids[0])).To(BeFalse())
	})

	It("checks every command, and starts none, without a file", func() {
		workspace := newQueryWorkspace()
		result := workspace.run(workspace.root, nil, "doctor")
		Expect(result.code).To(Equal(0), result.stdout)
		Expect(workspace.languageServerPIDs()).To(BeEmpty())
	})

	It("explains the configuration, as a command and as help", func() {
		workspace := newQueryWorkspace()
		asCommand := workspace.run(workspace.root, nil, "config")
		asHelp := workspace.run(workspace.root, nil, "help", "config")
		for _, result := range []commandResult{asCommand, asHelp} {
			Expect(result.code).To(Equal(0))
			Expect(result.stdout).To(ContainSubstring("initialization_options:"))
		}
	})

	It("gives a query the cause too", func() {
		workspace := newQueryWorkspace()
		writeEntry(workspace,
			`command: sh, args: [-c, "echo bad setting >&2; exit 3"], filetypes: {.fake: fake}`)
		result := workspace.run(workspace.root, nil, "def", "main.fake:1:1")
		Expect(result.code).To(Equal(1))
		Expect(result.stderr).To(ContainSubstring("bad setting"))
	})
})
