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
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
)

// cmdVerify reads a sample of the workspace through every variant and compares
// the bytes with the source. It is the correctness gate the timing cannot give.
func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	common := addCommon(fs)
	reposFlag := fs.String("repos", "agent-sandbox,cilium", "comma separated repository names")
	samples := fs.Int("samples", 40, "files to read through every variant")
	cacheBytes := fs.Int64("cache-bytes", 512<<20, "cache quota")
	if err := fs.Parse(args); err != nil {
		return err
	}
	specs := map[string]RepoSpec{}
	if _, list, err := common.resolve(); err != nil {
		return err
	} else {
		for _, item := range list {
			specs[item.Name] = item
		}
	}
	stateValue, err := loadState(common.resultsDir)
	if err != nil {
		return err
	}
	ctx := context.Background()
	verifyDir := filepath.Join(common.dataDir, "verify")
	if err := mkdirAll(verifyDir); err != nil {
		return err
	}
	reportPath := filepath.Join(common.resultsDir, "verify.csv")
	file, err := os.Create(reportPath)
	if err != nil {
		return err
	}
	defer file.Close()
	writer := csv.NewWriter(file)
	defer writer.Flush()
	if err := writer.Write([]string{"repo", "variant", "mode", "files", "reads", "mismatches", "readErrors", "result"}); err != nil {
		return err
	}
	failures := 0
	for _, repo := range parseList(*reposFlag) {
		ws, snap, err := lookupRepo(stateValue, repo)
		if err != nil {
			return err
		}
		trace, expected, err := writeVerifyTrace(ws, filepath.Join(common.resultsDir, "traces", repo, "verify.jsonl"), *samples, common.seed)
		if err != nil {
			return err
		}
		type variantRun struct {
			variant string
			mode    string
		}
		runs := []variantRun{
			{variantFull, "proc"}, {variantOnDemand, "proc"}, {variantOnDemand, "mount"},
		}
		for _, item := range runs {
			dirs := runDirs{
				base:     filepath.Join(verifyDir, repo, item.mode+"-"+item.variant),
				work:     filepath.Join(verifyDir, repo, item.mode+"-"+item.variant),
				cacheDir: filepath.Join(verifyDir, repo, item.mode+"-"+item.variant, "cache"),
				stateDir: filepath.Join(verifyDir, repo, item.mode+"-"+item.variant, "state"),
				spoolDir: filepath.Join(verifyDir, repo, item.mode+"-"+item.variant, "spool"),
				mountPoint: filepath.Join(verifyDir, repo, item.mode+"-"+item.variant, "mnt"),
				resultPath: filepath.Join(verifyDir, repo, item.mode+"-"+item.variant, "result.json"),
				repo: repo, class: "verify", mode: item.mode, variant: item.variant, rep: 1,
			}
			for _, dir := range []string{dirs.cacheDir, dirs.stateDir, dirs.spoolDir} {
				if err := os.RemoveAll(dir); err != nil {
					return err
				}
			}
			if err := mkdirAll(dirs.base); err != nil {
				return err
			}
			var result SessionResult
			if item.mode == "mount" {
				result, err = runFuseSession(ctx, fuseConfig{
					RunID: "verify", Repo: repo, Commit: ws.Commit, SnapshotID: snap.SnapshotID,
					StoreDir: snap.StoreDir, SourceDir: ws.Dir, Variant: item.variant, Class: "verify",
					Rep: 1, Session: 1, TracePath: trace, WorkDir: dirs.work, CacheDir: dirs.cacheDir,
					StateDir: dirs.stateDir, SpoolDir: dirs.spoolDir, MountPoint: dirs.mountPoint,
					ResultPath: dirs.resultPath, CacheBytes: *cacheBytes, MemoryBytes: 256 << 20,
					PolicyMode: string(policyFor(item.variant)), Spec: specs[repo],
				})
			} else {
				ops, readErr := readTrace(trace)
				if readErr != nil {
					return readErr
				}
				result, err = runProcSession(ctx, procOptions{
					RunID: "verify", Repo: repo, Commit: ws.Commit, SnapshotID: snap.SnapshotID,
					StoreDir: snap.StoreDir, SourceDir: ws.Dir, Variant: item.variant, Class: "verify",
					Rep: 1, Session: 1, Trace: TraceFile{Ops: ops}, WorkDir: dirs.work, CacheDir: dirs.cacheDir,
					StateDir: dirs.stateDir, SpoolDir: dirs.spoolDir, CacheBytes: *cacheBytes,
					MemoryBytes: 256 << 20, PolicyMode: policyFor(item.variant), Spec: specs[repo],
				})
			}
			if err != nil {
				return fmt.Errorf("verify %s %s %s: %w", repo, item.variant, item.mode, err)
			}
			status := "pass"
			if result.Mismatches != 0 || result.ReadErrors != 0 || result.Reads != expected {
				status = "fail"
				failures++
			}
			fmt.Fprintf(os.Stderr, "verify: %-13s %-2s %-5s files=%d reads=%d/%d mismatches=%d errors=%d %s\n",
				repo, item.variant, item.mode, *samples, result.Reads, expected, result.Mismatches, result.ReadErrors, status)
			if err := writer.Write([]string{repo, item.variant, item.mode, fmt.Sprint(*samples),
				i64(result.Reads), i64(result.Mismatches), i64(result.ReadErrors), status}); err != nil {
				return err
			}
		}
	}
	if failures > 0 {
		return fmt.Errorf("%d verification runs failed", failures)
	}
	return nil
}

// writeVerifyTrace writes a trace that reads every sampled file completely and
// returns the number of read operations it expects.
func writeVerifyTrace(ws WorkspaceInfo, tracePath string, samples int, seed int64) (string, int64, error) {
	if err := mkdirAll(filepath.Dir(tracePath)); err != nil {
		return "", 0, err
	}
	file, err := os.Create(tracePath)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	writer := bufio.NewWriterSize(file, 64<<10)
	var reads int64
	for _, rel := range samplePaths(ws.Dir, samples, seed) {
		info, err := os.Stat(filepath.Join(ws.Dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", 0, err
		}
		op := Op{Op: "stat", Path: rel}
		data, _ := json.Marshal(op)
		fmt.Fprintf(writer, "%s\n", data)
		for offset := int64(0); offset < info.Size(); offset += traceChunk {
			length := min64(info.Size()-offset, traceChunk)
			read := Op{Op: "readat", Path: rel, Offset: offset, Length: length}
			data, _ := json.Marshal(read)
			fmt.Fprintf(writer, "%s\n", data)
			reads++
		}
	}
	if err := writer.Flush(); err != nil {
		return "", 0, err
	}
	return tracePath, reads, nil
}
