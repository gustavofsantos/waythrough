// Package config defines the user configuration schema: the language servers
// Waythrough starts and how to know when each one is ready.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Readiness names how Waythrough decides a language server can answer a
// request, not merely that its process has started.
type Readiness string

const (
	// ReadinessProgress waits for every LSP workDoneProgress token the
	// server opens to close before treating the server as ready.
	ReadinessProgress Readiness = "progress"
	// ReadinessHandshake treats the server as ready as soon as the
	// initialize/initialized handshake completes. An explicit opt-in for
	// servers that do no background indexing.
	ReadinessHandshake Readiness = "handshake"
)

// RootMarkers is an ordered list of project-root priorities. Every inner
// group has equal priority; groups that appear earlier take precedence even
// when a later group's marker is closer to the requested file.
type RootMarkers [][]string

// UnmarshalYAML accepts Neovim's compact shape: a scalar is one priority
// group, while a nested sequence gives several markers equal priority.
func (markers *RootMarkers) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.SequenceNode {
		return fmt.Errorf("root_markers must be a sequence")
	}

	groups := make(RootMarkers, 0, len(value.Content))
	for index, item := range value.Content {
		switch item.Kind {
		case yaml.ScalarNode:
			if item.Tag != "!!str" {
				return fmt.Errorf("root_markers item %d must be a string", index)
			}
			groups = append(groups, []string{item.Value})
		case yaml.SequenceNode:
			group := make([]string, len(item.Content))
			for markerIndex, marker := range item.Content {
				if marker.Kind != yaml.ScalarNode || marker.Tag != "!!str" {
					return fmt.Errorf(
						"root_markers group %d marker %d must be a string",
						index, markerIndex)
				}
				group[markerIndex] = marker.Value
			}
			groups = append(groups, group)
		default:
			return fmt.Errorf("root_markers item %d must be a string or sequence", index)
		}
	}

	*markers = groups
	return nil
}

// LanguageServer is one entry in the user configuration: how to start a language
// server and which files it handles.
type LanguageServer struct {
	Name                  string            `yaml:"name"`
	Command               string            `yaml:"command"`
	Args                  []string          `yaml:"args,omitempty"`
	Readiness             Readiness         `yaml:"readiness,omitempty"`
	RootMarkers           RootMarkers       `yaml:"root_markers,omitempty"`
	Filetypes             map[string]string `yaml:"filetypes"`
	Env                   map[string]string `yaml:"env,omitempty"`
	InitializationOptions map[string]any    `yaml:"initialization_options,omitempty"`
	Hints                 []Hint            `yaml:"hints,omitempty"`
}

// Hint is a construct of the language that a language server cannot follow,
// and what to write instead.
type Hint struct {
	// Pattern is a regular expression, matched against one line at a time.
	Pattern string `yaml:"pattern"`
	Message string `yaml:"message"`
}

// InitializationOptionsJSON returns initialization_options as the JSON a
// server receives, and nil when the entry sets none. It fails for YAML that
// JSON cannot express, such as a mapping with a numeric key; Validate
// reports that before any server starts.
func (entry LanguageServer) InitializationOptionsJSON() ([]byte, error) {
	if entry.InitializationOptions == nil {
		return nil, nil
	}
	// encoding/json refuses a numeric key up to Go 1.26 and turns it into a
	// string from 1.27 on, so the check cannot be left to it.
	if err := checkTextKeys(entry.InitializationOptions); err != nil {
		return nil, fmt.Errorf("initialization_options cannot be sent as JSON: %w", err)
	}
	data, err := json.Marshal(entry.InitializationOptions)
	if err != nil {
		return nil, fmt.Errorf("initialization_options cannot be sent as JSON: %w", err)
	}
	return data, nil
}

// checkTextKeys fails when a mapping inside value has a key that is not
// text. The recursion is bounded by the nesting of the file, which the YAML
// parser limits.
func checkTextKeys(value any) error {
	switch value := value.(type) {
	case map[any]any:
		for key, nested := range value {
			if _, isText := key.(string); !isText {
				return fmt.Errorf("the key %v is not text; put it in quotes", key)
			}
			if err := checkTextKeys(nested); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, nested := range value {
			if err := checkTextKeys(nested); err != nil {
				return err
			}
		}
	case []any:
		for _, nested := range value {
			if err := checkTextKeys(nested); err != nil {
				return err
			}
		}
	}
	return nil
}

// Config is the parsed content of the user configuration file.
type Config struct {
	LanguageServers []LanguageServer `yaml:"language_servers"`
}

// EntryFields lists the fields of a language_servers entry, as YAML names
// them.
func EntryFields() []string {
	entry := reflect.TypeFor[LanguageServer]()
	fields := make([]string, entry.NumField())
	for index := range fields {
		fields[index], _, _ = strings.Cut(entry.Field(index).Tag.Get("yaml"), ",")
	}
	return fields
}

// Load reads and parses the configuration file at path.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read %s: %w", path, err)
	}
	return Parse(data, path)
}

// Parse parses configuration content. source names where data came from,
// for error messages. A caller that must know exactly which bytes it parsed,
// such as one that hashes them, reads the file itself and calls Parse.
func Parse(data []byte, source string) (Config, error) {
	var cfg Config
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		if strings.Contains(err.Error(), "not found in type") {
			return Config{}, fmt.Errorf("parse %s: %w\n  valid fields of an entry in "+
				"language_servers: %s", source, err, strings.Join(EntryFields(), ", "))
		}
		return Config{}, fmt.Errorf("parse %s: %w", source, err)
	}
	return cfg, nil
}
