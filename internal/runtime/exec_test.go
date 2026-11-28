package runtime

import (
	"reflect"
	"strings"
	"testing"
)

func TestValidateTerminalType(t *testing.T) {
	for _, value := range []string{"", "xterm-256color", "screen.xterm+unicode"} {
		if err := ValidateTerminalType(value); err != nil {
			t.Errorf("valid terminal type %q: %v", value, err)
		}
	}
	for _, value := range []string{"xterm\nTERM=evil", "xterm;sh", strings.Repeat("x", 129)} {
		if err := ValidateTerminalType(value); err == nil {
			t.Errorf("invalid terminal type %q accepted", value)
		}
	}
}

func TestSetEnvironmentValueReplacesExistingEntries(t *testing.T) {
	got := setEnvironmentValue([]string{"PATH=/bin", "TERM=vt100", "TERM=ansi"}, "TERM", "xterm-256color")
	want := []string{"PATH=/bin", "TERM=xterm-256color"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("environment=%v want=%v", got, want)
	}
}
