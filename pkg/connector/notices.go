package connector

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exfmt"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/simplevent"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

func convertXChatNotice(portal *bridgev2.Portal, notice *types.MessageNotice, fromMe bool) *bridgev2.ConvertedMessage {
	content := &event.MessageEventContent{
		MsgType: event.MsgNotice,
		Body:    xchatNoticeText(portal, notice, fromMe),
	}
	switch notice.Type {
	case types.MessageNoticeCallStarted, types.MessageNoticeCallEnded, types.MessageNoticeCallMissed:
		callType := event.BeeperActionMessageCallTypeVideo
		if notice.AudioOnly {
			callType = event.BeeperActionMessageCallTypeVoice
		}
		content.BeeperActionMessage = &event.BeeperActionMessage{
			Type:     event.BeeperActionMessageCall,
			CallType: callType,
		}
	}
	return &bridgev2.ConvertedMessage{
		Parts: []*bridgev2.ConvertedMessagePart{{
			Type:    event.EventMessage,
			Content: content,
			DBMetadata: &MessageMetadata{Notice: &XChatNoticeMetadata{
				Type:       notice.Type,
				SenderID:   notice.SenderID,
				KeyVersion: notice.KeyVersion,
				CallCard:   notice.CallCard,
			}},
		}},
	}
}

func xchatNoticeText(portal *bridgev2.Portal, notice *types.MessageNotice, fromMe bool) string {
	callKind := "Video call"
	if portal != nil && portal.RoomType != database.RoomTypeDM {
		callKind = "Group call"
	} else if notice.AudioOnly {
		callKind = "Audio call"
	}
	switch notice.Type {
	case types.MessageNoticeCallStarted:
		return callKind + " started"
	case types.MessageNoticeCallEnded:
		if notice.DurationSeconds > 0 {
			return fmt.Sprintf("%s ended (%s)", callKind, exfmt.Duration(time.Duration(notice.DurationSeconds)*time.Second))
		}
		return callKind + " ended"
	case types.MessageNoticeCallMissed:
		if fromMe {
			return callKind + " ended"
		}
		return callKind + " missed"
	case types.MessageNoticeUndecryptable:
		return "Unable to decrypt messages in this chat that were encrypted for another X Chat key."
	default:
		return "Unsupported X Chat event"
	}
}

func checkUndecryptableNotice(portal *bridgev2.Portal, keyVersion string) error {
	meta, ok := portal.Metadata.(*PortalMetadata)
	if ok && keyVersion != "" && slices.Contains(meta.UndecryptableKeyVersions, keyVersion) {
		return fmt.Errorf("%w: undecryptable notice already sent for key version %s", bridgev2.ErrIgnoringRemoteEvent, keyVersion)
	}
	return nil
}

// undecryptableNoticeEvent records the key version on the portal only once the notice was actually bridged.
type undecryptableNoticeEvent struct {
	*simplevent.Message[*types.MessageData]
	keyVersion string
}

var _ bridgev2.RemotePostHandler = (*undecryptableNoticeEvent)(nil)

func (evt *undecryptableNoticeEvent) PostHandle(ctx context.Context, portal *bridgev2.Portal) {
	meta, ok := portal.Metadata.(*PortalMetadata)
	if !ok || evt.keyVersion == "" || slices.Contains(meta.UndecryptableKeyVersions, evt.keyVersion) {
		return
	}
	part, err := portal.Bridge.DB.Message.GetFirstPartByID(ctx, portal.Receiver, evt.ID)
	if err != nil || !isUndecryptableNotice([]*database.Message{part}) {
		return
	}
	meta.UndecryptableKeyVersions = append(meta.UndecryptableKeyVersions, evt.keyVersion)
	if err = portal.Save(ctx); err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save undecryptable notice key version")
	}
}

// XChat's service account sends some av_call_* entries; post those as the bridge bot so no stray ghost joins.
const xchatServiceAccountUserID = "1928879631526141952"

func (tc *TwitterClient) makeMessageEventSender(data *types.MessageData) bridgev2.EventSender {
	if data != nil && data.Notice != nil && (data.SenderID == "" || data.SenderID == xchatServiceAccountUserID) {
		return bridgev2.EventSender{}
	}
	return tc.MakeEventSender(data.SenderID)
}

func dedupeUndecryptableNotices(ctx context.Context, portal *bridgev2.Portal, resp *bridgev2.FetchMessagesResponse) {
	if resp == nil || portal == nil {
		return
	}
	meta, ok := portal.Metadata.(*PortalMetadata)
	if !ok || meta == nil {
		return
	}
	var keyVersions []string
	resp.Messages = slices.DeleteFunc(resp.Messages, func(msg *bridgev2.BackfillMessage) bool {
		keyVersion := undecryptableNoticeKeyVersion(msg)
		if keyVersion == "" {
			return false
		} else if slices.Contains(meta.UndecryptableKeyVersions, keyVersion) || slices.Contains(keyVersions, keyVersion) {
			return true
		}
		keyVersions = append(keyVersions, keyVersion)
		return false
	})
	if len(keyVersions) == 0 {
		return
	}
	prevCallback := resp.CompleteCallback
	resp.CompleteCallback = func() {
		if prevCallback != nil {
			prevCallback()
		}
		changed := false
		for _, msg := range resp.Messages {
			keyVersion := undecryptableNoticeKeyVersion(msg)
			if keyVersion != "" && !slices.Contains(meta.UndecryptableKeyVersions, keyVersion) {
				meta.UndecryptableKeyVersions = append(meta.UndecryptableKeyVersions, keyVersion)
				changed = true
			}
		}
		if !changed {
			return
		} else if err := portal.Save(ctx); err != nil {
			zerolog.Ctx(ctx).Err(err).Msg("Failed to save undecryptable notice key versions")
		}
	}
}

func undecryptableNoticeKeyVersion(msg *bridgev2.BackfillMessage) string {
	if msg.ConvertedMessage == nil || len(msg.Parts) == 0 || msg.Parts[0] == nil {
		return ""
	}
	meta, ok := msg.Parts[0].DBMetadata.(*MessageMetadata)
	if !ok || meta == nil || meta.Notice == nil || meta.Notice.Type != types.MessageNoticeUndecryptable {
		return ""
	}
	return meta.Notice.KeyVersion
}

func isUndecryptableNotice(existing []*database.Message) bool {
	if len(existing) == 0 || existing[0] == nil {
		return false
	}
	meta, ok := existing[0].Metadata.(*MessageMetadata)
	return ok && meta != nil && meta.Notice != nil && meta.Notice.Type == types.MessageNoticeUndecryptable
}

func (tc *TwitterClient) convertNowDecryptableMessage(ctx context.Context, portal *bridgev2.Portal, intent bridgev2.MatrixAPI, existing []*database.Message, data *types.MessageData) (*bridgev2.ConvertedEdit, error) {
	converted := tc.convertToMatrix(ctx, portal, intent, data)
	if converted == nil || len(converted.Parts) == 0 {
		return nil, fmt.Errorf("%w: decrypted message has no parts", bridgev2.ErrIgnoringRemoteEvent)
	}
	edit := &bridgev2.ConvertedEdit{}
	for i, part := range converted.Parts {
		if i >= len(existing) {
			edit.AddedParts = &bridgev2.ConvertedMessage{Parts: converted.Parts[i:]}
			break
		}
		editPart := part.ToEditPart(existing[i])
		if meta, ok := editPart.Part.Metadata.(*MessageMetadata); ok && meta != nil {
			meta.Notice = nil
			meta.ReplacedNotice = true
		}
		edit.ModifiedParts = append(edit.ModifiedParts, editPart)
	}
	if len(existing) > len(converted.Parts) {
		edit.DeletedParts = existing[len(converted.Parts):]
	}
	return edit, nil
}
