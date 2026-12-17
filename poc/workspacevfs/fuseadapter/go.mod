module sigs.k8s.io/agent-sandbox/poc/workspacevfs/fuseadapter

go 1.26.0

require (
	github.com/hanwen/go-fuse/v2 v2.12.1
	golang.org/x/sys v0.49.0
	sigs.k8s.io/agent-sandbox v0.0.0
)

replace sigs.k8s.io/agent-sandbox => ../../..
