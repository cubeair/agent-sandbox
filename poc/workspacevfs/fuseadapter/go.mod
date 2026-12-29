module sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter

go 1.26.0

require (
	github.com/go-git/go-billy/v5 v5.9.2
	github.com/hanwen/go-fuse/v2 v2.12.1
	github.com/willscott/go-nfs v0.1.0
	github.com/willscott/go-nfs-client v0.0.0-20261119163802-435f28074572
	golang.org/x/sys v0.49.0
	sigs.k8s.io/agent-sandbox v0.0.0
)

require (
	github.com/google/uuid v1.6.0 // indirect
	github.com/hashicorp/golang-lru/v2 v2.0.7 // indirect
	github.com/klauspost/compress v1.20.1 // indirect
	github.com/rasky/go-xdr v0.0.0-20170124162913-1a41d1a06c93 // indirect
)

replace sigs.k8s.io/agent-sandbox => ../../..
