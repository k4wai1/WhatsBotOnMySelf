//go:build rupa

package addons

import "whatsbot-go/internal/core"

const rupaBuildEnabled = true

// rupaRegistryAddon devuelve el addon Rupa solo en builds con -tags rupa.
func rupaRegistryAddon() core.Addon { return Rupa{} }
