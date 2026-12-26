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

package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/agent-sandbox/poc/workspacevfs/access"
)

// docPath is the reference document the CLI has to agree with.
var docPath = filepath.Join("..", "..", "docs", "poc-workspace-vfs.md")

// readDoc loads the reference document.
func readDoc(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", docPath, err)
	}
	return string(data)
}

// section returns the text between two headings.
func section(t *testing.T, doc, start, end string) string {
	t.Helper()
	from := strings.Index(doc, start)
	if from < 0 {
		t.Fatalf("document has no %q heading", start)
	}
	rest := doc[from+len(start):]
	to := strings.Index(rest, end)
	if to < 0 {
		t.Fatalf("document has no %q heading after %q", end, start)
	}
	return rest[:to]
}

// TestDocsFlagsMatchDefaults fails when a flag name or default drifts from the
// table in the design document.
func TestDocsFlagsMatchDefaults(t *testing.T) {
	fs := flag.NewFlagSet("docs", flag.ContinueOnError)
	policy := &policyFlags{}
	policy.register(fs)
	actual := make(map[string]string)
	fs.VisitAll(func(f *flag.Flag) {
		actual["--"+f.Name] = f.DefValue
	})

	table := section(t, readDoc(t), "### 5.4 Flags", "### 5.5")
	documented := make(map[string]string)
	for line := range strings.SplitSeq(table, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "| `--") {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) < 3 {
			t.Fatalf("malformed flag row %q", line)
		}
		name := strings.Trim(strings.TrimSpace(cells[1]), "`")
		value := cells[2]
		open := strings.Index(value, "`")
		if open < 0 {
			t.Fatalf("row %q has no back quoted default", line)
		}
		rest := value[open+1:]
		closeIndex := strings.Index(rest, "`")
		if closeIndex < 0 {
			t.Fatalf("row %q has an unterminated default", line)
		}
		documented[name] = rest[:closeIndex]
	}
	if len(documented) == 0 {
		t.Fatal("the document lists no flags")
	}
	for name, want := range documented {
		got, ok := actual[name]
		if !ok {
			t.Errorf("the document lists %s, which the CLI does not define", name)
			continue
		}
		if got != want {
			t.Errorf("%s default is %q in the CLI and %q in the document", name, got, want)
		}
	}
	for name := range actual {
		if _, ok := documented[name]; !ok {
			t.Errorf("the CLI defines %s, which the document does not list", name)
		}
	}
}

// TestDocsSampleOutputMatchesMetrics fails when the documented session output
// stops matching what the tool prints.
func TestDocsSampleOutputMatchesMetrics(t *testing.T) {
	doc := readDoc(t)
	marker := "<!-- session-metrics -->"
	from := strings.Index(doc, marker)
	if from < 0 {
		t.Fatalf("document has no %s marker", marker)
	}
	rest := doc[from+len(marker):]
	open := strings.Index(rest, "```text\n")
	if open < 0 {
		t.Fatal("the marker is not followed by a text block")
	}
	rest = rest[open+len("```text\n"):]
	closeIndex := strings.Index(rest, "```")
	if closeIndex < 0 {
		t.Fatal("the sample output block is not closed")
	}
	documented := strings.TrimRight(rest[:closeIndex], "\n")
	sample := access.Metrics{
		SessionID:      "s1",
		Mode:           "auto",
		Policy:         access.PolicyLRU,
		SnapshotID:     "snap",
		Ops:            2,
		Reads:          1,
		Hits:           1,
		HitRatio:       1,
		BytesRequested: 10,
		FirstReadUs:    1000,
		SessionMs:      2,
		ActiveMs:       1,
		ModelSessions:  1,
		PlanFiles:      1,
		PlanBytes:      10,
		GateNotes:      "g1_warmup,g4_warmup",
		RetentionFiles: 1,
		RetentionBytes: 10,
		PrefetchFiles:  1,
		PrefetchBytes:  10,
		HotBytes:       10,
		Coldstart:      string(access.ColdstartShadow),
	}
	if got := sample.String(); got != documented {
		t.Fatalf("documented session output differs from Metrics.String():\n--- documented\n%s\n--- actual\n%s", documented, got)
	}
}

// TestDocsVersionBitsMatchCode keeps the documented schema versions tied to the
// constants a reader would trust.
func TestDocsVersionBitsMatchCode(t *testing.T) {
	doc := readDoc(t)
	for _, want := range []string{
		fmt.Sprintf("`model_version=%d`", access.ModelVersion),
		fmt.Sprintf("`stat_version=%d`", access.StatVersion),
		fmt.Sprintf("`feature_version=%d`", access.FeatureVersion),
		"`chunk_config`",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("the document does not state %s", want)
		}
	}
}
