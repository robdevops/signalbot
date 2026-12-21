package main

import (
	"os"
	"strings"
	"testing"
)

// signalbot@.service is signalbot.service with "-%i" after each name that
// is the instance's own (its env file, state directory, log name) and
// " (%i)" after its description, so a change to one that isn't made to the
// other fails here.
func TestServiceTemplateMatchesService(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	one, tmpl := read("signalbot.service"), read("signalbot@.service")
	for _, line := range []string{"EnvironmentFile=/etc/signalbot-%i.env\n", "StateDirectory=signalbot-%i\n", "SyslogIdentifier=signalbot-%i\n"} {
		if !strings.Contains(tmpl, line) {
			t.Errorf("signalbot@.service has no %q", line)
		}
	}
	_, body, _ := strings.Cut(tmpl, "[Unit]") // after its own header comment
	body = strings.NewReplacer("-%i", "", " (%i)", "").Replace("[Unit]" + body)
	if body != one {
		t.Error("signalbot@.service differs from signalbot.service by more than the instance's names: make the same change to both")
	}
}
