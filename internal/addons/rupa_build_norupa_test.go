//go:build !rupa

package addons

import (
	"strings"
	"testing"

	"whatsbot-go/internal/core"
)

func TestSinRupaAddonNoSeRegistra(t *testing.T) {
	router := core.DefaultRouter()
	if _, ok := router.Lookup("rupa"); ok {
		t.Fatal("el binario sin -tags rupa no debe registrar el comando rupa")
	}
	sources, err := helpSources()
	if err != nil {
		t.Fatalf("helpSources: %v", err)
	}
	for _, s := range sources {
		if strings.HasPrefix(s.Name, "rupa") {
			t.Fatalf("el binario sin Rupa no debe analizar %q en la ayuda", s.Name)
		}
	}
}
