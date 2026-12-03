package connector

import (
	"context"
	"slices"
	"time"

	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/methods"
)

func xchatDisappearSetting(ttl time.Duration) database.DisappearingSetting {
	if ttl <= 0 {
		return database.DisappearingSetting{}
	}
	return database.DisappearingSetting{Type: event.DisappearingTypeAfterRead, Timer: ttl}
}

func isSupportedXChatDisappearTimer(ttl time.Duration) bool {
	for _, allowed := range disappearingCaps.Timers {
		if allowed.Duration == ttl {
			return true
		}
	}
	return false
}

func xchatItemMaxSequenceID(item *response.XChatInboxItem) string {
	if item == nil {
		return ""
	}
	var maxSeqID string
	for _, raw := range slices.Concat(item.LatestMessageEvents, item.EncodedMessageEvents, []string{item.LatestNotifiableMessageCreateEvent}) {
		if raw == "" {
			continue
		}
		evt, err := twittermeow.DecodeMessageEvent(raw)
		if err != nil {
			continue
		}
		if seqID := ptr.Val(evt.SequenceId); seqID != "" && compareIntStrings(seqID, maxSeqID) > 0 {
			maxSeqID = seqID
		}
	}
	return maxSeqID
}

// applyXChatSnapshotDisappearTimer updates the portal timer from an inbox snapshot
// only when the portal has no newer live timer sequence applied.
func applyXChatSnapshotDisappearTimer(info *bridgev2.ChatInfo, setting database.DisappearingSetting, snapshotSeqID string) {
	info.ExtraUpdates = bridgev2.MergeExtraUpdaters(info.ExtraUpdates, func(ctx context.Context, portal *bridgev2.Portal) bool {
		meta, ok := portal.Metadata.(*PortalMetadata)
		if !ok || meta == nil {
			return false
		}
		if meta.DisappearTimerSequenceID != "" && (snapshotSeqID == "" || compareIntStrings(snapshotSeqID, meta.DisappearTimerSequenceID) <= 0) {
			return false
		}
		changed := portal.UpdateDisappearingSetting(ctx, setting, bridgev2.UpdateDisappearingSettingOpts{
			ExcludeFromTimeline: true,
			Save:                false,
		})
		return markXChatDisappearTimerApplied(portal, snapshotSeqID) || changed
	})
}

// markXChatDisappearTimerApplied records the sequence ID of a timer change or message whose timer was applied,
// so older changes replayed from snapshots, catch-up pages or reconnects are ignored.
func markXChatDisappearTimerApplied(portal *bridgev2.Portal, sequenceID string) bool {
	meta, ok := portal.Metadata.(*PortalMetadata)
	if !ok || meta == nil || sequenceID == "" || compareIntStrings(sequenceID, meta.DisappearTimerSequenceID) <= 0 {
		return false
	}
	meta.DisappearTimerSequenceID = sequenceID
	return true
}

func isNewerXChatDisappearTimer(portal *bridgev2.Portal, sequenceID string) bool {
	meta, ok := portal.Metadata.(*PortalMetadata)
	return ok && meta != nil && sequenceID != "" && compareIntStrings(sequenceID, meta.DisappearTimerSequenceID) > 0
}

type xchatDisappearTimerChange struct {
	simplevent.EventMeta
	SequenceID string
	TTL        time.Duration
}

var _ bridgev2.RemoteChatInfoChange = (*xchatDisappearTimerChange)(nil)

func (tc *TwitterClient) makeXChatDisappearTimerChange(evt *types.XChatConversationTTLChange) *xchatDisappearTimerChange {
	return &xchatDisappearTimerChange{
		EventMeta: simplevent.EventMeta{
			Type:        bridgev2.RemoteEventChatInfoChange,
			Sender:      tc.MakeEventSender(evt.SenderID),
			PortalKey:   tc.MakePortalKeyFromID(evt.ConversationID),
			StreamOrder: methods.ParseSnowflakeInt(evt.ID),
			Timestamp:   evt.Timestamp,
		},
		SequenceID: evt.ID,
		TTL:        evt.TTL,
	}
}

func (evt *xchatDisappearTimerChange) GetChatInfoChange(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfoChange, error) {
	if !isNewerXChatDisappearTimer(portal, evt.SequenceID) {
		return nil, nil
	}
	setting := xchatDisappearSetting(evt.TTL)
	return &bridgev2.ChatInfoChange{
		ChatInfo: &bridgev2.ChatInfo{
			Disappear: &setting,
			ExtraUpdates: func(ctx context.Context, portal *bridgev2.Portal) bool {
				return markXChatDisappearTimerApplied(portal, evt.SequenceID)
			},
		},
	}, nil
}
