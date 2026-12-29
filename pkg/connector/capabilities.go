// mautrix-twitter - A Matrix-Twitter puppeting bridge.
// Copyright (C) 2025 Tulir Asokan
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

package connector

import (
	"context"
	"maps"
	"strings"
	"sync"
	"time"

	"go.mau.fi/util/ffmpeg"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/event"
)

var generalCaps = &bridgev2.NetworkGeneralCapabilities{
	DisappearingMessages: true,
	AggressiveUpdateInfo: true,
	Provisioning: bridgev2.ProvisioningCapabilities{
		ResolveIdentifier: bridgev2.ResolveIdentifierCapabilities{
			CreateDM:       true,
			LookupUsername: true,
			Search:         false, // TODO allow search
		},
	},
}

func (tc *TwitterConnector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return generalCaps
}

func (tc *TwitterConnector) GetBridgeInfoVersion() (info, caps int) {
	return 1, 16
}

func supportedIfFFmpeg() event.CapabilitySupportLevel {
	if ffmpeg.Supported() {
		return event.CapLevelPartialSupport
	}
	return event.CapLevelRejected
}

func capID() string {
	base := "fi.mau.twitter.capabilities.2026_11_13"
	if ffmpeg.Supported() {
		return base + "+ffmpeg"
	}
	return base
}

const MaxTextLength = 10000

var disappearingCaps = &event.DisappearingTimerCapability{
	Types: []event.DisappearingType{event.DisappearingTypeAfterRead},
	Timers: []jsontime.Milliseconds{
		jsontime.MS(5 * time.Minute),
		jsontime.MS(1 * time.Hour),
		jsontime.MS(8 * time.Hour),
		jsontime.MS(24 * time.Hour),
		jsontime.MS(7 * 24 * time.Hour),
		jsontime.MS(28 * 24 * time.Hour),
	},
}

const MaxFileSize = 100 * 1024 * 1024
const maxXChatGIFSize = 15 * 1024 * 1024

var groupCaps *event.RoomFeatures
var dmCaps *event.RoomFeatures
var selfDMCaps *event.RoomFeatures
var xchatGroupCaps *event.RoomFeatures
var initCapsOnce sync.Once

func initCaps() {
	groupCaps = &event.RoomFeatures{
		ID: capID(),
		//Formatting: map[event.FormattingFeature]event.CapabilitySupportLevel{
		//	event.FmtUserLink: event.CapLevelFullySupported,
		//},
		File: event.FileFeatureMap{
			event.MsgImage: {
				MimeTypes: map[string]event.CapabilitySupportLevel{
					"image/jpeg": event.CapLevelFullySupported,
					"image/png":  event.CapLevelFullySupported,
					"image/gif":  event.CapLevelFullySupported,
					"image/webp": event.CapLevelFullySupported,
				},
				Caption:          event.CapLevelFullySupported,
				MaxCaptionLength: MaxTextLength,
				MaxSize:          5 * 1024 * 1024,
			},
			event.MsgVideo: {
				MimeTypes: map[string]event.CapabilitySupportLevel{
					"video/mp4":       event.CapLevelFullySupported,
					"video/quicktime": event.CapLevelFullySupported,
				},
				Caption:          event.CapLevelFullySupported,
				MaxCaptionLength: MaxTextLength,
				MaxSize:          15 * 1024 * 1024,
			},
			event.CapMsgGIF: {
				MimeTypes: map[string]event.CapabilitySupportLevel{
					"image/gif": event.CapLevelFullySupported,
					"video/mp4": event.CapLevelFullySupported,
				},
				Caption:          event.CapLevelFullySupported,
				MaxCaptionLength: MaxTextLength,
				MaxSize:          maxXChatGIFSize,
			},
			event.CapMsgSticker: {
				MimeTypes: map[string]event.CapabilitySupportLevel{
					"image/jpeg": event.CapLevelFullySupported,
					"image/png":  event.CapLevelFullySupported,
					"image/gif":  event.CapLevelFullySupported,
					"image/webp": event.CapLevelFullySupported,
				},
				Caption: event.CapLevelDropped,
				MaxSize: 5 * 1024 * 1024,
			},
			event.CapMsgVoice: {
				MimeTypes: map[string]event.CapabilitySupportLevel{
					"audio/mp4":  event.CapLevelFullySupported,
					"audio/ogg":  supportedIfFFmpeg(),
					"audio/webm": supportedIfFFmpeg(),
					"audio/mpeg": supportedIfFFmpeg(),
					"audio/aac":  supportedIfFFmpeg(),
				},
				Caption: event.CapLevelDropped,
				MaxSize: MaxFileSize,
			},
			event.MsgAudio: {
				MimeTypes: map[string]event.CapabilitySupportLevel{
					"audio/*": event.CapLevelFullySupported,
				},
				Caption:          event.CapLevelFullySupported,
				MaxCaptionLength: MaxTextLength,
				MaxSize:          MaxFileSize,
			},
			event.MsgFile: {
				MimeTypes: map[string]event.CapabilitySupportLevel{
					"*/*": event.CapLevelFullySupported,
				},
				Caption:          event.CapLevelFullySupported,
				MaxCaptionLength: MaxTextLength,
				MaxSize:          MaxFileSize,
			},
		},
		MemberActions: map[event.MemberAction]event.CapabilitySupportLevel{
			event.MemberActionInvite: event.CapLevelFullySupported,
		},
		State: event.StateFeatureMap{
			event.StateRoomName.Type:                {Level: event.CapLevelFullySupported},
			event.StateRoomAvatar.Type:              {Level: event.CapLevelFullySupported},
			event.StateBeeperDisappearingTimer.Type: {Level: event.CapLevelFullySupported},
		},

		MaxTextLength: MaxTextLength,

		Reply: event.CapLevelFullySupported,

		Edit:         event.CapLevelFullySupported,
		EditMaxCount: 10,
		EditMaxAge:   ptr.Ptr(jsontime.S(15 * time.Minute)),
		Reaction:     event.CapLevelFullySupported,
		Delete:       event.CapLevelFullySupported,
		DeleteForMe:  true,

		DeleteChat:            true,
		DeleteChatForEveryone: false,

		DisappearingTimer: disappearingCaps,

		MessageRequest: &event.MessageRequestFeatures{
			AcceptWithButton: event.CapLevelFullySupported,
		},
	}

	dmCaps = ptr.Clone(groupCaps)
	xchatGroupCaps = ptr.Clone(groupCaps)

	xchatGroupCaps.State = event.StateFeatureMap{
		event.StateRoomName.Type:                {Level: event.CapLevelFullySupported},
		event.StateRoomAvatar.Type:              {Level: event.CapLevelFullySupported},
		event.StateBeeperDisappearingTimer.Type: {Level: event.CapLevelFullySupported},
	}
	xchatGroupCaps.MemberActions = event.MemberFeatureMap{
		event.MemberActionInvite: event.CapLevelFullySupported,
		event.MemberActionKick:   event.CapLevelFullySupported,
	}
	xchatGroupCaps.ID += "+xchat.3"

	dmCaps.State = event.StateFeatureMap{
		event.StateBeeperDisappearingTimer.Type: {Level: event.CapLevelFullySupported},
	}
	dmCaps.MemberActions = nil
	dmCaps.ID += "+dm"

	selfDMCaps = ptr.Clone(dmCaps)
	selfDMCaps.ID += "+self"

	dmCaps.BlockUser = true
}

func isXChatGroupPortal(portal *bridgev2.Portal) bool {
	meta, _ := portal.Metadata.(*PortalMetadata)
	return portal.RoomType != database.RoomTypeDM && (strings.HasPrefix(string(portal.ID), "g") || meta.IsXChatConversation())
}

func (tc *TwitterClient) GetCapabilities(_ context.Context, portal *bridgev2.Portal) *event.RoomFeatures {
	baseCaps := groupCaps
	meta, _ := portal.Metadata.(*PortalMetadata)
	if isXChatGroupPortal(portal) {
		baseCaps = xchatGroupCaps
	} else if portal.RoomType == database.RoomTypeDM {
		baseCaps = dmCaps
		if isSelfConversationID(ParsePortalID(portal.ID), ParseUserLoginID(tc.userLogin.ID)) {
			baseCaps = selfDMCaps
		}
	}

	// Disable editing and delete-for-everyone for conversations without encryption keys.
	// Delete-for-me remains supported via the legacy REST deletion API.
	if meta != nil && !meta.CanUseXChat() {
		caps := ptr.Clone(baseCaps)
		caps.Edit = event.CapLevelRejected
		caps.Delete = event.CapLevelRejected
		caps.DisappearingTimer = nil
		caps.State = maps.Clone(baseCaps.State)
		delete(caps.State, event.StateBeeperDisappearingTimer.Type)
		if baseCaps == xchatGroupCaps {
			caps.State = nil
			caps.MemberActions = nil
		}
		caps.File = maps.Clone(baseCaps.File)
		delete(caps.File, event.MsgFile)
		delete(caps.File, event.MsgAudio)
		delete(caps.File, event.CapMsgVoice)
		delete(caps.File, event.CapMsgSticker)
		caps.ID += "+no-edit+no-delete"
		return caps
	}

	return baseCaps
}
