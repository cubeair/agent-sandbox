module sigs.k8s.io/agent-sandbox/poc/workspacevfs-rwbench

go 1.26.0

toolchain go1.27.4

require (
	github.com/hanwen/go-fuse/v2 v2.9.0
	sigs.k8s.io/agent-sandbox v0.0.0
)

require golang.org/x/sys v0.49.0 // indirect

replace sigs.k8s.io/agent-sandbox => ../..
