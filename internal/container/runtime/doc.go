// Package runtime detects whether Watchtower manages Docker or Podman.
//
// It asks the daemon, and checks the runtime marker files and the environment
// only when the daemon doesn't answer. Podman needs different handling of some
// container settings when a container is recreated.
package runtime
