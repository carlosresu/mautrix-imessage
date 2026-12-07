// mautrix-imessage - A Matrix-iMessage puppeting bridge.
// Copyright (C) 2022 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package config

import (
	"fmt"
	"strconv"
	"strings"
	"text/template"

	"maunium.net/go/mautrix/bridge/bridgeconfig"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-imessage/imessage"
)

type Config struct {
	*bridgeconfig.BaseConfig `yaml:",inline"`

	IMessage imessage.PlatformConfig `yaml:"imessage"`
	Bridge   BridgeConfig            `yaml:"bridge"`
}

func (c *Config) Validate() error {
	if err := c.Bridge.Validate(); err != nil {
		return err
	}
	return c.IMessage.Validate()
}

type PrivateChatPortalMetaMode string

const (
	PrivateChatPortalMetaDefault PrivateChatPortalMetaMode = "default"
	PrivateChatPortalMetaAlways  PrivateChatPortalMetaMode = "always"
	PrivateChatPortalMetaNever   PrivateChatPortalMetaMode = "never"
)

type BridgeConfig struct {
	User id.UserID `yaml:"user"`

	UsernameTemplate    string `yaml:"username_template"`
	DisplaynameTemplate string `yaml:"displayname_template"`

	PersonalFilteringSpaces bool `yaml:"personal_filtering_spaces"`

	DeliveryReceipts    bool `yaml:"delivery_receipts"`
	MessageStatusEvents bool `yaml:"message_status_events"`
	SendErrorNotices    bool `yaml:"send_error_notices"`
	MaxHandleSeconds    int  `yaml:"max_handle_seconds"`

	SyncDirectChatList    bool   `yaml:"sync_direct_chat_list"`
	LoginSharedSecret     string `yaml:"login_shared_secret"`
	DoublePuppetServerURL string `yaml:"double_puppet_server_url"`
	Backfill              struct {
		Enable               bool    `yaml:"enable"`
		InitialLimit         int     `yaml:"initial_limit"`
		InitialSyncMaxAge    float64 `yaml:"initial_sync_max_age"`
		UnreadHoursThreshold int     `yaml:"unread_hours_threshold"`
	} `yaml:"backfill"`
	PeriodicSync bool `yaml:"periodic_sync"`
	MediaViewer  struct {
		URL        string `yaml:"url"`
		Homeserver string `yaml:"homeserver"`
		SMSMinSize int    `yaml:"sms_min_size"`
		IMMinSize  int    `yaml:"imessage_min_size"`
		Template   string `yaml:"template"`
	} `yaml:"media_viewer"`
	ConvertTIFF           bool                      `yaml:"convert_tiff"`
	CommandPrefix         string                    `yaml:"command_prefix"`
	ForceUniformDMSenders bool                      `yaml:"force_uniform_dm_senders"`
	DisableSMSPortals     bool                      `yaml:"disable_sms_portals"`
	FederateRooms         bool                      `yaml:"federate_rooms"`
	CaptionInMessage      bool                      `yaml:"caption_in_message"`
	PrivateChatPortalMeta PrivateChatPortalMetaMode `yaml:"private_chat_portal_meta"`

	Encryption bridgeconfig.EncryptionConfig `yaml:"encryption"`

	usernameTemplate    *template.Template
	displaynameTemplate *template.Template
}

var _ bridgeconfig.BridgeConfig = BridgeConfig{}

func (bc BridgeConfig) Validate() error {
	switch bc.PrivateChatPortalMeta {
	case "", PrivateChatPortalMetaDefault, PrivateChatPortalMetaAlways, PrivateChatPortalMetaNever:
		return nil
	default:
		return fmt.Errorf("invalid private_chat_portal_meta %q (must be default, always, or never)", bc.PrivateChatPortalMeta)
	}
}

func (bc BridgeConfig) GetResendBridgeInfo() bool                          { return false }
func (bc BridgeConfig) GetEncryptionConfig() bridgeconfig.EncryptionConfig { return bc.Encryption }
func (bc BridgeConfig) EnableMessageStatusEvents() bool                    { return bc.MessageStatusEvents }
func (bc BridgeConfig) EnableMessageErrorNotices() bool                    { return bc.SendErrorNotices }
func (bc BridgeConfig) GetCommandPrefix() string                           { return bc.CommandPrefix }

func (bc BridgeConfig) GetManagementRoomTexts() bridgeconfig.ManagementRoomTexts {
	return bridgeconfig.ManagementRoomTexts{
		Welcome:          "Hello, I'm an iMessage bridge bot.",
		WelcomeConnected: "Use `help` for help.",
	}
}

type umBridgeConfig BridgeConfig

func (bc *BridgeConfig) UnmarshalYAML(unmarshal func(any) error) (err error) {
	if err = unmarshal((*umBridgeConfig)(bc)); err != nil {
		return err
	}
	if bc.usernameTemplate, err = template.New("username").Parse(bc.UsernameTemplate); err != nil {
		return err
	}
	bc.displaynameTemplate, err = template.New("displayname").Parse(bc.DisplaynameTemplate)
	return err
}

func (bc BridgeConfig) FormatDisplayname(name string) string {
	var buf strings.Builder
	if err := bc.displaynameTemplate.Execute(&buf, name); err != nil {
		return name
	}
	return buf.String()
}

func (bc BridgeConfig) FormatUsername(username string) string {
	if _, err := strconv.Atoi(strings.TrimPrefix(username, "+")); err == nil && strings.HasPrefix(username, "+") {
		username = username[1:]
	} else {
		username = id.EncodeUserLocalpart(username)
	}
	var buf strings.Builder
	if err := bc.usernameTemplate.Execute(&buf, username); err != nil {
		return username
	}
	return buf.String()
}
