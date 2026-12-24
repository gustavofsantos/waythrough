package cli_test

import (
	"encoding/csv"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("output formats", func() {
	readCSV := func(text string) []map[string]string {
		GinkgoHelper()
		records, err := csv.NewReader(strings.NewReader(text)).ReadAll()
		Expect(err).NotTo(HaveOccurred(), text)
		Expect(records).NotTo(BeEmpty())
		var rows []map[string]string
		for _, record := range records[1:] {
			row := map[string]string{}
			for index, name := range records[0] {
				row[name] = record[index]
			}
			rows = append(rows, row)
		}
		return rows
	}

	It("prints every result command as CSV and as JSON", func() {
		workspace := newQueryWorkspace()
		first := map[string]map[string]string{}
		// def comes first, because status reports the daemon it starts.
		for _, command := range [][]string{
			{"def", "main.fake:1:1"}, {"refs", "main.fake:1:1"}, {"status"},
			{"restart", "fake"}, {"doctor", "main.fake"}, {"validate"},
		} {
			result := workspace.run(workspace.root, nil, append(command, "--format", "csv")...)
			Expect(result.code).To(Equal(0), "%v: %s", command, result.stderr)
			rows := readCSV(result.stdout)
			// The fake server knows no references, which prints a header alone.
			if command[0] == "refs" {
				Expect(result.stdout).To(Equal("file,line,column,text\n"))
			} else {
				Expect(rows).NotTo(BeEmpty(), "%v", command)
				first[command[0]] = rows[0]
			}

			result = workspace.run(workspace.root, nil, append(command, "--format", "json")...)
			Expect(result.code).To(Equal(0), "%v: %s", command, result.stderr)
			var object map[string]any
			Expect(json.Unmarshal([]byte(result.stdout), &object)).To(Succeed(), "%v", command)
		}
		Expect(first["def"]).To(Equal(map[string]string{
			"file": workspace.file, "line": "5", "column": first["def"]["column"],
			"text": "answer here",
		}))
		Expect(first["status"]).To(And(
			HaveKeyWithValue("server", "fake"), HaveKeyWithValue("status", "ready"),
			HaveKeyWithValue("daemon_root", workspace.root)))
		Expect(first["doctor"]).To(HaveKeyWithValue("level", "ok"))
		Expect(first["validate"]).To(HaveKeyWithValue("valid", "true"))
	})

	It("keeps a failed doctor report a whole document, and exits 1", func() {
		workspace := newQueryWorkspace()
		Expect(os.WriteFile(filepath.Join(workspace.home, ".waythrough.yaml"),
			[]byte("language_servers:\n  - {name: fake, comand: x}\n"), 0o600)).To(Succeed())

		result := workspace.run(workspace.root, nil, "doctor", "--format=json")
		Expect(result.code).To(Equal(1))
		var report struct {
			OK       bool
			Findings []struct{ Level, Subject, Message string }
		}
		Expect(json.Unmarshal([]byte(result.stdout), &report)).To(Succeed())
		Expect(report.OK).To(BeFalse())
		Expect(report.Findings).To(HaveLen(1))
		Expect(report.Findings[0].Level).To(Equal("fail"))
		Expect(report.Findings[0].Message).To(ContainSubstring("comand"))

		// The message spans lines, which CSV has to quote.
		result = workspace.run(workspace.root, nil, "doctor", "--format=csv")
		Expect(result.code).To(Equal(1))
		Expect(readCSV(result.stdout)).To(ConsistOf(
			HaveKeyWithValue("message", report.Findings[0].Message)))
	})

	It("takes its default from the environment, and lets a flag override it", func() {
		workspace := newQueryWorkspace()
		environment := []string{"WAYTHROUGH_FORMAT=csv"}
		Expect(workspace.run(workspace.root, environment, "validate").stdout).
			To(HavePrefix("config,valid\n"))
		Expect(workspace.run(workspace.root, environment, "validate", "--format=text").stdout).
			To(HavePrefix("ok: "))
		Expect(workspace.run(workspace.root, environment, "validate", "--json").stdout).
			To(HavePrefix("{"))
	})

	It("rejects an unknown or a contradictory format before it does any work", func() {
		workspace := newQueryWorkspace()
		result := workspace.run(workspace.root, nil, "def", "main.fake:1:1", "--format=xml")
		Expect(result.code).To(Equal(1))
		Expect(result.stderr).To(ContainSubstring(`--format must be text, json, or csv, got "xml"`))
		result = workspace.run(workspace.root, []string{"WAYTHROUGH_FORMAT=xml"}, "status")
		Expect(result.code).To(Equal(1))
		Expect(result.stderr).To(ContainSubstring("WAYTHROUGH_FORMAT must be"))
		result = workspace.run(workspace.root, nil, "status", "--json", "--format=csv")
		Expect(result.code).To(Equal(1))
		Expect(workspace.daemonPIDs()).To(BeEmpty())
	})
})
