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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

// Planner decides which files a cold-start heuristic loads before an agent
// session begins. Variant H runs a Planner; A, B, and C do not.
//
// The interface is the seam for the algorithm work. A planner sees only stable
// metadata (path, size, repository, commit) and the session id, so two runs of
// the same planner produce the same plan. Implementations must be deterministic
// and must not read the workspace: the same plan is executed for every
// repetition, and the report compares them.
type Planner interface {
	// Name identifies the planner in the CSV and the report.
	Name() string
	// Plan returns the files to preload, in load order.
	Plan(ctx context.Context, in PlanInput) (Plan, error)
}

// PlanInput is everything a planner may use.
type PlanInput struct {
	Repo       string
	Commit     string
	SnapshotID string
	Session    string
	Files      []PlanFile
}

// PlanFile is one file's stable metadata.
type PlanFile struct {
	Path string
	Size int64
}

// Plan is an ordered preload list.
type Plan struct {
	Planner string     `json:"planner"`
	Items   []PlanItem `json:"items"`
	Files   int        `json:"files"`
	Bytes   int64      `json:"bytes"`
	Notes   []string   `json:"notes,omitempty"`
}

// PlanItem is one preload read.
type PlanItem struct {
	Path   string `json:"path"`
	Offset int64  `json:"offset"`
	Length int64  `json:"length"`
	Rule   string `json:"rule,omitempty"`
	// Size is the whole file size, which the runner uses to cap the read.
	Size int64 `json:"size"`
}

// policyFile is the JSON a policy author writes.
//
// Example:
//
//	{
//	  "name": "go-sources-first",
//	  "maxFiles": 400,
//	  "maxBytes": 33554432,
//	  "rules": [
//	    {"name": "readme", "glob": "README.md", "whole": true},
//	    {"name": "go-head", "suffix": ".go", "prefix": "internal/", "maxFiles": 200}
//	  ]
//	}
type policyFile struct {
	Name     string       `json:"name"`
	MaxFiles int          `json:"maxFiles"`
	MaxBytes int64        `json:"maxBytes"`
	Rules    []policyRule `json:"rules"`
}

// policyRule is one ordered selection rule. A rule matches a file when every
// field it sets matches: prefix on the path, suffix on the path, and glob on
// the full path.
type policyRule struct {
	Name     string `json:"name"`
	Prefix   string `json:"prefix"`
	Suffix   string `json:"suffix"`
	Glob     string `json:"glob"`
	MaxFiles int    `json:"maxFiles"`
	MaxBytes int64  `json:"maxBytes"`
	// Whole preloads the whole file instead of the first preloadChunk bytes.
	Whole bool `json:"whole"`
}

// preloadChunk is how much of a file a rule preloads unless it asks for the
// whole file. It matches the read a grep or a file viewer issues first.
const preloadChunk int64 = 64 << 10

// rulesPlanner implements Planner from the JSON policy.
type rulesPlanner struct{ policy policyFile }

// loadPolicy reads a policy file.
func loadPolicy(path string) (Planner, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var policy policyFile
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&policy); err != nil {
		return nil, fmt.Errorf("parse policy %s: %w", path, err)
	}
	if len(policy.Rules) == 0 {
		return nil, fmt.Errorf("policy %s has no rules", path)
	}
	return &rulesPlanner{policy: policy}, nil
}

// Name returns the policy name.
func (p *rulesPlanner) Name() string {
	if p.policy.Name == "" {
		return "rules"
	}
	return p.policy.Name
}

// Plan walks the rules in order and returns the selected files.
func (p *rulesPlanner) Plan(_ context.Context, in PlanInput) (Plan, error) {
	out := Plan{Planner: p.Name()}
	seen := make(map[string]bool, len(in.Files))
	totalBytes := int64(0)
	for _, rule := range p.policy.Rules {
		if p.policy.MaxFiles > 0 && len(out.Items) >= p.policy.MaxFiles {
			out.Notes = append(out.Notes, "stopped at the policy maxFiles cap")
			break
		}
		files := 0
		bytes := int64(0)
		for _, file := range in.Files {
			if !rule.matches(file.Path) || seen[file.Path] || file.Size == 0 {
				continue
			}
			length := min64(file.Size, preloadChunk)
			if rule.Whole {
				length = file.Size
			}
			if rule.MaxFiles > 0 && files >= rule.MaxFiles {
				out.Notes = append(out.Notes, "rule "+rule.name()+" hit its maxFiles cap")
				break
			}
			if rule.MaxBytes > 0 && bytes+length > rule.MaxBytes {
				out.Notes = append(out.Notes, "rule "+rule.name()+" hit its maxBytes cap")
				break
			}
			if p.policy.MaxBytes > 0 && totalBytes+length > p.policy.MaxBytes {
				out.Notes = append(out.Notes, "stopped at the policy maxBytes cap")
				return out, nil
			}
			seen[file.Path] = true
			out.Items = append(out.Items, PlanItem{
				Path: file.Path, Offset: 0, Length: length, Rule: rule.name(), Size: file.Size,
			})
			files++
			bytes += length
			totalBytes += length
		}
	}
	out.Files = len(out.Items)
	out.Bytes = totalBytes
	return out, nil
}

// matches reports whether every field the rule sets matches the path.
func (r policyRule) matches(p string) bool {
	if r.Prefix != "" && !strings.HasPrefix(p, r.Prefix) {
		return false
	}
	if r.Suffix != "" && !strings.HasSuffix(p, r.Suffix) {
		return false
	}
	if r.Glob != "" {
		if ok, err := path.Match(r.Glob, p); err != nil || !ok {
			return false
		}
	}
	return true
}

// name returns the rule label used in plan notes.
func (r policyRule) name() string {
	if r.Name != "" {
		return r.Name
	}
	return strings.TrimSpace(r.Prefix + r.Suffix + r.Glob)
}

// stubPlanner is variant H without a supplied policy. It exists so the
// interface can be exercised end to end; it preloads nothing.
type stubPlanner struct{}

// Name returns the stub name.
func (stubPlanner) Name() string { return "stub-none" }

// Plan returns an empty plan and says so.
func (stubPlanner) Plan(_ context.Context, _ PlanInput) (Plan, error) {
	return Plan{Planner: "stub-none", Notes: []string{"no policy was supplied; variant H preloads nothing"}}, nil
}

// plannerFor returns the planner for variant H. A policy path selects the rules
// planner; otherwise H runs the empty stub.
func plannerFor(policyPath string) (Planner, error) {
	if policyPath == "" {
		return stubPlanner{}, nil
	}
	return loadPolicy(policyPath)
}

// readPlanFiles loads the file list the generator wrote.
func readPlanFiles(path string) ([]PlanFile, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var files []PlanFile
	decoder := json.NewDecoder(file)
	for {
		var entry struct {
			Path string `json:"path"`
			Size int64  `json:"size"`
		}
		if err := decoder.Decode(&entry); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		files = append(files, PlanFile{Path: entry.Path, Size: entry.Size})
	}
	return files, nil
}
