# NFS transport supply chain review

Scope: the packages the NFS server and its protocol tests compile, and the
modules that appear in the module graph because `go-nfs` declares them.

Method (run inside `poc/workspacevfs/fuseadapter`):

```console
go list -deps ./nfs | grep -E 'github.com|golang.org'
go mod why -m github.com/polydawn/rio
go mod why -m github.com/cyphar/filepath-securejoin
head -3 $(go env GOMODCACHE)/<module>@<version>/LICENSE
```

The distinction between "declared in the module graph" and "compiled into the
binary" matters here: `go-nfs`'s `go.mod` lists seven direct and five indirect
modules, but only seven modules actually reach the linker. The rest are pulled
in by packages we do not import.

## Modules compiled into the server

| Module | Version | License | What it supplies | Release recency |
| --- | --- | --- | --- | --- |
| `github.com/willscott/go-nfs` | v0.1.0 | Apache-2.0 | NFSv3 server, handler interfaces, `helpers` caching handler | Tagged 2026-12-06; README says "Minimally tested" |
| `github.com/go-git/go-billy/v5` | v5.9.2 | Apache-2.0 | `Filesystem` and `Change` interfaces the transport implements | Tagged release, actively used by go-git |
| `github.com/google/uuid` | v1.6.0 | BSD-3-Clause | Opaque handle ids in the caching handler | Tagged release, stable |
| `github.com/hashicorp/golang-lru/v2` | v2.0.7 | MPL-2.0 | LRU for handles and directory verifiers | Tagged release, stable |
| `github.com/rasky/go-xdr` | v0.0.0-20170124162913 | ISC | XDR encoding used by `go-nfs-client`'s `xdr` package | No release since 2017 |
| `github.com/willscott/go-nfs-client` | v0.0.0-20261119163802 | BSD-2-Clause | Only `nfs/xdr`, `nfs/rpc`, and `nfs/util`; the client itself is test-only | Commit 2026-11-19 |
| `golang.org/x/sys` | v0.49.0 | BSD-3-Clause | `unix` helpers in `go-nfs/file` | Go project, current |

## Modules in the graph but not linked

`go list -deps ./nfs` does not contain any of these, and `go mod why -m` reports
"main module does not need module". They stay in the graph because `go-nfs`'s
own `go.mod` requires them for its examples and tests.

| Module | Version | License | Why it is in the graph |
| --- | --- | --- | --- |
| `github.com/willscott/memphis` | v0.0.0-20241203204924 | Apache-2.0 | Required by `go-nfs`; no imported package uses it |
| `github.com/cyphar/filepath-securejoin` | v0.6.1 | BSD-3-Clause AND MPL-2.0 | Transitive from `polydawn/rio` |
| `github.com/polydawn/rio` | v0.0.0-20220823181337 | Apache-2.0 | `go-nfs` requirement; container-build tooling, not used by the server |
| `github.com/polydawn/refmt` | v0.0.0-20201211092308 | MIT | Transitive from `polydawn/rio` |
| `github.com/polydawn/go-timeless-api` | v0.0.0-20220821201550 | Apache-2.0 | Transitive from `polydawn/rio` |
| `github.com/warpfork/go-errcat` | v0.0.0-20180917083543 | Apache-2.0 | Transitive from `polydawn/rio` |

## Findings

1. **No copyleft in the linked binary.** Six of the seven linked modules are
   Apache-2.0, BSD, or ISC. `hashicorp/golang-lru/v2` is MPL-2.0, a file-level
   weak copyleft: it does not reach our files, and we do not modify it. The MPL
   text must travel with a distribution that includes the module, which the Go
   module cache and any `go mod vendor` output already satisfy.
2. **No GPL, AGPL, or SSPL anywhere in the graph**, linked or not.
3. **`go-nfs` is young and self-describes as minimally tested.** The mitigation
   is not a license review but the protocol suite in this directory: 12
   assertions plus read-only, symlink, and concurrency cases. A defect found
   there is a patch candidate against the pinned v0.1.0, not a silent behavior.
4. **Pseudo-versions are pinned.** `go-xdr` (2017) and the `polydawn` modules
   (2020–2022) have no releases. Pinning a commit is reproducible; it also means
   a security fix upstream would not arrive without a deliberate bump.
5. **The risky-looking modules are not in the binary.** `polydawn/rio` and its
   tree are the reason the design asked for this review. They are declared but
   unused by the imported packages, so they add no code and no attack surface
   today. A future `go-nfs` version that imports them would change that; the
   check to rerun is `go list -deps ./nfs`.
6. **`go-nfs-client` is test-only except for three packages.** The protocol
   tests use the client; the server links only its XDR, RPC, and logging
   packages. It is BSD-2-Clause with a VMware NOTICE file.
7. **`golang.org/x/sys` is resolved to v0.49.0**, newer than the v0.46.0
   `go-nfs` asks for. The root module already required a newer version, so the
   build uses one copy; no duplicate major version is linked.

## Limits of this review

- License and version facts come from the module cache on 2026-12-18. No network
  call checked upstream commit activity, issue trackers, or CVEs. "Release
  recency" is derived from tag names and pseudo-version timestamps, not from
  repository history.
- The review covers the modules the NFS transport compiles. It does not
  re-review the root module's Kubernetes dependencies, which the nested module
  also sees through its `replace`.
