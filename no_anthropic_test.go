package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// anthropicWords is what a request of Lamplighter's own to Anthropic would
// need: its hosts, the OAuth endpoints and headers, Claude Code's user
// agent, and the files that hold a Claude sign-in. Lamplighter reads the
// Claude quota only from Magpie (GET /v1/magpie/quotas?kept=1 and POST
// /v1/magpie/quotas/refresh), reads no Claude credential, and sends Claude
// requests only through Magpie's gateway, with the anthropic-version
// header of its /v1/messages.
var anthropicWords = regexp.MustCompile(`(?i)anthropic\.com|claude\.ai/|claude-cli|anthropic-beta|api/oauth|claudeAiOauth|\.credentials\.json|claude-accounts`)

// No source shipped with Lamplighter, nor its documentation, names
// anthropicWords. Tests and test data may, to check that nothing does.
func TestSourcesSendNothingToAnthropic(t *testing.T) {
	var checked int
	for _, root := range []string{"main.go", "internal", "npm", "scripts", "docs", "README.md", "README_EN.md", "AGENTS.md", "package.json"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "test" || d.Name() == "testdata" || d.Name() == "node_modules" || d.Name() == "dist" {
					return filepath.SkipDir
				}
				return nil
			}
			name := d.Name()
			if strings.HasSuffix(name, "_test.go") || strings.Contains(name, ".test.") || strings.HasSuffix(name, "_test.cjs") {
				return nil
			}
			switch filepath.Ext(name) {
			case ".go", ".js", ".mjs", ".cjs", ".html", ".css", ".sh", ".md", ".json":
			default:
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			checked++
			for i, line := range strings.Split(string(b), "\n") {
				if m := anthropicWords.FindString(line); m != "" {
					t.Errorf("%s:%d names %q", path, i+1, m)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if checked < 20 {
		t.Fatalf("checked only %d files", checked)
	}
}
