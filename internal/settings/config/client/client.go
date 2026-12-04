package client

// Client holds the container client options and the revive-stopped update
// option, which depends on include-stopped.
type Client struct {
	// WarnOnHeadFailure is the HEAD pull failure warning strategy
	// (--warn-on-head-failure / WATCHTOWER_WARN_ON_HEAD_FAILURE: always, auto, never).
	WarnOnHeadFailure string
	// IncludeStopped includes created and exited containers in updates
	// (--include-stopped / WATCHTOWER_INCLUDE_STOPPED).
	IncludeStopped bool
	// IncludeRestarting includes containers that are restarting
	// (--include-restarting / WATCHTOWER_INCLUDE_RESTARTING).
	IncludeRestarting bool
	// ReviveStopped starts stopped containers after update when IncludeStopped is active
	// (--revive-stopped / WATCHTOWER_REVIVE_STOPPED).
	ReviveStopped bool
	// RemoveVolumes removes attached volumes before updating
	// (--remove-volumes / WATCHTOWER_REMOVE_VOLUMES).
	RemoveVolumes bool
}
