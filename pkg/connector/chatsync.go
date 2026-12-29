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
	"encoding/base64"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exmaps"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/crypto"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/methods"
)

// Conversation type constants for Twitter DM conversations.
const (
	ConversationTypeOneToOne = "ONE_TO_ONE"
	ConversationTypeGroupDM  = "GROUP_DM"
	// Bounds requests when older pages hold only XChat conversations or duplicates.
	maxOlderTrustedRESTInboxPages = 20
)

func isXChatPortalForLogin(portal *bridgev2.Portal, loginID networkid.UserLoginID) bool {
	if portal == nil || portal.Portal == nil || (portal.Receiver != "" && portal.Receiver != loginID) {
		return false
	}
	meta, ok := portal.Metadata.(*PortalMetadata)
	return ok && meta.IsXChatConversation()
}

func xchatInboxItemTrust(item *response.XChatInboxItem) *bool {
	defer func() { _ = recover() }()
	if item == nil {
		return nil
	}
	encodedEvents := make([]string, 0, len(item.LatestMessageEvents)+len(item.EncodedMessageEvents)+len(item.LatestConversationKeyChangeEvents)+1)
	encodedEvents = append(encodedEvents, item.LatestMessageEvents...)
	encodedEvents = append(encodedEvents, item.EncodedMessageEvents...)
	encodedEvents = append(encodedEvents, item.LatestConversationKeyChangeEvents...)
	if item.LatestNotifiableMessageCreateEvent != "" {
		encodedEvents = append(encodedEvents, item.LatestNotifiableMessageCreateEvent)
	}

	var trusted *bool
	latestSequenceID := ""
	for _, encoded := range encodedEvents {
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			continue
		}
		var evt payload.MessageEvent
		if err = payload.Decode(decoded, &evt); err != nil || evt.IsTrusted == nil {
			continue
		}
		sequenceID := ptr.Val(evt.SequenceId)
		if trusted != nil && (sequenceID == "" && latestSequenceID != "" ||
			sequenceID != "" && latestSequenceID != "" && compareIntStrings(sequenceID, latestSequenceID) < 0) {
			continue
		}
		value := *evt.IsTrusted
		trusted = &value
		latestSequenceID = sequenceID
	}
	return trusted
}

func (tc *TwitterClient) applyXChatTrustToChatInfo(info *bridgev2.ChatInfo, trusted bool) {
	info.ExtraUpdates = bridgev2.MergeExtraUpdaters(info.ExtraUpdates, func(ctx context.Context, portal *bridgev2.Portal) bool {
		meta, ok := portal.Metadata.(*PortalMetadata)
		if !ok || meta == nil {
			return false
		}
		effectiveTrusted := trusted
		if meta.XChatTrusted != nil && *meta.XChatTrusted {
			effectiveTrusted = true
		}
		messageRequest := !effectiveTrusted
		changed := portal.MessageRequest != messageRequest
		portal.MessageRequest = messageRequest
		if changed && !messageRequest {
			userPortal, err := tc.userLogin.Bridge.DB.UserPortal.Get(ctx, tc.userLogin.UserLogin, portal.PortalKey)
			if err != nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to get user portal to mark accepted message request as read")
			} else if userPortal != nil && !userPortal.LastRead.IsZero() {
				err = tc.HandleMatrixReadReceipt(ctx, &bridgev2.MatrixReadReceipt{Portal: portal, ReadUpTo: userPortal.LastRead})
				if err != nil {
					zerolog.Ctx(ctx).Err(err).Msg("Failed to mark accepted message request as read")
				}
			}
		}
		if meta.XChatTrusted == nil || *meta.XChatTrusted != effectiveTrusted {
			meta.XChatTrusted = ptr.Ptr(effectiveTrusted)
			changed = true
		}
		return changed
	})
}

func (tc *TwitterClient) syncXChatTrust(
	ctx context.Context,
	conversationID string,
	trusted *bool,
	timestamp time.Time,
	streamOrder int64,
) bool {
	if trusted == nil {
		return true
	}
	if ctx == nil {
		ctx = context.TODO()
	}
	portalKey := tc.MakePortalKeyFromID(conversationID)
	portal, err := tc.connector.br.GetPortalByKey(ctx, portalKey)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to get XChat portal for trust update")
		return false
	}
	meta, _ := portal.Metadata.(*PortalMetadata)
	effectiveTrusted := *trusted
	if meta != nil && meta.XChatTrusted != nil && *meta.XChatTrusted {
		effectiveTrusted = true
	}
	if meta != nil && meta.XChatTrusted != nil && *meta.XChatTrusted == effectiveTrusted && portal.MessageRequest == !effectiveTrusted {
		return true
	}

	chatInfo := &bridgev2.ChatInfo{}
	tc.applyXChatTrustToChatInfo(chatInfo, *trusted)
	if current := bridgev2.GetRemoteEventFromContext(ctx); current != nil && current.GetPortalKey().ID == portalKey.ID {
		portal.UpdateInfo(ctx, chatInfo, tc.userLogin, nil, timestamp)
		return true
	}
	return tc.queueXChatRemoteEventWithPortalRepair(ctx, conversationID, &simplevent.ChatInfoChange{
		EventMeta: simplevent.EventMeta{
			Type:        bridgev2.RemoteEventChatInfoChange,
			PortalKey:   portalKey,
			Timestamp:   timestamp,
			StreamOrder: streamOrder,
		},
		ChatInfoChange: &bridgev2.ChatInfoChange{ChatInfo: chatInfo},
	})
}

func shouldEmitChatInfoUpdate(chatInfo *bridgev2.ChatInfo, portalRoomType database.RoomType) bool {
	if chatInfo == nil {
		return false
	}
	if chatInfo.MessageRequest != nil || chatInfo.ExtraUpdates != nil {
		return true
	}

	// DM room title/avatar are member-derived, so always emit ChatInfoChange
	// for existing DM rooms to refresh stale member profile info.
	if chatInfo.Type != nil && *chatInfo.Type == database.RoomTypeDM {
		return true
	}
	if chatInfo.Name != nil && *chatInfo.Name != "" {
		return true
	}
	if chatInfo.Avatar != nil {
		return true
	}
	if chatInfo.Members != nil && (chatInfo.Members.IsFull || len(chatInfo.Members.MemberMap) > 0) {
		return true
	}
	return chatInfo.Type != nil && portalRoomType != *chatInfo.Type
}

// syncXChatChannel syncs a single conversation from XChat inbox data.
// Creates the portal synchronously if it doesn't exist.
func (tc *TwitterClient) syncXChatChannel(ctx context.Context, item *response.XChatInboxItem, users map[string]*types.User) (*database.Message, error) {
	potentialGroupKey := networkid.PortalKey{ID: MakePortalID(item.ConversationDetail.ConversationID)}
	if _, isGroup := restGroupPortalAliasKey(potentialGroupKey); isGroup {
		defer tc.lockGroupPortal(item.ConversationDetail.ConversationID)()
	}
	log := zerolog.Ctx(ctx)

	if tc.isXChatItemDeletedByViewer(item) {
		kept, err := tc.deleteExistingXChatPortal(ctx, item)
		if err != nil {
			return nil, err
		}
		if !kept {
			return nil, nil
		}
	}
	if tc.shouldSkipDeletedRemovedGroupItem(item) {
		return nil, nil
	}

	conv := tc.xchatItemToConversation(ctx, item, users)
	if conv == nil || conv.ConversationID == "" {
		return nil, fmt.Errorf("convert XChat inbox item to conversation")
	}

	portalKey := tc.MakePortalKey(conv)
	if restKey, ok := restGroupPortalAliasKey(portalKey); ok {
		restPortal, err := tc.connector.br.GetExistingPortalByKey(ctx, restKey)
		if err != nil {
			log.Warn().Err(err).
				Str("conversation_id", conv.ConversationID).
				Msg("Failed to check for REST group portal alias")
			return nil, fmt.Errorf("check REST group portal alias: %w", err)
		} else if restPortal != nil {
			result, _, err := tc.connector.br.ReIDPortal(ctx, restKey, portalKey)
			if err != nil {
				log.Warn().Err(err).
					Str("conversation_id", conv.ConversationID).
					Msg("Failed to reconcile REST group portal into XChat portal")
				return nil, fmt.Errorf("reconcile REST group portal alias: %w", err)
			}
			if result != bridgev2.ReIDResultNoOp {
				log.Info().
					Stringer("source_portal_key", restKey).
					Stringer("target_portal_key", portalKey).
					Int("reid_result", int(result)).
					Msg("Reconciled REST group portal into XChat portal")
			}
		}
	}

	// Get or create portal in database
	portal, err := tc.connector.br.GetPortalByKey(ctx, portalKey)
	if err != nil {
		log.Warn().Err(err).
			Str("conversation_id", conv.ConversationID).
			Msg("Failed to get/create portal")
		return nil, fmt.Errorf("get or create XChat portal: %w", err)
	}
	chatInfo := tc.xchatItemToChatInfo(ctx, item, users, conv)
	var latestMessage *database.Message
	if portal.MXID != "" {
		latestMessage, err = tc.connector.br.DB.Message.GetLastNonFakePartAtOrBeforeTime(ctx, portal.PortalKey, time.Now().Add(10*time.Second))
		if err != nil {
			return nil, fmt.Errorf("get XChat snapshot message boundary: %w", err)
		}
	}

	if evt := bridgev2.GetRemoteEventFromContext(ctx); evt != nil && evt.GetPortalKey().ID == portal.PortalKey.ID {
		// Key refresh can run inside this portal's synchronous event handler.
		tc.expectMuteEcho(ctx, portal, conv.Muted)
		portal.UpdateInfo(ctx, chatInfo, tc.userLogin, nil, time.Time{})
	} else if latestMessage == nil || shouldEmitChatInfoUpdate(chatInfo, portal.RoomType) {
		result := tc.userLogin.QueueRemoteEvent(&simplevent.ChatResync{
			EventMeta: simplevent.EventMeta{
				Type: bridgev2.RemoteEventChatResync, PortalKey: portal.PortalKey,
				CreatePortal: true, Timestamp: time.Now(),
			},
			GetChatInfoFunc: func(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
				tc.expectMuteEcho(ctx, portal, conv.Muted)
				return chatInfo, nil
			},
			CheckNeedsBackfillFunc: func(_ context.Context, latestMessage *database.Message) (bool, error) {
				return latestMessage == nil, nil
			},
		})
		if !xchatRemoteEventHandled(result) {
			return latestMessage, fmt.Errorf("resync XChat portal: %v", result.Error)
		}
	}

	log.Debug().
		Str("conversation_id", conv.ConversationID).
		Stringer("portal_mxid", portal.MXID).
		Msg("XChat channel synced")
	return latestMessage, nil
}

// xchatItemToConversation converts an XChatInboxItem to a types.Conversation.
func (tc *TwitterClient) xchatItemToConversation(ctx context.Context, item *response.XChatInboxItem, users map[string]*types.User) *types.Conversation {
	detail := item.ConversationDetail

	conv := &types.Conversation{
		ConversationID: detail.ConversationID,
		Trusted:        true,
		Muted:          detail.IsMuted,
	}
	if trusted := xchatInboxItemTrust(item); trusted != nil {
		conv.Trusted = *trusted
	}

	if isXChatGroupDetail(detail) {
		conv.Type = ConversationTypeGroupDM
	} else {
		conv.Type = ConversationTypeOneToOne
	}

	// Build participants list
	for _, p := range detail.ParticipantsResults {
		userID, _ := xchatUserFromResult(p)
		if userID == "" {
			continue
		}
		conv.Participants = append(conv.Participants, types.Participant{
			UserID: userID,
		})
	}

	// Set sort timestamp from group metadata if available
	if detail.GroupMetadata != nil && detail.GroupMetadata.UpdatedAtMsec != "" {
		conv.SortTimestamp = detail.GroupMetadata.UpdatedAtMsec
		conv.AvatarImageHttps = detail.GroupMetadata.GroupAvatarURL
		if name := tc.decryptGroupName(ctx, detail.ConversationID, detail.GroupMetadata.GroupName); name != "" {
			conv.Name = name
		}
	}

	return conv
}

// xchatItemToChatInfo converts an XChatInboxItem to bridgev2 chat info.
func (tc *TwitterClient) xchatItemToChatInfo(ctx context.Context, item *response.XChatInboxItem, users map[string]*types.User, conv *types.Conversation) *bridgev2.ChatInfo {
	log := zerolog.Ctx(ctx)
	detail := item.ConversationDetail
	conversationID := detail.ConversationID
	if conversationID == "" && conv != nil {
		conversationID = conv.ConversationID
	}

	log.Debug().
		Str("conversation_id", conversationID).
		Int("participants_count", len(detail.ParticipantsResults)).
		Int("group_members_count", len(detail.GroupMembersResults)).
		Int("users_map_count", len(users)).
		Msg("xchatItemToChatInfo building member list")

	isGroup := isXChatGroupDetail(detail) || strings.HasPrefix(conversationID, "g")

	memberResults := make([]response.XChatUserResult, 0, len(detail.ParticipantsResults)+len(detail.GroupMembersResults)+len(detail.GroupAdminsResults))
	memberResults = append(memberResults, detail.ParticipantsResults...)
	memberResults = append(memberResults, detail.GroupMembersResults...)
	memberResults = append(memberResults, detail.GroupAdminsResults...)

	memberByID := make(map[string]response.XChatUserResult, len(memberResults))
	memberOrder := make([]string, 0, len(memberResults))
	for _, r := range memberResults {
		userID, _ := xchatUserFromResult(r)
		if userID == "" {
			continue
		}
		r.RestID = userID
		if existing, ok := memberByID[userID]; ok {
			memberByID[userID] = preferXChatUserResult(existing, r)
			continue
		}
		memberByID[userID] = r
		memberOrder = append(memberOrder, userID)
	}

	var adminIDs map[string]struct{}
	if isGroup && len(detail.GroupAdminsResults) > 0 {
		adminIDs = make(map[string]struct{}, len(detail.GroupAdminsResults))
		for _, r := range detail.GroupAdminsResults {
			if userID, _ := xchatUserFromResult(r); userID != "" {
				adminIDs[userID] = struct{}{}
			}
		}
	}

	memberMap := make(bridgev2.ChatMemberMap, len(memberByID))
	for _, restID := range memberOrder {
		p := memberByID[restID]
		_, bestUser := xchatUserFromResult(p)
		if users != nil {
			if candidate := users[p.RestID]; xchatUserProfileQuality(candidate) > xchatUserProfileQuality(bestUser) {
				bestUser = candidate
			}
		}
		tc.userCacheLock.RLock()
		if candidate := tc.userCache[p.RestID]; xchatUserProfileQuality(candidate) > xchatUserProfileQuality(bestUser) {
			bestUser = candidate
		}
		tc.userCacheLock.RUnlock()
		var userInfo *bridgev2.UserInfo
		if hasXChatUserDisplayInfo(bestUser) {
			userInfo = tc.connector.wrapUserInfo(tc.client, bestUser)
		}
		log.Debug().
			Str("rest_id", p.RestID).
			Bool("has_result", p.Result != nil).
			Bool("has_user_info", userInfo != nil).
			Msg("xchatItemToChatInfo adding participant")
		var powerLevel *int
		if adminIDs != nil {
			powerLevel = ptr.Ptr(xchatMemberPowerLevel)
			if _, isAdmin := adminIDs[p.RestID]; isAdmin {
				powerLevel = ptr.Ptr(xchatAdminPowerLevel)
			}
		}
		memberMap.Set(bridgev2.ChatMember{
			EventSender: tc.MakeEventSender(p.RestID),
			UserInfo:    userInfo,
			PowerLevel:  powerLevel,
		})
	}

	log.Debug().
		Int("final_member_count", len(memberMap)).
		Msg("xchatItemToChatInfo finished building members")

	// Some 1:1 XChat conversation-data responses can contain empty/partial participants_results
	// during initial bootstrap. Fall back to parsing participant IDs from the conversation ID
	// and fetch user info so DM room names are correct on first room creation.
	if !isGroup && len(memberMap) < 2 {
		reason := "partial_participants_results"
		if len(memberMap) == 0 {
			reason = "empty_participants_results"
		}
		normalizedConversationID, parts, ok := parseDMParticipantIDs(conversationID)
		if ok {
			beforeCount := len(memberMap)
			fallbackMembers := tc.buildChatMembersFromUserIDs(ctx, normalizedConversationID, parts, nil)
			for _, member := range fallbackMembers.MemberMap {
				// Preserve already resolved participant metadata when fallback lookup misses.
				if _, exists := memberMap[member.Sender]; exists && member.UserInfo == nil {
					continue
				}
				memberMap.Set(member)
			}
			log.Info().
				Str("conversation_id", normalizedConversationID).
				Str("reason", reason).
				Int("parsed_member_count", len(parts)).
				Int("member_count_before", beforeCount).
				Int("member_count_after", len(memberMap)).
				Msg("Applied DM participant fallback for XChat chat info")
		} else {
			log.Debug().
				Str("conversation_id", normalizedConversationID).
				Int("parts", len(parts)).
				Msg("Skipping DM participant fallback: could not parse 1:1 conversation ID")
		}
	}

	trusted := xchatInboxItemTrust(item)
	membersAreFull := xchatGroupMembersAreFull(detail) && len(memberMap) > 0
	if !isGroup {
		_, participantIDs, parsed := parseDMParticipantIDs(conversationID)
		if parsed {
			expectedMembers := make(exmaps.Set[string], len(participantIDs))
			for _, participantID := range participantIDs {
				expectedMembers.Add(participantID)
			}
			membersAreFull = len(memberMap) >= len(expectedMembers)
		} else {
			membersAreFull = len(memberMap) >= 2
		}
	}

	selfUserID := tc.currentUserID()
	removedFromGroup := isGroup && isXChatGroupRemovedForSelf(detail, selfUserID, membersAreFull)
	keepRemovedReadOnly := removedFromGroup && !tc.isSharedGroupPortal(ctx, conversationID)
	if keepRemovedReadOnly {
		memberMap.Set(bridgev2.ChatMember{
			EventSender: tc.MakeEventSender(selfUserID),
			Membership:  event.MembershipJoin,
			PowerLevel:  ptr.Ptr(xchatMemberPowerLevel),
		})
	}

	info := &bridgev2.ChatInfo{
		Members: &bridgev2.ChatMemberList{
			// A missing group_members_results field is a partial response, not an
			// authoritative empty group. Treating it as full would remove existing
			// Matrix members during a transient/compact API response.
			IsFull:           membersAreFull,
			TotalMemberCount: len(memberMap),
			MemberMap:        memberMap,
		},
		CanBackfill: true,
	}
	if trusted != nil {
		tc.applyXChatTrustToChatInfo(info, *trusted)
	}

	if isGroup {
		info.Type = ptr.Ptr(database.RoomTypeDefault)
		switch {
		case keepRemovedReadOnly:
			info.Members.PowerLevels = xchatRemovedGroupPowerLevels()
			info.ExtraUpdates = bridgev2.MergeExtraUpdaters(info.ExtraUpdates, setXChatRemovedFromGroup(true))
		case membersAreFull && !removedFromGroup:
			info.Members.PowerLevels = xchatGroupPowerLevels(detail.GroupMetadata, true)
			info.ExtraUpdates = bridgev2.MergeExtraUpdaters(info.ExtraUpdates, setXChatRemovedFromGroup(false))
			tc.clearDeletedRemovedGroup(ctx, conversationID)
		default:
			info.Members.PowerLevels = xchatGroupPowerLevels(detail.GroupMetadata, removedFromGroup)
		}
		if conv != nil && conv.AvatarImageHttps != "" {
			info.Avatar = tc.makeGroupAvatar(conversationID, conv.AvatarImageHttps, "")
		} else if detail.GroupMetadata != nil && detail.GroupMetadata.GroupAvatarURL != "" {
			info.Avatar = tc.makeGroupAvatar(conversationID, detail.GroupMetadata.GroupAvatarURL, "")
		}
		if conv != nil && conv.Name != "" {
			info.Name = &conv.Name
		} else if detail.GroupMetadata != nil {
			if name := tc.decryptGroupName(ctx, conversationID, detail.GroupMetadata.GroupName); name != "" {
				info.Name = &name
			}
		}
	} else {
		info.Type = ptr.Ptr(database.RoomTypeDM)
		tc.applySelfDMNameAndAvatar(ctx, conversationID, info, users, nil)
	}
	mutedUntil := bridgev2.Unmuted
	if detail.IsMuted {
		mutedUntil = event.MutedForever
	}
	info.UserLocal = &bridgev2.UserLocalPortalInfo{MutedUntil: &mutedUntil}
	if tc.xchatItemArchived(item) && tc.effectiveArchiveTag() != "" && !tc.isConversationPinned(conversationID) {
		info.UserLocal.Tag = ptr.Ptr(tc.effectiveArchiveTag())
	}
	tc.applyPinAtCreation(ctx, conversationID, info)

	ttlMsec := detail.MessageTTLMsec
	if detail.GroupMetadata != nil {
		ttlMsec = detail.GroupMetadata.MessageTTLMsec
	}
	if ttl, err := strconv.ParseInt(ttlMsec, 10, 64); err == nil {
		applyXChatSnapshotDisappearTimer(info, xchatDisappearSetting(time.Duration(ttl)*time.Millisecond), xchatItemMaxSequenceID(item))
	}

	return info
}

func (tc *TwitterClient) decryptGroupName(ctx context.Context, conversationID, encName string) string {
	if encName == "" {
		return ""
	}
	if !isProbablyEncryptedGroupName(encName) {
		return encName
	}

	keyVersion := ""
	if parts := strings.SplitN(encName, ":", 2); len(parts) == 2 && parts[0] != "" {
		keyVersion = parts[0]
		encName = parts[1]
	}

	km := tc.client.GetKeyManager()
	var convKey *crypto.ConversationKey
	var err error

	if keyVersion != "" {
		convKey, err = km.GetConversationKey(ctx, conversationID, keyVersion)
		if err != nil {
			zerolog.Ctx(ctx).Warn().
				Err(err).
				Str("conversation_id", conversationID).
				Str("key_version", keyVersion).
				Msg("Failed to get conversation key for group name by version")
			return ""
		}
	}

	if convKey == nil || len(convKey.Key) == 0 {
		if keyVersion != "" {
			zerolog.Ctx(ctx).Debug().
				Str("conversation_id", conversationID).
				Str("key_version", keyVersion).
				Msg("Conversation key with required version missing; cannot decrypt group name")
			return ""
		}
		convKey, err = km.GetLatestConversationKey(ctx, conversationID)
		if err != nil || convKey == nil || len(convKey.Key) == 0 {
			zerolog.Ctx(ctx).Debug().
				Str("conversation_id", conversationID).
				Str("key_version", keyVersion).
				Msg("No conversation key available to decrypt group name")
			return ""
		}
	}

	var ciphertext []byte
	if dec, err := base64.StdEncoding.DecodeString(encName); err == nil {
		ciphertext = dec
	} else if dec, err := base64.RawStdEncoding.DecodeString(encName); err == nil {
		ciphertext = dec
	} else {
		zerolog.Ctx(ctx).Warn().
			Err(err).
			Str("conversation_id", conversationID).
			Msg("Failed to base64 decode encrypted group name")
		return ""
	}

	plaintext, err := crypto.SecretboxDecrypt(ciphertext, convKey.Key)
	if err != nil {
		zerolog.Ctx(ctx).Warn().
			Err(err).
			Str("conversation_id", conversationID).
			Msg("Failed to decrypt group name with conversation key")
		return ""
	}
	return string(plaintext)
}

// isProbablyEncryptedGroupName checks if a string looks like an XChat-encrypted group
// name (base64(secretbox(nonce||ciphertext))). This is used to avoid setting Matrix
// room names to ciphertext if decryption fails.
func isProbablyEncryptedGroupName(encName string) bool {
	if encName == "" {
		return false
	}
	// Strip optional key version prefix (keyVersion:ciphertextB64).
	if parts := strings.SplitN(encName, ":", 2); len(parts) == 2 && parts[0] != "" {
		encName = parts[1]
	}

	var decoded []byte
	if dec, err := base64.StdEncoding.DecodeString(encName); err == nil {
		decoded = dec
	} else if dec, err := base64.RawStdEncoding.DecodeString(encName); err == nil {
		decoded = dec
	} else {
		return false
	}

	// crypto.SecretboxDecrypt expects nonce||ciphertext and requires at least
	// 24-byte nonce + 16-byte Poly1305 overhead.
	return len(decoded) >= 40
}

// syncInitialRESTInbox fetches and syncs the first REST inbox page.
func (tc *TwitterClient) syncInitialRESTInbox(ctx context.Context) (*response.TwitterInboxData, int, error) {
	log := zerolog.Ctx(ctx)

	reqQuery := ptr.Ptr(payload.DMRequestQuery{}.Default())
	// Include low quality / untrusted conversations (message requests)
	reqQuery.FilterLowQuality = false
	initialInboxState, err := tc.client.GetInitialInboxState(ctx, reqQuery)
	if err != nil {
		return nil, 0, err
	}

	inbox := initialInboxState.InboxInitialState
	if inbox == nil {
		log.Debug().Msg("No inbox data in initial state response")
		return nil, 0, nil
	}

	// Set the polling cursor for REST API polling
	if inbox.Cursor != "" {
		session := tc.client.GetSession()
		if session.PollingCursor == "" {
			session.PollingCursor = inbox.Cursor
			log.Debug().Str("cursor", inbox.Cursor).Msg("Initialized polling cursor from inbox state")
		}
	}

	// Cache users and update ghost info when needed.
	tc.updateTwitterUserInfo(ctx, inbox)

	// Process message requests and accepted REST conversations not supplied by XChat.
	untrustedCount := 0
	trustedCount := 0
	legacyGroupCount := 0
	trustedDMCount := 0
	limit := tc.connector.Config.ConversationSyncLimit
	for _, conv := range slices.Backward(inbox.SortedConversations()) {
		if ctx.Err() != nil {
			break
		}
		if conv.Trusted {
			trustedCount++
			if isTrustedRESTGroup(conv) {
				legacyGroupCount++
				tc.syncTrustedRESTGroup(ctx, conv, inbox)
			} else if conv.Type == types.ConversationTypeOneToOne && (limit <= 0 || trustedDMCount < limit) {
				if tc.syncRESTConversation(ctx, conv, inbox) {
					trustedDMCount++
				}
			}
			continue
		}
		untrustedCount++
		log.Debug().
			Str("conversation_id", conv.ConversationID).
			Bool("trusted", conv.Trusted).
			Bool("low_quality", conv.LowQuality).
			Str("type", string(conv.Type)).
			Msg("Processing untrusted conversation")
		tc.syncRESTConversation(ctx, conv, inbox)
	}

	log.Info().
		Int("untrusted_conversations", untrustedCount).
		Int("trusted_conversations", trustedCount).
		Int("legacy_group_conversations", legacyGroupCount).
		Int("trusted_dm_conversations", trustedDMCount).
		Int("total_conversations", len(inbox.Conversations)).
		Msg("Finished syncing initial REST conversations")
	return inbox, trustedDMCount, nil
}

func (tc *TwitterClient) resetPollingCursor(ctx context.Context, gen uint64) {
	inbox, _, err := tc.syncInitialRESTInbox(ctx)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to fetch REST inbox state after polling error")
		return
	} else if inbox == nil || inbox.Cursor == "" || ctx.Err() != nil || !tc.isRuntimeGen(gen) {
		return
	}
	tc.client.GetSession().PollingCursor = inbox.Cursor
	tc.pollingCursorResetGen.Store(gen)
	tc.HandleCursorChange(ctx)
	zerolog.Ctx(ctx).Info().Msg("Reset polling cursor from REST inbox state after polling error")
}

func (tc *TwitterClient) syncOlderTrustedRESTChannels(ctx context.Context, initial *response.TwitterInboxData, syncedDMs int) {
	limit := tc.connector.Config.ConversationSyncLimit
	if initial == nil || (limit > 0 && syncedDMs >= limit) {
		return
	}
	log := zerolog.Ctx(ctx)
	seen := make(map[string]struct{}, len(initial.Conversations))
	for _, conv := range initial.Conversations {
		seen[NormalizeConversationID(conv.ConversationID)] = struct{}{}
	}
	olderPages := 0
	minID := initial.InboxTimelines.Trusted.MinEntryID
	status := initial.InboxTimelines.Trusted.Status
	query := payload.DMRequestQuery{}.Default()
	query.FilterLowQuality = false
	for status == types.PaginationStatusHasMore && minID != "" && ctx.Err() == nil && (limit <= 0 || syncedDMs < limit && olderPages < maxOlderTrustedRESTInboxPages) {
		query.MaxID = minID
		older, err := tc.client.GetTrustedInboxTimeline(ctx, &query)
		if err != nil {
			log.Warn().Err(err).Msg("Failed to fetch older trusted REST conversations")
			break
		} else if older.InboxTimeline == nil {
			log.Warn().Msg("Older trusted REST inbox page is missing")
			break
		}
		page := older.InboxTimeline
		olderPages++
		tc.updateTwitterUserInfo(ctx, page)
		for _, conv := range slices.Backward(page.SortedConversations()) {
			if ctx.Err() != nil {
				return
			}
			id := NormalizeConversationID(conv.ConversationID)
			if _, duplicate := seen[id]; duplicate {
				continue
			}
			seen[id] = struct{}{}
			if isTrustedRESTGroup(conv) {
				tc.syncTrustedRESTGroup(ctx, conv, page)
			} else if conv.Trusted && conv.Type == types.ConversationTypeOneToOne && (limit <= 0 || syncedDMs < limit) {
				if tc.syncRESTConversation(ctx, conv, page) {
					syncedDMs++
				}
			}
		}
		if page.Status == types.PaginationStatusHasMore && page.MinEntryID != "" && compareIntStrings(page.MinEntryID, minID) >= 0 {
			log.Warn().Str("min_id", minID).Str("next_min_id", page.MinEntryID).Msg("Older trusted REST inbox cursor did not advance")
			break
		}
		minID = page.MinEntryID
		status = page.Status
	}
	log.Debug().Int("pages", olderPages).Int("trusted_dm_conversations", syncedDMs).Msg("Finished syncing older REST conversations")
}

func isTrustedRESTGroup(conv *types.Conversation) bool {
	if conv == nil || !conv.Trusted || conv.Type != types.ConversationTypeGroupDM {
		return false
	}
	_, isLegacyGroup := xchatGroupPortalAliasKey(networkid.PortalKey{ID: MakePortalID(conv.ConversationID)})
	return isLegacyGroup
}

func (tc *TwitterClient) syncTrustedRESTGroup(ctx context.Context, conv *types.Conversation, inbox *response.TwitterInboxData) {
	defer tc.lockGroupPortal(conv.ConversationID)()

	restPortalKey := tc.MakePortalKey(conv)
	portalKey, portal, err := tc.resolvePollingPortal(ctx, conv.ConversationID)
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to resolve trusted REST group portal")
		return
	} else if portalKey != restPortalKey || portal.MXID != "" {
		return
	}

	latestMessageTS := methods.ParseMsecTimestamp(conv.SortTimestamp)
	if latestMessageTS.IsZero() {
		latestMessageTS = methods.ParseSnowflake(conv.SortEventID)
	}
	result := tc.userLogin.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type: bridgev2.RemoteEventChatResync, PortalKey: portalKey,
			CreatePortal: true, Timestamp: latestMessageTS,
		},
		ChatInfo: tc.conversationToChatInfo(ctx, conv, inbox), LatestMessageTS: latestMessageTS,
		BundledBackfillData: conv,
	})
	if !result.Success {
		zerolog.Ctx(ctx).Warn().Err(result.Error).Msg("Failed to queue trusted REST group resync")
	}
}

// syncRESTConversation syncs a REST-only conversation, including accepted legacy DMs.
func (tc *TwitterClient) syncRESTConversation(ctx context.Context, conv *types.Conversation, inbox *response.TwitterInboxData) bool {
	log := zerolog.Ctx(ctx)
	if tc.client.GetXChatProcessor().ConversationRecoveryPending(NormalizeConversationID(conv.ConversationID)) {
		log.Debug().Str("conversation_id", conv.ConversationID).Msg("Deferring REST sync for pending XChat conversation")
		return false
	}

	_, portal, err := tc.resolvePollingPortal(ctx, conv.ConversationID)
	if err != nil {
		log.Warn().Err(err).
			Str("conversation_id", conv.ConversationID).
			Msg("Failed to get/create portal for REST conversation")
		return false
	}
	if isXChatPortalForLogin(portal, tc.userLogin.ID) {
		log.Debug().Msg("Skipping REST sync for XChat conversation")
		return false
	}

	readUpTo := methods.ParseSnowflake(conv.LastReadEventID)
	queueReceipt := !readUpTo.IsZero() && portal.MXID != ""
	catchUpWithoutBackfill := portal.MXID != "" && !tc.connector.br.Config.Backfill.Enabled
	var latestMessage *database.Message
	if catchUpWithoutBackfill {
		latestMessage, err = tc.connector.br.DB.Message.GetLastNonFakePartAtOrBeforeTime(ctx, portal.PortalKey, time.Now().Add(10*time.Second))
		if err != nil {
			log.Warn().Err(err).Msg("Failed to get REST snapshot message boundary")
			return false
		}
	}

	latestMessageTS := methods.ParseMsecTimestamp(conv.SortTimestamp)
	if latestMessageTS.IsZero() {
		latestMessageTS = methods.ParseSnowflake(conv.SortEventID)
	}
	result := tc.userLogin.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:         bridgev2.RemoteEventChatResync,
			PortalKey:    portal.PortalKey,
			CreatePortal: true,
			Timestamp:    latestMessageTS,
		},
		ChatInfo:            tc.conversationToChatInfo(ctx, conv, inbox),
		LatestMessageTS:     latestMessageTS,
		BundledBackfillData: conv,
	})
	if !result.Success {
		log.Warn().Err(result.Error).Msg("Failed to queue REST conversation resync")
		return false
	}
	if catchUpWithoutBackfill && inbox != nil {
		for _, msg := range inbox.SortedMessages(ctx)[conv.ConversationID] {
			messageID, source := restMessageCanonicalID(msg)
			messageTS, _ := restMessageCanonicalTimestamp(msg, messageID, source)
			if latestMessage != nil && (messageTS.Before(latestMessage.Timestamp) || messageTS.Equal(latestMessage.Timestamp) && compareIntStrings(messageID, ParseMessageID(latestMessage.ID)) <= 0) {
				continue
			}
			tc.HandlePollingEvent(msg, inbox)
		}
	}
	if queueReceipt && !tc.queueRESTReadReceipt(ctx, portal.PortalKey, ParseUserLoginID(tc.userLogin.ID), conv.LastReadEventID, readUpTo, methods.ParseSnowflakeInt(conv.LastReadEventID)) {
		log.Warn().Msg("Failed to queue REST inbox read receipt")
	}

	log.Debug().
		Str("conversation_id", conv.ConversationID).
		Bool("trusted", conv.Trusted).
		Msg("Synced REST conversation")
	return true
}

// conversationToChatInfo converts a REST API conversation to bridgev2 chat info.
func (tc *TwitterClient) conversationToChatInfo(ctx context.Context, conv *types.Conversation, inbox *response.TwitterInboxData) *bridgev2.ChatInfo {
	participantIDs := make([]string, 0, len(conv.Participants))
	for _, participant := range conv.Participants {
		if participant.UserID == "" {
			continue
		}
		participantIDs = append(participantIDs, participant.UserID)
	}

	// Some REST endpoints occasionally return incomplete participant lists for 1:1 DMs.
	// Fall back to parsing the conversation ID to ensure we have both user IDs.
	if len(participantIDs) < 2 && conv.Type != ConversationTypeGroupDM {
		_, parts, ok := parseDMParticipantIDs(conv.ConversationID)
		if ok {
			participantIDs = append(participantIDs, parts...)
		}
	}

	info := &bridgev2.ChatInfo{
		Members:     tc.buildChatMembersFromUserIDs(ctx, conv.ConversationID, participantIDs, inbox),
		CanBackfill: true,
	}
	tc.applyXChatTrustToChatInfo(info, conv.Trusted)

	isGroup := conv.Type == ConversationTypeGroupDM
	if isGroup {
		info.Type = ptr.Ptr(database.RoomTypeDefault)
		if conv.AvatarImageHttps != "" {
			info.Avatar = makeAvatar(tc.client, conv.AvatarImageHttps)
		}
		if conv.Name != "" {
			info.Name = &conv.Name
		}
	} else {
		info.Type = ptr.Ptr(database.RoomTypeDM)
		tc.applySelfDMNameAndAvatar(ctx, conv.ConversationID, info, nil, inbox)
	}

	return info
}

const dmBlockResyncInterval = 10 * time.Minute

func (tc *TwitterClient) resyncDMBlock(ctx context.Context, portal *bridgev2.Portal) {
	if portal.RoomType != database.RoomTypeDM {
		return
	}
	now := time.Now()
	if last, ok := tc.dmBlockResyncLast.Load(portal.PortalKey); ok && now.Sub(last.(time.Time)) < dmBlockResyncInterval {
		return
	}
	tc.dmBlockResyncLast.Store(portal.PortalKey, now)
	go tc.syncDMBlock(context.WithoutCancel(ctx), portal)
}

func (tc *TwitterClient) syncDMBlock(ctx context.Context, portal *bridgev2.Portal) {
	otherUserID := dmOtherUserID(portal.ID, ParseUserLoginID(tc.userLogin.ID))
	if otherUserID == "" {
		return
	}
	// Compare against the state before the request so a concurrent Matrix block isn't reverted.
	wasBlocked := portal.UserBlocked
	resp, err := tc.client.GetUsersByIdsForXChat(ctx, payload.NewGetUsersByIdsForXChatVariables([]string{otherUserID}))
	if err != nil {
		tc.userLogin.Log.Warn().Err(err).Str("portal_id", string(portal.ID)).Msg("Failed to fetch DM block status")
		return
	}
	for _, r := range resp.Data.GetMemberResults.Results {
		if r.ID != otherUserID || r.MemberResults == nil || r.MemberResults.Result == nil || r.MemberResults.Result.ChatPermissions == nil {
			continue
		}
		blocked := r.MemberResults.Result.ChatPermissions.DMBlocking
		if blocked == nil || *blocked == wasBlocked {
			continue
		}
		tc.userLogin.QueueRemoteEvent(&simplevent.ChatInfoChange{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatInfoChange,
				PortalKey: portal.PortalKey,
				Timestamp: time.Now(),
			},
			ChatInfoChange: &bridgev2.ChatInfoChange{
				ChatInfo: &bridgev2.ChatInfo{UserBlocked: blocked},
			},
		})
	}
}

// xchatGroupPowerLevels mirrors X's group permissions: admins change power levels and remove
// members, and everyone edits the group info and adds members unless X restricts that to admins.
// The homeserver defaults (100 for power levels, 50 for name and avatar) would otherwise block
// actions X allows.
func xchatGroupPowerLevels(metadata *response.XChatGroupMetadata, unlockRemoved bool) *bridgev2.PowerLevelOverrides {
	overrides := &bridgev2.PowerLevelOverrides{
		Kick:   ptr.Ptr(xchatAdminPowerLevel),
		Events: map[event.Type]int{event.StatePowerLevels: xchatAdminPowerLevel},
	}
	if unlockRemoved {
		overrides.EventsDefault = ptr.Ptr(xchatMemberPowerLevel)
		overrides.StateDefault = ptr.Ptr(xchatAdminPowerLevel)
		overrides.Ban = ptr.Ptr(xchatAdminPowerLevel)
		overrides.Redact = ptr.Ptr(xchatAdminPowerLevel)
		overrides.Events[event.EventMessage] = xchatMemberPowerLevel
		overrides.Events[event.EventEncrypted] = xchatMemberPowerLevel
		overrides.Events[event.EventReaction] = xchatMemberPowerLevel
		overrides.Events[event.EventRedaction] = xchatMemberPowerLevel
		overrides.Events[event.BeeperDeleteChat] = xchatMemberPowerLevel
		overrides.Events[event.StateBeeperDisappearingTimer] = xchatAdminPowerLevel
	}
	// Without group metadata the response is partial, so keep the current group info and invite levels.
	if metadata == nil {
		if unlockRemoved {
			overrides.Custom = func(content *event.PowerLevelsEventContent) bool {
				if content.Invite() < xchatLockedPowerLevel {
					return false
				}
				content.InvitePtr = ptr.Ptr(xchatMemberPowerLevel)
				return true
			}
			return overrides
		}
		return &bridgev2.PowerLevelOverrides{
			Custom: func(content *event.PowerLevelsEventContent) bool {
				if content.EventsDefault >= xchatLockedPowerLevel {
					return false
				}
				return overrides.Apply("", content)
			},
		}
	}
	editInfoLevel, inviteLevel := xchatMemberPowerLevel, xchatMemberPowerLevel
	if metadata.AdminSettings != nil {
		if metadata.AdminSettings.EditGroupInfo {
			editInfoLevel = xchatAdminPowerLevel
		}
		if metadata.AdminSettings.AddMember {
			inviteLevel = xchatAdminPowerLevel
		}
	}
	overrides.Invite = &inviteLevel
	overrides.Events[event.StateRoomName] = editInfoLevel
	overrides.Events[event.StateRoomAvatar] = editInfoLevel
	overrides.Events[event.StateTopic] = editInfoLevel
	if !unlockRemoved {
		return &bridgev2.PowerLevelOverrides{
			Custom: func(content *event.PowerLevelsEventContent) bool {
				if content.EventsDefault >= xchatLockedPowerLevel {
					return false
				}
				return overrides.Apply("", content)
			},
		}
	}
	return overrides
}

func xchatRemovedGroupPowerLevels() *bridgev2.PowerLevelOverrides {
	return &bridgev2.PowerLevelOverrides{
		EventsDefault: ptr.Ptr(xchatLockedPowerLevel),
		StateDefault:  ptr.Ptr(xchatLockedPowerLevel),
		Invite:        ptr.Ptr(xchatLockedPowerLevel),
		Kick:          ptr.Ptr(xchatLockedPowerLevel),
		Ban:           ptr.Ptr(xchatLockedPowerLevel),
		Redact:        ptr.Ptr(xchatLockedPowerLevel),
		Events: map[event.Type]int{
			event.EventMessage:                 xchatLockedPowerLevel,
			event.EventEncrypted:               xchatLockedPowerLevel,
			event.EventReaction:                xchatLockedPowerLevel,
			event.EventRedaction:               xchatLockedPowerLevel,
			event.StatePowerLevels:             xchatLockedPowerLevel,
			event.StateRoomName:                xchatLockedPowerLevel,
			event.StateRoomAvatar:              xchatLockedPowerLevel,
			event.StateTopic:                   xchatLockedPowerLevel,
			event.StateBeeperDisappearingTimer: xchatLockedPowerLevel,
			event.BeeperDeleteChat:             xchatMemberPowerLevel,
		},
	}
}

func isXChatGroupDetail(detail response.XChatConversationDetail) bool {
	return strings.HasPrefix(detail.ConversationID, "g") || detail.GroupMetadata != nil ||
		len(detail.GroupMembersResults) > 0 || len(detail.GroupAdminsResults) > 0 ||
		len(detail.GroupRemovedUsers) > 0
}

func xchatGroupMembersAreFull(detail response.XChatConversationDetail) bool {
	if len(detail.GroupMembersResults) == 0 {
		return false
	}
	for _, memberResult := range detail.GroupMembersResults {
		if memberID, _ := xchatUserFromResult(memberResult); memberID == "" {
			return false
		}
	}
	return true
}

func xchatUserResultsContain(results []response.XChatUserResult, userID string) bool {
	for _, r := range results {
		if id, _ := xchatUserFromResult(r); id == userID {
			return true
		}
	}
	return false
}

func isXChatGroupRemovedForSelf(detail response.XChatConversationDetail, selfUserID string, membersAreFull bool) bool {
	if selfUserID == "" {
		return false
	}
	if xchatUserResultsContain(detail.GroupMembersResults, selfUserID) {
		return false
	}
	if xchatUserResultsContain(detail.GroupRemovedUsers, selfUserID) {
		return true
	}
	return membersAreFull
}

func setXChatRemovedFromGroup(removed bool) bridgev2.ExtraUpdater[*bridgev2.Portal] {
	return func(_ context.Context, portal *bridgev2.Portal) bool {
		meta, ok := portal.Metadata.(*PortalMetadata)
		if !ok || meta == nil || meta.XChatRemovedFromGroup == removed {
			return false
		}
		meta.XChatRemovedFromGroup = removed
		return true
	}
}

func (tc *TwitterClient) isSharedGroupPortal(ctx context.Context, conversationID string) bool {
	if tc.connector == nil || tc.connector.br == nil || tc.userLogin == nil || tc.connector.br.Config.SplitPortals {
		return false
	}
	logins, err := tc.connector.br.GetUserLoginsInPortal(ctx, tc.MakePortalKeyFromID(conversationID))
	if err != nil {
		return false
	}
	return slices.ContainsFunc(logins, func(login *bridgev2.UserLogin) bool {
		return login != nil && login.ID != tc.userLogin.ID
	})
}

func (tc *TwitterClient) isDeletedRemovedGroup(conversationID string) bool {
	if tc.userLogin == nil || conversationID == "" {
		return false
	}
	meta, ok := tc.userLogin.Metadata.(*UserLoginMetadata)
	if !ok || meta == nil {
		return false
	}
	tc.saveLock.Lock()
	defer tc.saveLock.Unlock()
	return meta.DeletedRemovedGroups.Has(conversationID)
}

func (tc *TwitterClient) markDeletedRemovedGroup(ctx context.Context, conversationID string) error {
	if tc.userLogin == nil || conversationID == "" {
		return nil
	}
	tc.saveLock.Lock()
	defer tc.saveLock.Unlock()
	meta, ok := tc.userLogin.Metadata.(*UserLoginMetadata)
	if !ok || meta == nil || meta.DeletedRemovedGroups.Has(conversationID) {
		return nil
	}
	if meta.DeletedRemovedGroups == nil {
		meta.DeletedRemovedGroups = make(exmaps.Set[string])
	}
	meta.DeletedRemovedGroups.Add(conversationID)
	if err := tc.userLogin.Save(ctx); err != nil {
		meta.DeletedRemovedGroups.Remove(conversationID)
		return err
	}
	return nil
}

func (tc *TwitterClient) clearDeletedRemovedGroup(ctx context.Context, conversationID string) {
	if tc.userLogin == nil || conversationID == "" {
		return
	}
	tc.saveLock.Lock()
	defer tc.saveLock.Unlock()
	meta, ok := tc.userLogin.Metadata.(*UserLoginMetadata)
	if !ok || meta == nil || !meta.DeletedRemovedGroups.Has(conversationID) {
		return
	}
	meta.DeletedRemovedGroups.Remove(conversationID)
	if err := tc.userLogin.Save(ctx); err != nil {
		meta.DeletedRemovedGroups.Add(conversationID)
		zerolog.Ctx(ctx).Warn().Err(err).Str("conversation_id", conversationID).Msg("Failed to clear deleted removed group tombstone")
	}
}

func (tc *TwitterClient) shouldSkipDeletedRemovedGroupItem(item *response.XChatInboxItem) bool {
	if item == nil {
		return false
	}
	detail := item.ConversationDetail
	if !tc.isDeletedRemovedGroup(detail.ConversationID) {
		return false
	}
	isGroup := isXChatGroupDetail(detail)
	membersAreFull := xchatGroupMembersAreFull(detail)
	removedFromGroup := isGroup && isXChatGroupRemovedForSelf(detail, tc.currentUserID(), membersAreFull)
	return !(isGroup && membersAreFull && !removedFromGroup)
}
