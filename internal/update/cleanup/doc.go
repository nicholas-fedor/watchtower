// Package cleanup removes the Watchtower containers and images that updates
// leave behind.
//
// At startup it stops and removes the other Watchtower instances in the same
// scope. During each update session it removes the predecessors that a
// self-update renamed, and it removes the images that updates replaced, once
// per image. Both times it also removes the orchestrator containers of
// interrupted ephemeral self-updates.
package cleanup
