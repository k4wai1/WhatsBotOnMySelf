//go:build rupa

package addons

import (
	"testing"

	"whatsbot-go/internal/core"
)

func TestConRupaAddonSeRegistra(t *testing.T) {
	if _, ok := core.DefaultRouter().Lookup("rupa"); !ok {
		t.Fatal("el binario con -tags rupa debe registrar el comando rupa")
	}
}
