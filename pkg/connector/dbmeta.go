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
	"crypto/ecdh"
	"crypto/rand"
	"time"

	"go.mau.fi/util/exerrors"
	"go.mau.fi/util/exmaps"
	"go.mau.fi/util/random"
	"maunium.net/go/mautrix/bridgev2/database"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

func (tc *TwitterConnector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{
		Reaction: nil,
		Portal: func() any {
			return &PortalMetadata{}
		},
		Message: func() any {
			return &MessageMetadata{}
		},
		Ghost: nil,
		UserLogin: func() any {
			return &UserLoginMetadata{}
		},
	}
}

// PortalMetadata stores per-conversation data in the portal.
type PortalMetadata struct {
	// Encryption keys for XChat messages, keyed by keyVersion
	ConversationKeys         map[string]*ConversationKeyData `json:"conversation_keys,omitempty"`
	ConversationKeysNotForUs map[string]string               `json:"conversation_keys_not_for_us,omitempty"`

	// Server token for XChat API
	ConversationToken string `json:"conversation_token,omitempty"`
	XChatTrusted      *bool  `json:"xchat_trusted,omitempty"`
	// Key versions that already got an "unable to decrypt" notice in this chat.
	UndecryptableKeyVersions []string `json:"undecryptable_key_versions,omitempty"`
	// Sequence ID of the newest disappearing timer change or message whose timer was applied to the portal
	DisappearTimerSequenceID string `json:"disappear_timer_sequence_id,omitempty"`
	XChatRemovedFromGroup    bool   `json:"xchat_removed_from_group,omitzero"`
}

// CanUseXChat returns true if this conversation has encryption keys
// to use the XChat protocol. Independent of social trust status.
func (m *PortalMetadata) CanUseXChat() bool {
	return m != nil && len(m.ConversationKeys) > 0
}

// IsXChatConversation returns true when the conversation has been observed on
// XChat. Plaintext XChat conversations have a token but no conversation keys.
func (m *PortalMetadata) IsXChatConversation() bool {
	return m != nil && (m.ConversationToken != "" || len(m.ConversationKeys) > 0)
}

// CanBackfillXChat returns true when the conversation has been observed on
// XChat. Unlike interactive actions, history fetches can bootstrap a missing
// conversation key from the key-change events returned with the page.
func (m *PortalMetadata) CanBackfillXChat() bool {
	return m.IsXChatConversation()
}

type UserLoginMetadata struct {
	Cookies           string                      `json:"cookies"`
	SecretKey         string                      `json:"secret_key,omitempty"`
	SigningKey        string                      `json:"signing_key,omitempty"`
	SigningKeyVersion string                      `json:"signing_key_version,omitempty"`
	PushKeys          *PushKeys                   `json:"push_keys,omitempty"`
	BrowserHeaders    *twittermeow.BrowserHeaders `json:"browser_headers,omitempty"`

	Session            *twittermeow.CachedSession `json:"session,omitempty"`
	MaxUserSequenceID  string                     `json:"max_user_sequence_id,omitempty"` // Last processed sequence ID for incremental inbox fetching
	MessagePullVersion *int                       `json:"message_pull_version,omitempty"`
	XChatInboxCursor   *XChatInboxCursorData      `json:"xchat_inbox_cursor,omitempty"` // Next inbox page to import when a full sync is in progress
	XChatFailedEvents  map[string]string          `json:"xchat_failed_events,omitempty"`

	PinnedConversationIDs         []string           `json:"pinned_conversation_ids,omitempty"`
	PinnedConversationsSequenceID string             `json:"pinned_conversations_sequence_id,omitempty"`
	DeletedRemovedGroups          exmaps.Set[string] `json:"deleted_removed_groups,omitempty"`

	// Migration tracking fields
	MigratedAt           *time.Time `json:"migrated_at,omitempty"`            // When encryption keys were first obtained via migration
	PendingEncryptedSync bool       `json:"pending_encrypted_sync,omitempty"` // True if encrypted rooms need full backfill after migration
}

type XChatInboxCursorData struct {
	MaxLocalSequenceID string `json:"max_local_sequence_id,omitempty"`

	CursorID        string `json:"cursor_id,omitempty"`
	GraphSnapshotID string `json:"graph_snapshot_id,omitempty"`
}

// ConversationKeyData stores a conversation encryption key.
// Stored in PortalMetadata.ConversationKeys, keyed by keyVersion.
type ConversationKeyData struct {
	KeyVersion string     `json:"key_version"`
	Key        []byte     `json:"key"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
}

type MessageMetadata struct {
	EditCount        int    `json:"edit_count,omitempty"`
	XChatClientMsgID string `json:"xchat_client_msg_id,omitempty"` // UUID/txn id for locally-sent messages
	LastXChatEditID  string `json:"last_xchat_edit_id,omitempty"`

	Notice *XChatNoticeMetadata `json:"notice,omitempty"`
	// ReplacedNotice is set when a notice was edited into the real message, so the Matrix event
	// content (which still holds the notice) isn't used for reply quotes.
	ReplacedNotice bool `json:"replaced_notice,omitempty"`
}

// XChatNoticeMetadata describes a message bridged as a notice, so replies and redeliveries can handle it.
type XChatNoticeMetadata struct {
	Type       types.MessageNoticeType  `json:"type"`
	SenderID   string                   `json:"sender_id,omitempty"`
	KeyVersion string                   `json:"key_version,omitempty"`
	CallCard   *payload.ReplyAVCallCard `json:"call_card,omitempty"`
}

func (m *MessageMetadata) CopyFrom(other any) {
	o, ok := other.(*MessageMetadata)
	if !ok || o == nil || m == nil {
		return
	}
	if o.EditCount > m.EditCount {
		m.EditCount = o.EditCount
	}
	if m.XChatClientMsgID == "" {
		m.XChatClientMsgID = o.XChatClientMsgID
	}
	m.LastXChatEditID = maxXChatSequenceID(m.LastXChatEditID, o.LastXChatEditID)
	if m.Notice == nil {
		m.Notice = o.Notice
	}
	m.ReplacedNotice = m.ReplacedNotice || o.ReplacedNotice
}

type PushKeys struct {
	P256DH  []byte `json:"p256dh"`
	Auth    []byte `json:"auth"`
	Private []byte `json:"private"`
}

func (m *UserLoginMetadata) GeneratePushKeys() {
	privateKey := exerrors.Must(ecdh.P256().GenerateKey(rand.Reader))
	m.PushKeys = &PushKeys{
		P256DH:  privateKey.Public().(*ecdh.PublicKey).Bytes(),
		Auth:    random.Bytes(16),
		Private: privateKey.Bytes(),
	}
}
