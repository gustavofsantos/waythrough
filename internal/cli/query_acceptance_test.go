package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type commandResult struct {
	stdout, stderr string
	code           int
}

// run runs one waythrough command as an agent's shell does, from directory.
func (w sharedWorkspace) run(directory string, environment []string, args ...string) commandResult {
	command := exec.CommandContext(context.Background(), waythroughPath, args...)
	command.Dir = directory
	command.Env = append(w.serveCommand().Env, environment...)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	if err != nil {
		Expect(err).To(BeAssignableToTypeOf(&exec.ExitError{}))
	}
	return commandResult{stdout.String(), stderr.String(), command.ProcessState.ExitCode()}
}

// newQueryWorkspace is a git checkout whose daemons are stopped when the
// spec ends, since a query's linger outlives the command on purpose.
func newQueryWorkspace() sharedWorkspace {
	workspace := newSharedWorkspace()
	Expect(os.Mkdir(filepath.Join(workspace.root, ".git"), 0o755)).To(Succeed())
	Expect(os.WriteFile(workspace.file, []byte("hello world\n\n\n\n  answer here\n"), 0o644)).
		To(Succeed())
	DeferCleanup(func() {
		for _, pid := range workspace.daemonPIDs() {
			_ = syscall.Kill(pid, syscall.SIGTERM)
			Eventually(func() bool { return processAlive(pid) }, "15s").Should(BeFalse())
		}
	})
	return workspace
}

var _ = Describe("query commands", func() {
	It("prints a definition with its source, and nothing else, on stdout", func() {
		workspace := newQueryWorkspace()
		result := workspace.run(workspace.root, nil, "def", "main.fake:1:hello")
		Expect(result).To(Equal(commandResult{stdout: "main.fake:5:3: answer here\n"}))
	})

	It("reaches one daemon from every directory of a checkout, and from outside it", func() {
		workspace := newQueryWorkspace()
		subdirectory := filepath.Join(workspace.root, "sub")
		Expect(os.Mkdir(subdirectory, 0o755)).To(Succeed())

		Expect(workspace.run(workspace.root, nil, "def", "main.fake:1:1").code).To(Equal(0))
		Expect(workspace.run(subdirectory, nil, "def", "../main.fake:1:1").code).To(Equal(0))
		Expect(workspace.run(workspace.home, nil, "def", workspace.file+":1:1").code).To(Equal(0))
		Expect(workspace.daemonPIDs()).To(HaveLen(1))
		Expect(workspace.languageServerPIDs()).To(HaveLen(1))
	})

	It("shares its daemon with serve --shared at the checkout root", func() {
		workspace := newQueryWorkspace()
		Expect(workspace.run(workspace.root, nil, "def", "main.fake:1:1").code).To(Equal(0))
		session := workspace.startSession(0)
		Expect(session.definitionLine(workspace.file)).To(Equal(5))
		Expect(workspace.languageServerPIDs()).To(HaveLen(1))
	})

	It("prints JSON with absolute paths and the total", func() {
		workspace := newQueryWorkspace()
		result := workspace.run(workspace.root, nil, "def", "main.fake:1:1", "--json")
		Expect(result.code).To(Equal(0), result.stderr)
		var output struct {
			Locations []struct {
				File   string
				Line   int
				Column int
				Text   string
			}
			Total int
		}
		Expect(json.Unmarshal([]byte(result.stdout), &output)).To(Succeed())
		Expect(output.Total).To(Equal(1))
		Expect(output.Locations).To(HaveLen(1))
		Expect(output.Locations[0].File).To(Equal(workspace.file))
		Expect(output.Locations[0].Text).To(Equal("answer here"))
	})

	It("reports a bad question on stderr with status 1", func() {
		workspace := newQueryWorkspace()
		for _, args := range [][]string{
			{"def"},
			{"def", "main.fake"},
			{"def", "main.fake:1:absent"},
			{"def", "main.unknown:1:1"},
			{"def", "main.fake:1:1", "--limit=-1"},
			{"def", "main.fake:1:1", "--timeout=0s"},
		} {
			result := workspace.run(workspace.root, nil, args...)
			Expect(result.code).To(Equal(1), "%v", args)
			Expect(result.stdout).To(BeEmpty())
			Expect(result.stderr).NotTo(BeEmpty())
		}
	})

	It("reads WAYTHROUGH_CONFIG in the command and in the daemon it starts", func() {
		workspace := newQueryWorkspace()
		// The home has no configuration, so only the variable can supply one.
		path := filepath.Join(GinkgoT().TempDir(), "team.yaml")
		Expect(os.Rename(filepath.Join(workspace.home, ".waythrough.yaml"), path)).To(Succeed())

		result := workspace.run(workspace.root, []string{"WAYTHROUGH_CONFIG=" + path},
			"def", "main.fake:1:1")
		Expect(result.code).To(Equal(0), result.stderr)

		result = workspace.run(workspace.root, []string{"WAYTHROUGH_CONFIG=team.yaml"}, "validate")
		Expect(result.code).To(Equal(1))
		Expect(result.stderr).To(ContainSubstring("absolute path"))
	})

	It("restarts a server that failed because it was not installed", func() {
		workspace := newQueryWorkspace()
		installed := filepath.Join(GinkgoT().TempDir(), "server")
		config := "language_servers:\n  - name: fake\n    command: " + installed +
			"\n    args: [-definition-line=4]\n    readiness: handshake\n" +
			"    filetypes: {.fake: fake}\n"
		Expect(os.WriteFile(filepath.Join(workspace.home, ".waythrough.yaml"),
			[]byte(config), 0o600)).To(Succeed())

		result := workspace.run(workspace.root, nil, "def", "main.fake:1:1")
		Expect(result.code).To(Equal(1))
		Expect(result.stderr).To(ContainSubstring("restart"))

		Expect(os.Symlink(fakelspPath, installed)).To(Succeed())
		Expect(workspace.run(workspace.root, nil, "restart", "fake")).
			To(Equal(commandResult{stdout: "fake: ready\n"}))
		Expect(workspace.run(workspace.root, nil, "def", "main.fake:1:1").code).To(Equal(0))
	})

	It("creates a configuration without a prompt", func() {
		workspace := newQueryWorkspace()
		path := filepath.Join(GinkgoT().TempDir(), "team.yaml")
		environment := []string{"WAYTHROUGH_CONFIG=" + path}

		result := workspace.run(workspace.root, environment, "init", "--server=absent")
		Expect(result.code).To(Equal(1))
		Expect(result.stderr).To(ContainSubstring("gopls"))
		Expect(path).NotTo(BeAnExistingFile())

		result = workspace.run(workspace.root, environment, "init", "--server=gopls")
		Expect(result).To(Equal(commandResult{}))
		Expect(workspace.run(workspace.root, environment, "validate").code).To(Equal(0))
	})
})
