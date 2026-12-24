package codexshared

import "sync"

// runtimeModes shares the applied global mode with refreshers holding older config snapshots.
var runtimeModes sync.Map

type runtimeMode struct {
	enabled   bool
	takeovers uint64
}

func RuntimeEnabled(authDir string, fallback bool) bool {
	if authDir != "" {
		if mode, ok := runtimeModes.Load(authDir); ok {
			return mode.(runtimeMode).enabled
		}
	}
	return fallback
}

// RuntimeTakeovers also tracks on/off transitions between two identical
// configuration snapshots, e.g. after a failed attempt to start the master.
func RuntimeTakeovers(authDir string) uint64 {
	if mode, ok := runtimeModes.Load(authDir); ok {
		return mode.(runtimeMode).takeovers
	}
	return 0
}

func SetRuntimeEnabled(authDir string, enabled bool) {
	if authDir != "" {
		// Mode writes are serialized by the runtime transition for this directory.
		old, _ := runtimeModes.Load(authDir)
		mode, _ := old.(runtimeMode)
		if mode.enabled && !enabled {
			mode.takeovers++
		}
		mode.enabled = enabled
		runtimeModes.Store(authDir, mode)
	}
}
