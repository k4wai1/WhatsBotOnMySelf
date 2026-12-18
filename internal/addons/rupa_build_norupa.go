//go:build !rupa

package addons

import "whatsbot-go/internal/core"

const rupaBuildEnabled = false

// rupaRegistryAddon devuelve nil en builds sin Rupa (wsboms).
func rupaRegistryAddon() core.Addon { return nil }
