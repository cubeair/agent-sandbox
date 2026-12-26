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
	"path"
	"strings"
)

// matchAny reports whether the slash-separated relative path name matches one
// of the patterns.
//
// A pattern follows path.Match per segment, plus two conveniences the callers
// of --first-screen-glob need: `**` matches any number of segments, and a
// pattern that names a directory also selects everything below it, so
// `--first-screen-glob .agent` covers `.agent/settings.json` without the caller
// spelling out `**`.
func matchAny(patterns []string, name string) bool {
	segments := strings.Split(name, "/")
	for _, pattern := range patterns {
		pat := strings.TrimSuffix(strings.TrimPrefix(path.Clean(pattern), "./"), "/")
		if pat == "" || pat == "." {
			continue
		}
		for prefix := len(segments); prefix > 0; prefix-- {
			if matchSegments(strings.Split(pat, "/"), segments[:prefix]) {
				return true
			}
		}
	}
	return false
}

// matchSegments matches pattern segments against name segments, where the
// pattern segment `**` matches zero or more name segments.
func matchSegments(pattern, name []string) bool {
	type state struct{ p, n int }
	failed := map[state]struct{}{}
	var match func(p, n int) bool
	match = func(p, n int) bool {
		key := state{p, n}
		if _, seen := failed[key]; seen {
			return false
		}
		ok := false
		switch {
		case p == len(pattern):
			ok = n == len(name)
		case pattern[p] == "**":
			for skip := n; skip <= len(name) && !ok; skip++ {
				ok = match(p+1, skip)
			}
		case n == len(name):
			ok = false
		default:
			segment, err := path.Match(pattern[p], name[n])
			ok = err == nil && segment && match(p+1, n+1)
		}
		if !ok {
			failed[key] = struct{}{}
		}
		return ok
	}
	return match(0, 0)
}
