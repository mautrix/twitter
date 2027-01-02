package connector

import (
	"context"
	"slices"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/methods"
)

func (tc *TwitterClient) portalHasRoom(ctx context.Context, conversationID string) bool {
	portal, err := tc.connector.br.GetExistingPortalByKey(ctx, tc.MakePortalKeyFromID(conversationID))
	return err == nil && portal != nil && portal.MXID != ""
}

func (tc *TwitterClient) loginMetadata() *UserLoginMetadata {
	if tc.userLogin == nil {
		return nil
	}
	meta, _ := tc.userLogin.Metadata.(*UserLoginMetadata)
	return meta
}

// queueUserLocalPortalInfo applies per-user chat state from X to portals that already have rooms.
// bridgev2 only applies it to existing rooms when mute_only_on_create/tag_only_on_create are off.
func (tc *TwitterClient) queueUserLocalPortalInfo(ctx context.Context, conversationIDs []string, ts time.Time, info func(conversationID string) *bridgev2.UserLocalPortalInfo) bool {
	success := true
	for _, conversationID := range conversationIDs {
		if !tc.portalHasRoom(ctx, conversationID) {
			continue
		}
		success = tc.userLogin.QueueRemoteEvent(&simplevent.ChatInfoChange{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatInfoChange,
				PortalKey: tc.MakePortalKeyFromID(conversationID),
				Timestamp: ts,
			},
			ChatInfoChange: &bridgev2.ChatInfoChange{
				ChatInfo: &bridgev2.ChatInfo{UserLocal: info(conversationID)},
			},
		}).Success && success
	}
	return success
}

func normalizeRemoteMutedUntil(t time.Time) time.Time {
	if t.IsZero() || !t.After(time.Now()) {
		return bridgev2.Unmuted
	}
	return time.UnixMilli(t.UnixMilli())
}

func isMutedForever(t time.Time) bool {
	return !t.IsZero() && t.UnixMilli() == event.MutedForever.UnixMilli()
}

func restConversationMutedUntil(conv *types.Conversation, disabled bool) time.Time {
	if !disabled {
		return bridgev2.Unmuted
	}
	if conv != nil && conv.MuteExpirationTime != "" {
		if exp := methods.ParseMsecTimestamp(conv.MuteExpirationTime); !exp.IsZero() {
			if exp.After(time.Now()) {
				return exp
			}
			return bridgev2.Unmuted
		}
	}
	return event.MutedForever
}

func (tc *TwitterClient) queueConversationMuteChange(ctx context.Context, portalKey networkid.PortalKey, mutedUntil time.Time, ts time.Time) bool {
	info := &bridgev2.ChatInfo{UserLocal: &bridgev2.UserLocalPortalInfo{MutedUntil: &mutedUntil}}
	return tc.userLogin.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatResync,
			PortalKey: portalKey,
			Timestamp: ts,
		},
		GetChatInfoFunc: func(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
			tc.expectMuteEchoUntil(ctx, portal, mutedUntil)
			return info, nil
		},
	}).Success
}

func (tc *TwitterClient) handleXChatMuteChange(ctx context.Context, evt *types.XChatConversationMuteChange) bool {
	mutedUntil := bridgev2.Unmuted
	if evt.Muted {
		mutedUntil = event.MutedForever
	}
	success := true
	for _, conversationID := range evt.ConversationIDs {
		if !tc.portalHasRoom(ctx, conversationID) {
			continue
		}
		success = tc.queueConversationMuteChange(ctx, tc.MakePortalKeyFromID(conversationID), mutedUntil, evt.Timestamp) && success
	}
	return success
}

func (tc *TwitterClient) expectMuteEcho(ctx context.Context, portal *bridgev2.Portal, muted bool) {
	mutedUntil := bridgev2.Unmuted
	if muted {
		mutedUntil = event.MutedForever
	}
	tc.expectMuteEchoUntil(ctx, portal, mutedUntil)
}

func (tc *TwitterClient) expectMuteEchoForChatInfo(ctx context.Context, portal *bridgev2.Portal, info *bridgev2.ChatInfo) bool {
	if info == nil || info.UserLocal == nil || info.UserLocal.MutedUntil == nil {
		return false
	}
	return tc.expectMuteEchoUntil(ctx, portal, *info.UserLocal.MutedUntil)
}

func (tc *TwitterClient) expectMuteEchoUntil(ctx context.Context, portal *bridgev2.Portal, mutedUntil time.Time) bool {
	if !portal.Bridge.Config.BridgeMute {
		return false
	}
	norm := normalizeRemoteMutedUntil(mutedUntil)
	if portal.MXID == "" {
		if !norm.After(time.Now()) {
			return false
		}
	} else if portal.Bridge.Config.MuteOnlyOnCreate {
		return false
	} else if prev, known := tc.remoteMuteUntil(ctx, portal); !known || normalizeRemoteMutedUntil(prev).Equal(norm) {
		return false
	}
	if tc.userLogin.User.DoublePuppet(ctx) == nil {
		return false
	}
	echoMuted := isMutedForever(norm)
	tc.userLocalLock.Lock()
	defer tc.userLocalLock.Unlock()
	if tc.pendingMuteEchoes == nil {
		tc.pendingMuteEchoes = make(map[networkid.PortalID][]bool)
	}
	tc.pendingMuteEchoes[portal.ID] = append(tc.pendingMuteEchoes[portal.ID], echoMuted)
	return true
}

func (tc *TwitterClient) remoteMuteUntil(ctx context.Context, portal *bridgev2.Portal) (time.Time, bool) {
	up, err := portal.Bridge.DB.UserPortal.Get(ctx, tc.userLogin.UserLogin, portal.PortalKey)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to get user portal mute state")
		return time.Time{}, false
	} else if up == nil || up.MutedUntil.IsZero() {
		return time.Time{}, false
	}
	return up.MutedUntil, true
}

func (tc *TwitterClient) setRemoteMuteState(ctx context.Context, portal *bridgev2.Portal, muted bool) error {
	update := database.UserPortalFor(tc.userLogin.UserLogin, portal.PortalKey)
	update.MutedUntil = bridgev2.Unmuted
	if muted {
		update.MutedUntil = event.MutedForever
	}
	return portal.Bridge.DB.UserPortal.Put(ctx, update)
}

func (tc *TwitterClient) clearPendingMuteEchoes(portalID networkid.PortalID) {
	tc.userLocalLock.Lock()
	defer tc.userLocalLock.Unlock()
	delete(tc.pendingMuteEchoes, portalID)
}

func (tc *TwitterClient) consumeMuteEcho(portalID networkid.PortalID, muted bool) bool {
	tc.userLocalLock.Lock()
	defer tc.userLocalLock.Unlock()
	pending := tc.pendingMuteEchoes[portalID]
	idx := slices.Index(pending, muted)
	if idx < 0 {
		return false
	} else if idx == len(pending)-1 {
		delete(tc.pendingMuteEchoes, portalID)
	} else {
		tc.pendingMuteEchoes[portalID] = pending[idx+1:]
	}
	return true
}

func staticUserLocalInfo(info *bridgev2.UserLocalPortalInfo) func(string) *bridgev2.UserLocalPortalInfo {
	return func(string) *bridgev2.UserLocalPortalInfo { return info }
}

func (tc *TwitterClient) isConversationPinned(conversationID string) bool {
	meta := tc.loginMetadata()
	if meta == nil {
		return false
	}
	tc.userLocalLock.Lock()
	defer tc.userLocalLock.Unlock()
	return slices.Contains(meta.PinnedConversationIDs, NormalizeConversationID(conversationID))
}

func (tc *TwitterClient) setConversationPinnedLocal(ctx context.Context, conversationID string, pinned bool) {
	meta := tc.loginMetadata()
	if meta == nil {
		return
	}
	normalized := NormalizeConversationID(conversationID)
	tc.userLocalLock.Lock()
	defer tc.userLocalLock.Unlock()
	idx := slices.Index(meta.PinnedConversationIDs, normalized)
	if pinned == (idx >= 0) {
		return
	}
	err := tc.saveUserLogin(ctx, func(meta *UserLoginMetadata) {
		if pinned {
			meta.PinnedConversationIDs = append(meta.PinnedConversationIDs, normalized)
		} else {
			meta.PinnedConversationIDs = slices.Delete(meta.PinnedConversationIDs, idx, idx+1)
		}
	})
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save local pinned conversation state")
	}
}

// applyPinAtCreation tags a new room from the pinned list. ExtraUpdates runs in the portal event loop right
// before bridgev2 applies UserLocal to a new room, so the list read here includes snapshots handled while
// the room was being created.
func (tc *TwitterClient) applyPinAtCreation(ctx context.Context, conversationID string, info *bridgev2.ChatInfo) {
	if tc.loginMetadata() == nil || tc.portalHasRoom(ctx, conversationID) {
		return
	}
	if info.UserLocal == nil {
		info.UserLocal = &bridgev2.UserLocalPortalInfo{}
	}
	userLocal := info.UserLocal
	info.ExtraUpdates = bridgev2.MergeExtraUpdaters(info.ExtraUpdates, func(_ context.Context, portal *bridgev2.Portal) bool {
		if portal.MXID == "" && tc.connector.Config.PinnedTag != "" && tc.isConversationPinned(conversationID) {
			userLocal.Tag = ptr.Ptr(tc.connector.Config.PinnedTag)
		}
		return false
	})
}

// handleXChatPinnedConversations diffs a full pinned list from the user metadata against the last applied one.
func (tc *TwitterClient) handleXChatPinnedConversations(ctx context.Context, evt *types.XChatPinnedConversations) bool {
	meta := tc.loginMetadata()
	if meta == nil {
		return true
	}
	tc.userLocalLock.Lock()
	if evt.SequenceID == "" || compareIntStrings(evt.SequenceID, meta.PinnedConversationsSequenceID) <= 0 {
		tc.userLocalLock.Unlock()
		return true
	}
	previous := slices.Clone(meta.PinnedConversationIDs)
	tc.userLocalLock.Unlock()
	pinned := make([]string, 0, len(evt.ConversationIDs))
	for _, conversationID := range evt.ConversationIDs {
		pinned = append(pinned, NormalizeConversationID(conversationID))
	}
	var added, removed []string
	for _, conversationID := range pinned {
		if !slices.Contains(previous, conversationID) {
			added = append(added, conversationID)
		}
	}
	for _, conversationID := range previous {
		if !slices.Contains(pinned, conversationID) {
			removed = append(removed, conversationID)
		}
	}
	addOK, removeOK := true, true
	if pinnedTag := tc.connector.Config.PinnedTag; pinnedTag != "" {
		addOK = tc.queueUserLocalPortalInfo(ctx, added, evt.Timestamp, staticUserLocalInfo(&bridgev2.UserLocalPortalInfo{Tag: ptr.Ptr(pinnedTag)}))
		unpinTargets := removed
		if archiveTag := tc.effectiveArchiveTag(); archiveTag != "" && len(removed) > 0 {
			unpinTargets = make([]string, 0, len(removed))
			for _, conversationID := range removed {
				up, err := tc.userLogin.Bridge.DB.UserPortal.Get(ctx, tc.userLogin.UserLogin, tc.MakePortalKeyFromID(conversationID))
				if err == nil && up != nil && ptr.Val(up.Tag) == archiveTag {
					continue
				}
				unpinTargets = append(unpinTargets, conversationID)
			}
		}
		removeOK = tc.queueUserLocalPortalInfo(ctx, unpinTargets, evt.Timestamp, staticUserLocalInfo(&bridgev2.UserLocalPortalInfo{Tag: ptr.Ptr(event.RoomTag(""))}))
	}
	if !addOK || !removeOK {
		return false
	}
	tc.userLocalLock.Lock()
	defer tc.userLocalLock.Unlock()
	if compareIntStrings(evt.SequenceID, meta.PinnedConversationsSequenceID) > 0 {
		err := tc.saveUserLogin(ctx, func(meta *UserLoginMetadata) {
			meta.PinnedConversationIDs = pinned
			meta.PinnedConversationsSequenceID = evt.SequenceID
		})
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to save pinned conversations")
		}
	}
	return true
}

func (tc *TwitterClient) effectiveArchiveTag() event.RoomTag {
	archiveTag := tc.connector.Config.ArchiveTag
	if archiveTag == "" || archiveTag == tc.connector.Config.PinnedTag {
		return ""
	}
	return archiveTag
}

func (tc *TwitterClient) handleXChatArchiveChange(ctx context.Context, evt *types.XChatConversationArchiveChange) bool {
	archiveTag := tc.effectiveArchiveTag()
	if archiveTag == "" {
		return true
	}
	var tag event.RoomTag
	if evt.Archived {
		tag = archiveTag
	}
	conversationIDs := make([]string, 0, len(evt.ConversationIDs))
	for _, conversationID := range evt.ConversationIDs {
		if conversationID == "" || tc.isConversationPinned(conversationID) {
			continue
		}
		conversationIDs = append(conversationIDs, NormalizeConversationID(conversationID))
	}
	if len(conversationIDs) == 0 {
		return true
	}
	return tc.queueUserLocalPortalInfo(ctx, conversationIDs, evt.Timestamp, staticUserLocalInfo(&bridgev2.UserLocalPortalInfo{Tag: &tag}))
}

func (tc *TwitterClient) xchatItemArchived(item *response.XChatInboxItem) bool {
	if item.ConversationDetail.IsArchived != nil {
		return *item.ConversationDetail.IsArchived
	}
	var archived bool
	var latestSequenceID string
	for _, raw := range slices.Concat(item.LatestMessageEvents, item.EncodedMessageEvents) {
		evt, err := twittermeow.DecodeMessageEvent(raw)
		if err != nil || evt.Detail == nil || evt.Detail.ConversationMetadataChangeEvent == nil {
			continue
		}
		change := evt.Detail.ConversationMetadataChangeEvent.ConversationMetadataChange
		if change == nil || (change.ArchiveConversation == nil && change.UnarchiveConversation == nil) ||
			ptr.Val(evt.SenderId) != tc.client.GetCurrentUserID() || compareIntStrings(ptr.Val(evt.SequenceId), latestSequenceID) <= 0 {
			continue
		}
		latestSequenceID = ptr.Val(evt.SequenceId)
		archived = change.ArchiveConversation != nil
	}
	return archived
}
