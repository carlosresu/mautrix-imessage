package bluebubbles

import "testing"

func TestNewReadsPasswordFromEnv(t *testing.T) {
	t.Setenv("BLUEBUBBLES_PASSWORD", "from-env")
	fb := newFakeBridge("http://localhost:1234", "")
	New(fb)
	if got := fb.cfg.BlueBubblesPassword; got != "from-env" {
		t.Fatalf("password = %q, want the BLUEBUBBLES_PASSWORD value", got)
	}
}

func TestNewPrefersConfigPassword(t *testing.T) {
	t.Setenv("BLUEBUBBLES_PASSWORD", "from-env")
	fb := newFakeBridge("http://localhost:1234", "from-config")
	New(fb)
	if got := fb.cfg.BlueBubblesPassword; got != "from-config" {
		t.Fatalf("password = %q, want the config value", got)
	}
}
