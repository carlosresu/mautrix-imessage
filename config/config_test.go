package config

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/rs/zerolog"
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

// TestUpgradeCopiesOnlyExistingKeys fails when upgrade.go copies a key that
// example-config.yaml no longer has. configupgrade would otherwise print
// "Ignoring config field ... missing in base config" for every user config
// that still contains it.
func TestUpgradeCopiesOnlyExistingKeys(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "example-config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var base yaml.Node
	if err = yaml.Unmarshal(raw, &base); err != nil {
		t.Fatal(err)
	}
	file, err := parser.ParseFile(token.NewFileSet(), "upgrade.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	copies := 0
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Copy" || len(call.Args) < 2 {
			return true
		}
		var path []string
		for _, arg := range call.Args[1:] {
			lit, ok := arg.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true // computed path; not checkable statically
			}
			key, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Errorf("unquote %s: %v", lit.Value, err)
				return true
			}
			path = append(path, key)
		}
		copies++
		if !yamlHasPath(base.Content[0], path) {
			t.Errorf("upgrade.go copies %s, which example-config.yaml does not have", strings.Join(path, "->"))
		}
		return true
	})
	if copies == 0 {
		t.Fatal("found no helper.Copy calls; the test is not checking anything")
	}
}

func yamlHasPath(node *yaml.Node, path []string) bool {
	for _, key := range path {
		if node.Kind != yaml.MappingNode {
			return false
		}
		var next *yaml.Node
		for i := 0; i+1 < len(node.Content); i += 2 {
			if node.Content[i].Value == key {
				next = node.Content[i+1]
				break
			}
		}
		if next == nil {
			return false
		}
		node = next
	}
	return true
}

// failingTemplateConfig loads a config whose templates render their input and
// then fail, so tests can check what a template execution error produces.
func failingTemplateConfig(t *testing.T) *Config {
	t.Helper()
	raw := []byte("homeserver:\n  domain: example.com\nbridge:\n" +
		"  username_template: \"imessage_{{.}}{{index . 99}}\"\n" +
		"  displayname_template: \"{{.}} (iMessage){{index . 99}}\"\n")
	cfg := &Config{BaseConfig: &bridgeconfig.BaseConfig{}}
	cfg.BaseConfig.Bridge = &cfg.Bridge
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		t.Fatalf("failed to unmarshal config: %v", err)
	}
	return cfg
}

func TestTemplateErrorKeepsRenderedOutput(t *testing.T) {
	var logBuf bytes.Buffer
	logger := zerolog.New(&logBuf)
	prev := zerolog.DefaultContextLogger
	zerolog.DefaultContextLogger = &logger
	t.Cleanup(func() { zerolog.DefaultContextLogger = prev })

	cfg := failingTemplateConfig(t)
	if got := cfg.Bridge.FormatUsername("+12345"); got != "imessage_12345" {
		t.Errorf("FormatUsername = %q, want the rendered localpart %q", got, "imessage_12345")
	}
	if got := cfg.Bridge.FormatDisplayname("Alice"); got != "Alice (iMessage)" {
		t.Errorf("FormatDisplayname = %q, want the rendered name %q", got, "Alice (iMessage)")
	}
	if n := strings.Count(logBuf.String(), "Failed to execute template"); n != 2 {
		t.Errorf("expected both template errors to be logged, got %d in %q", n, logBuf.String())
	}
}

func TestTemplateErrorKeepsRegistrationNamespace(t *testing.T) {
	cfg := failingTemplateConfig(t)
	re := cfg.MakeUserIDRegex(".*")
	if re.MatchString("@alice:example.com") {
		t.Errorf("user ID regex %s matches a local user outside the bridge namespace", re)
	}
	if !re.MatchString("@imessage_12345:example.com") {
		t.Errorf("user ID regex %s doesn't match a bridge puppet", re)
	}
}
