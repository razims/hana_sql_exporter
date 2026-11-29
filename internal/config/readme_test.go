package config

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"go.yaml.in/yaml/v2"
)

var codeBlockRE = regexp.MustCompile("(?s)```(toml|yaml)\n(.*?)```")

// Every TOML snippet in the README must be a valid configuration and every
// YAML snippet must parse, so the documentation cannot drift from the code.
func TestREADMESnippets(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	blocks := codeBlockRE.FindAllStringSubmatch(string(data), -1)
	if len(blocks) == 0 {
		t.Fatal("no toml/yaml code blocks found in README.md")
	}
	for i, b := range blocks {
		lang, body := b[1], b[2]
		switch lang {
		case "toml":
			if _, err := Parse([]byte(body)); err != nil {
				t.Errorf("README toml block %d is not a valid config: %v", i, err)
			}
		case "yaml":
			var v any
			if err := yaml.Unmarshal([]byte(body), &v); err != nil {
				t.Errorf("README yaml block %d does not parse: %v", i, err)
			}
		}
	}
}
