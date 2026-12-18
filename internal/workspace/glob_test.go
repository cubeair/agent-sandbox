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

package workspace

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMatchAny(t *testing.T) {
	tests := []struct {
		name     string
		patterns []string
		path     string
		want     bool
	}{
		{name: "exact file", patterns: []string{"AGENTS.md"}, path: "AGENTS.md", want: true},
		{name: "exact file does not match deeper path", patterns: []string{"AGENTS.md"}, path: "sub/AGENTS.md", want: false},
		{name: "star stays in one segment", patterns: []string{"*.json"}, path: "settings.json", want: true},
		{name: "star does not cross segments", patterns: []string{"*.json"}, path: "sub/settings.json", want: false},
		{name: "double star crosses segments", patterns: []string{"**/*.json"}, path: "a/b/settings.json", want: true},
		{name: "trailing double star", patterns: []string{".agent/**"}, path: ".agent/tools/tool.json", want: true},
		{name: "directory selects its subtree", patterns: []string{".agent"}, path: ".agent/tools/tool.json", want: true},
		{name: "directory with trailing slash", patterns: []string{"src/"}, path: "src/main.go", want: true},
		{name: "leading dot slash is ignored", patterns: []string{"./src/**"}, path: "src/deep/main.go", want: true},
		{name: "double star in the middle", patterns: []string{"src/**/*.go"}, path: "src/a/b/c.go", want: true},
		{name: "double star matches zero segments", patterns: []string{"src/**/main.go"}, path: "src/main.go", want: true},
		{name: "no pattern matches", patterns: nil, path: "anything", want: false},
		{name: "unrelated pattern", patterns: []string{"data/**"}, path: "src/main.go", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, matchAny(tt.patterns, tt.path))
		})
	}
}
