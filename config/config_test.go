package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	up "go.mau.fi/util/configupgrade"
	"gopkg.in/yaml.v3"
	"maunium.net/go/mautrix/bridge/bridgeconfig"

	"go.mau.fi/mautrix-imessage/imessage"
)

// decodeStrict decodes raw and fails on unknown keys in the sections this
// package owns, so the example config and the structs cannot drift apart.
func decodeStrict(t *testing.T, raw []byte) *Config {
	t.Helper()
	cfg := &Config{BaseConfig: &bridgeconfig.BaseConfig{}}
	cfg.BaseConfig.Bridge = &cfg.Bridge
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		t.Fatalf("failed to unmarshal config: %v", err)
	}
	var top struct {
		IMessage yaml.Node `yaml:"imessage"`
		Bridge   yaml.Node `yaml:"bridge"`
	}
	if err := yaml.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	for _, section := range []struct {
		node *yaml.Node
		into any
	}{{&top.IMessage, &imessage.PlatformConfig{}}, {&top.Bridge, &BridgeConfig{}}} {
		encoded, err := yaml.Marshal(section.node)
		if err != nil {
			t.Fatal(err)
		}
		dec := yaml.NewDecoder(bytes.NewReader(encoded))
		dec.KnownFields(true)
		if err = dec.Decode(section.into); err != nil {
			t.Fatalf("strict decode failed: %v", err)
		}
	}
	return cfg
}

func TestExampleConfig(t *testing.T) {
	path := filepath.Join("..", "example-config.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	upgraded, _, err := up.Do(path, false, &up.StructUpgrader{
		SimpleUpgrader: up.SimpleUpgrader(DoUpgrade),
		Blocks:         SpacedBlocks,
		Base:           string(raw),
	})
	if err != nil {
		t.Fatalf("DoUpgrade failed: %v", err)
	}
	for name, data := range map[string][]byte{"example": raw, "upgraded": upgraded} {
		cfg := decodeStrict(t, data)
		if err = cfg.Validate(); err != nil {
			t.Errorf("%s config invalid: %v", name, err)
		}
		if cfg.Bridge.SyncDirectChatList || cfg.IMessage.BlueBubblesCustomEmojiReactions {
			t.Errorf("%s config enables an option that should default to off", name)
		}
	}
}

func TestValidate(t *testing.T) {
	for _, tc := range []struct {
		url, meta string
		ok        bool
	}{
		{"http://localhost:1234", "", true},
		{"https://bb.example.com/subpath", "never", true},
		{"", "", false},
		{"localhost:1234", "", false},
		{"ws://localhost:1234", "", false},
		{"http://", "", false},
		{"http://localhost:1234", "nevr", false},
	} {
		cfg := Config{
			IMessage: imessage.PlatformConfig{BlueBubblesURL: tc.url},
			Bridge:   BridgeConfig{PrivateChatPortalMeta: PrivateChatPortalMetaMode(tc.meta)},
		}
		if err := cfg.Validate(); (err == nil) != tc.ok {
			t.Errorf("Validate(%q, %q) = %v, want ok=%t", tc.url, tc.meta, err, tc.ok)
		}
	}
}
