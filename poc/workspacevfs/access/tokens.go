// Copyright 2026 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package access

import (
	"path"
	"strings"
)

// coldFeatureVersion is the version of the token tables, the feature set, and
// the half-life. A stored weight table from another version is reset to the
// universal prior.
//
// It names the only prior the heuristic is allowed to carry: generic words that
// appear in every language ecosystem. A repository name, an organisation name,
// or a concrete file name is not a token and must never be added here.
// TestTokensAreGenericAndVersioned enforces that rule.
const coldFeatureVersion = 1

// manifestTokens name the structure words of a project manifest. Matching is
// done on the extension-free words of a name, so "go.mod" contributes "go" and
// "mod" and matches "mod".
var manifestTokens = []string{
	"mod", "sum", "lock", "manifest", "project", "build", "make", "cmake",
	"cargo", "pom", "gradle", "package", "requirements", "pyproject", "setup",
	"gemfile", "composer", "workspace",
}

// entryTokens name the conventional entry points of a program.
var entryTokens = []string{
	"main", "index", "app", "server", "cmd", "cli", "lib", "core", "init",
	"handler", "router",
}

// dirTokens name the directories that hold a project's own code.
var dirTokens = []string{
	"cmd", "src", "app", "pkg", "internal", "lib", "core", "api", "service", "web",
}

// excludeTokens name the directories that hold generated, vendored, or test
// fixture data. They lower a file's score: reading them is usually wasted.
var excludeTokens = []string{
	"vendor", "node_modules", "dist", "build", "out", "testdata", "fixtures",
	"git", "cache",
}

// languageTokens maps a manifest token to the language family it implies. The
// table is generic: it says that a "cargo" manifest means Rust, not that a
// particular repository is a Rust project.
var languageTokens = map[string]string{
	"mod":          "go",
	"sum":          "go",
	"package":      "javascript",
	"workspace":    "javascript",
	"lock":         "javascript",
	"requirements": "python",
	"pyproject":    "python",
	"setup":        "python",
	"cargo":        "rust",
	"pom":          "java",
	"gradle":       "java",
	"gemfile":      "ruby",
	"composer":     "php",
}

// languageExtensions maps a file extension to a language family. Extensions are
// part of the language, not of a repository, so they are allowed as a prior.
var languageExtensions = map[string]string{
	"go":   "go",
	"js":   "javascript",
	"mjs":  "javascript",
	"cjs":  "javascript",
	"ts":   "javascript",
	"tsx":  "javascript",
	"jsx":  "javascript",
	"py":   "python",
	"rs":   "rust",
	"java": "java",
	"kt":   "java",
	"rb":   "ruby",
	"php":  "php",
}

// nameTokens splits a file or directory name into lower case words. The dot is
// a separator, so "go.mod" yields "go" and "mod" and an extension-free match is
// the default rather than a special case.
func nameTokens(name string) []string {
	lower := strings.ToLower(name)
	fields := strings.FieldsFunc(lower, func(r rune) bool {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return false
		default:
			return true
		}
	})
	return fields
}

// matchesToken reports whether a name contains one of the tokens. A token may
// itself hold a separator, which is why the whole lower case name is compared
// as well as its words.
func matchesToken(name string, tokens []string) bool {
	lower := strings.ToLower(name)
	words := nameTokens(name)
	for _, token := range tokens {
		if lower == token {
			return true
		}
		for _, word := range words {
			if word == token {
				return true
			}
		}
	}
	return false
}

// extensionOf returns the lower case extension of a name without the dot.
func extensionOf(name string) string {
	ext := strings.ToLower(path.Ext(name))
	return strings.TrimPrefix(ext, ".")
}

// languageOfName reports the language family an extension implies.
func languageOfName(name string) string {
	return languageExtensions[extensionOf(name)]
}

// detectLanguage returns the language family a set of paths points at. The
// manifest words are counted; ties break alphabetically so the result is
// deterministic across processes.
func detectLanguage(paths []string) string {
	counts := make(map[string]int)
	for _, p := range paths {
		for _, word := range nameTokens(path.Base(p)) {
			if family, ok := languageTokens[word]; ok {
				counts[family]++
			}
		}
	}
	best := ""
	bestCount := 0
	for family, count := range counts {
		if count > bestCount || (count == bestCount && family < best) {
			best = family
			bestCount = count
		}
	}
	return best
}
