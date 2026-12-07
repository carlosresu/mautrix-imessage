package main

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridge/bridgeconfig"

	"go.mau.fi/mautrix-imessage/config"
)

func TestLogStartupConfigWarnings(t *testing.T) {
	const (
		hungry   = bridgeconfig.SoftwareHungry
		standard = bridgeconfig.SoftwareStandard
		never    = config.PrivateChatPortalMetaNever
		dflt     = config.PrivateChatPortalMetaDefault
	)
	for _, tc := range []struct {
		software    bridgeconfig.HomeserverSoftware
		meta        config.PrivateChatPortalMetaMode
		customEmoji bool
		directList  bool
		want        []string
	}{
		{hungry, never, false, false, nil},
		{standard, dflt, false, true, nil},
		{standard, never, true, false, []string{"imessage.bluebubbles_custom_emoji_reactions"}},
		{hungry, dflt, false, false, []string{"bridge.private_chat_portal_meta"}},
		{hungry, "", false, false, []string{"bridge.private_chat_portal_meta"}},
		{hungry, never, false, true, []string{"bridge.sync_direct_chat_list"}},
		{hungry, dflt, true, true, []string{
			"imessage.bluebubbles_custom_emoji_reactions",
			"bridge.private_chat_portal_meta",
			"bridge.sync_direct_chat_list",
		}},
	} {
		cfg := &config.Config{BaseConfig: &bridgeconfig.BaseConfig{}}
		cfg.Homeserver.Software = tc.software
		cfg.Bridge.PrivateChatPortalMeta = tc.meta
		cfg.Bridge.SyncDirectChatList = tc.directList
		cfg.IMessage.BlueBubblesCustomEmojiReactions = tc.customEmoji

		var buf bytes.Buffer
		zlog := zerolog.New(&buf)
		logStartupConfigWarnings(&zlog, cfg)
		var got []string
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			var entry struct{ Level, Option string }
			if line != "" && json.Unmarshal([]byte(line), &entry) == nil && entry.Level == "warn" {
				got = append(got, entry.Option)
			}
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%+v: warned about %v, want %v", tc, got, tc.want)
		}
	}
}
