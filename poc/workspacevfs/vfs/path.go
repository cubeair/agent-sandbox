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

package vfs

import (
	"fmt"
	"path"
	"strings"
)

// Normalize turns a caller supplied path into a relative slash path inside the
// virtual root. The empty string and "." both mean the root.
//
// A path that climbs above the root after cleaning (../x) or that is absolute
// is rejected with ErrPathEscapes. The function never consults the host
// filesystem: the same input means the same thing on any platform.
func Normalize(p string) (string, error) {
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("%w: path %q contains NUL", ErrPathEscapes, p)
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: path %q is absolute", ErrPathEscapes, p)
	}
	cleaned := path.Clean(p)
	switch {
	case cleaned == "." || cleaned == "":
		return "", nil
	case cleaned == "..", strings.HasPrefix(cleaned, "../"), strings.HasPrefix(cleaned, "/"):
		return "", fmt.Errorf("%w: path %q resolves above the root", ErrPathEscapes, p)
	}
	return cleaned, nil
}

// splitPath splits a normalized path into its elements.
func splitPath(p string) []string {
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// joinPath joins a directory and a name, treating an empty directory as root.
func joinPath(dir, name string) string {
	if dir == "" {
		return name
	}
	if name == "" {
		return dir
	}
	return dir + "/" + name
}

// parentPath returns the directory part of a normalized path.
func parentPath(p string) string {
	dir := path.Dir(p)
	if dir == "." {
		return ""
	}
	return dir
}

// basePath returns the last element of a normalized path.
func basePath(p string) string {
	if p == "" {
		return ""
	}
	return path.Base(p)
}
