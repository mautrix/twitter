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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/tidwall/gjson"
	"go.mau.fi/util/exgjson"
	"go.mau.fi/util/exstrings"
	"go.mau.fi/util/ffmpeg"
	"go.mau.fi/util/ptr"
	"go.mau.fi/util/variationselector"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/crypto"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

var (
	_ bridgev2.ReactionHandlingNetworkAPI        = (*TwitterClient)(nil)
	_ bridgev2.ReadReceiptHandlingNetworkAPI     = (*TwitterClient)(nil)
	_ bridgev2.MarkedUnreadHandlingNetworkAPI    = (*TwitterClient)(nil)
	_ bridgev2.EditHandlingNetworkAPI            = (*TwitterClient)(nil)
	_ bridgev2.TypingHandlingNetworkAPI          = (*TwitterClient)(nil)
	_ bridgev2.ChatViewingNetworkAPI             = (*TwitterClient)(nil)
	_ bridgev2.DeleteChatHandlingNetworkAPI      = (*TwitterClient)(nil)
	_ bridgev2.RedactionHandlingNetworkAPI       = (*TwitterClient)(nil)
	_ bridgev2.MembershipHandlingNetworkAPI      = (*TwitterClient)(nil)
	_ bridgev2.PowerLevelHandlingNetworkAPI      = (*TwitterClient)(nil)
	_ bridgev2.MessageRequestAcceptingNetworkAPI = (*TwitterClient)(nil)
	_ bridgev2.RoomAvatarHandlingNetworkAPI      = (*TwitterClient)(nil)
	_ bridgev2.RoomNameHandlingNetworkAPI        = (*TwitterClient)(nil)
	_ bridgev2.TagHandlingNetworkAPI             = (*TwitterClient)(nil)
	_ bridgev2.MuteHandlingNetworkAPI            = (*TwitterClient)(nil)
	_ bridgev2.UserBlockingNetworkAPI            = (*TwitterClient)(nil)
	_ bridgev2.DisappearTimerChangingNetworkAPI  = (*TwitterClient)(nil)
)

var _ bridgev2.TransactionIDGeneratingNetwork = (*TwitterConnector)(nil)

type messageSendMode int

const (
	messageSendREST messageSendMode = iota
	messageSendXChatPlaintext
	messageSendXChatEncrypted
)

func selectMessageSendMode(meta *PortalMetadata) messageSendMode {
	if meta.CanUseXChat() {
		return messageSendXChatEncrypted
	} else if meta.IsXChatConversation() {
		return messageSendXChatPlaintext
	}
	return messageSendREST
}

const dmKeyCreateRetryInterval = 10 * time.Minute

func (tc *TwitterClient) createDMKey(ctx context.Context, portal *bridgev2.Portal) bool {
	if last, ok := tc.dmKeyCreateFailed.Load(portal.PortalKey); ok && time.Since(last.(time.Time)) < dmKeyCreateRetryInterval {
		return false
	}
	err := tc.client.CreateXChatDMKey(ctx, ParsePortalID(portal.ID))
	if err == nil {
		return true
	}
	tc.dmKeyCreateFailed.Store(portal.PortalKey, time.Now())
	if errors.Is(err, twittermeow.ErrCantDMOnXChat) {
		zerolog.Ctx(ctx).Debug().Msg("Other user can't be messaged on X Chat, sending without a conversation key")
	} else {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to create X Chat conversation key, sending without one")
	}
	return false
}

func (tc *TwitterClient) HandleMatrixTyping(ctx context.Context, msg *bridgev2.MatrixTyping) error {
	if !msg.IsTyping || msg.Type != bridgev2.TypingTypeText || msg.Portal.MessageRequest {
		return nil
	}

	conversationID := ParsePortalID(msg.Portal.ID)

	if msg.Portal.Metadata.(*PortalMetadata).IsXChatConversation() {
		return tc.client.SendXChatTypingNotification(ctx, conversationID)
	}
	return tc.client.SendTypingNotification(ctx, ConvertConversationIDToRESTAPI(conversationID))
}

func (tc *TwitterConnector) GenerateTransactionID(userID id.UserID, roomID id.RoomID, eventType event.Type) networkid.RawTransactionID {
	return networkid.RawTransactionID(uuid.NewString())
}

func (tc *TwitterClient) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (message *bridgev2.MatrixMessageResponse, err error) {
	tc.resyncDMBlock(ctx, msg.Portal)
	conversationID := ParsePortalID(msg.Portal.ID)
	content := msg.Content
	sendMode := selectMessageSendMode(msg.Portal.Metadata.(*PortalMetadata))
	if sendMode != messageSendXChatEncrypted && msg.Portal.RoomType == database.RoomTypeDM && tc.createDMKey(ctx, msg.Portal) {
		sendMode = messageSendXChatEncrypted
	}

	text := content.Body
	if content.Format == event.FormatHTML {
		text = tc.matrixParser.Parse(content.FormattedBody, format.NewContext(ctx))
	}
	if content.MsgType == event.MsgEmote {
		text = "/me " + text
	}

	messageID := string(msg.InputTransactionID)
	if messageID != "" {
		if _, err := uuid.Parse(messageID); err != nil {
			messageID = ""
		}
	}
	if messageID == "" {
		messageID = uuid.NewString()
	}

	opts := twittermeow.SendEncryptedMessageOpts{
		ConversationID: conversationID,
		MessageID:      messageID,
		Text:           text,
		TTL:            msg.Portal.Disappear.Timer,
	}

	if msg.ReplyTo != nil {
		replySeqID := ParseMessageID(msg.ReplyTo.ID)
		replyMsgID := replySeqID

		// Get XChatClientMsgID from metadata (still stored for transaction ID matching)
		var metaCopy MessageMetadata
		if meta, ok := msg.ReplyTo.Metadata.(*MessageMetadata); ok && meta != nil {
			metaCopy = *meta
		}
		if extra := tc.lookupReplyMetadata(ctx, msg.Portal.PortalKey, msg.ReplyTo.ID); extra != nil {
			metaCopy.CopyFrom(extra)
		}
		if metaCopy.XChatClientMsgID != "" {
			replyMsgID = metaCopy.XChatClientMsgID
		}

		var replyText, replyDisplayName string
		var replyAttachments []*payload.MessageAttachment
		var ok bool
		// Notices are bridge text, so only the identifiers (and X's own call card) describe the target.
		if metaCopy.Notice == nil {
			replyText, replyDisplayName, replyAttachments, ok = tc.fetchReplyPreviewContent(ctx, msg.Portal, msg.ReplyTo, conversationID, replySeqID, sendMode, metaCopy.ReplacedNotice)
		}

		// Get sender ID
		var senderIDStr string
		if metaCopy.Notice != nil && metaCopy.Notice.SenderID != "" {
			senderIDStr = metaCopy.Notice.SenderID
		} else if msg.ReplyTo.SenderID != "" {
			senderIDStr = ParseUserID(msg.ReplyTo.SenderID)
		}

		// Fallback for display name if fetch failed
		if replyDisplayName == "" && senderIDStr != "" {
			replyDisplayName = tc.getDisplayNameForUser(ctx, senderIDStr)
			if replyDisplayName == "" {
				replyDisplayName = senderIDStr
			}
		}

		var senderIDPtr *int64
		if senderIDStr != "" {
			if parsed, err := strconv.ParseInt(senderIDStr, 10, 64); err == nil {
				senderIDPtr = &parsed
			} else {
				zerolog.Ctx(ctx).Debug().
					Str("raw_sender_id", senderIDStr).
					Err(err).
					Msg("Failed to parse sender_id for reply preview")
			}
		}
		if replyMsgID == "" {
			replyMsgID = replySeqID
		}
		opts.ReplyTo = buildReplyingToPreview(
			replyMsgID,
			replySeqID,
			replyText,
			replyDisplayName,
			senderIDPtr,
			replyAttachments,
			ok,
		)
		if metaCopy.Notice != nil {
			opts.ReplyTo.AvCallCard = metaCopy.Notice.CallCard
		}

		if ok {
			zerolog.Ctx(ctx).Info().
				Str("conversation_id", conversationID).
				Str("reply_to_id", ParseMessageID(msg.ReplyTo.ID)).
				Int("reply_attachments", len(replyAttachments)).
				Int("reply_text_length", len(replyText)).
				Msg("Preparing reply preview")
		} else {
			zerolog.Ctx(ctx).Debug().
				Str("reply_to_id", ParseMessageID(msg.ReplyTo.ID)).
				Msg("Could not fetch reply content, sending reply with target identifiers only")
		}
	}

	switch content.MsgType {
	case event.MsgText, event.MsgEmote:
		// nothing extra
	case event.MsgVideo, event.MsgImage, event.MsgAudio, event.MsgFile, event.CapMsgSticker:
		if content.FileName == "" || content.Body == content.FileName {
			opts.Text = ""
		}
		if content.Info == nil {
			content.Info = &event.FileInfo{}
		}
		if content.MsgType == event.CapMsgSticker || content.MSC3245Voice != nil {
			opts.Text = ""
		}
		if (content.MsgType == event.MsgFile || content.MsgType == event.CapMsgSticker) && sendMode != messageSendXChatEncrypted {
			return nil, fmt.Errorf("%w %s", bridgev2.ErrUnsupportedMessageType, content.MsgType)
		}

		if sendMode != messageSendREST {
			data, err := tc.connector.br.Bot.DownloadMedia(ctx, content.URL, content.File)
			if err != nil {
				return nil, err
			}

			mimeType := content.Info.MimeType
			var attType payload.MediaType
			if sendMode == messageSendXChatEncrypted {
				attType = xchatMediaType(content)
				if attType == payload.MediaTypeGif && mimeType != "image/gif" {
					converted, err := tc.client.ConvertGIFPayload(ctx, data, mimeType)
					if err != nil || len(converted) > maxXChatGIFSize {
						zerolog.Ctx(ctx).Warn().Err(err).Int("converted_size", len(converted)).Msg("Sending GIF as a video instead of converting it")
						attType = payload.MediaTypeVideo
					} else {
						data = converted
						mimeType = "image/gif"
					}
				}
				if attType == payload.MediaTypeAudio && mimeType != "audio/mp4" {
					data, err = tc.client.ConvertVoicePayload(ctx, data, mimeType)
					if err != nil {
						return nil, err
					}
				}
			} else {
				attType = payload.MediaTypeImage
				switch content.MsgType {
				case event.MsgVideo:
					attType = payload.MediaTypeVideo
				case event.MsgAudio:
					attType = payload.MediaTypeAudio
					if mimeType != "video/mp4" {
						data, err = tc.client.ConvertAudioPayload(ctx, data, mimeType)
						if err != nil {
							return nil, err
						}
						mimeType = "video/mp4"
					}
				}
			}
			width := int64(content.Info.Width)
			height := int64(content.Info.Height)
			size := int64(len(data))

			if sendMode == messageSendXChatEncrypted {
				uploadResult, err := tc.client.UploadXChatMedia(ctx, conversationID, messageID, data, msg.Portal.Disappear.Timer)
				if errors.Is(err, twittermeow.ErrXChatMediaSizeUnsupported) {
					return nil, bridgev2.ErrMediaTooLarge
				} else if err != nil {
					return nil, wrapTwitterMatrixError(err)
				}

				zerolog.Ctx(ctx).Debug().
					Str("media_hash_key", uploadResult.MediaHashKey).
					Msg("Successfully uploaded encrypted media to XChat")

				filename := content.FileName
				if filename == "" && attType == payload.MediaTypeFile {
					filename = content.Body
				} else if attType == payload.MediaTypeAudio && filename != "" {
					filename = strings.TrimSuffix(filename, filepath.Ext(filename)) + ".m4a"
				} else if attType == payload.MediaTypeGif && mimeType == "image/gif" && filename != "" {
					filename = strings.TrimSuffix(filename, filepath.Ext(filename)) + ".gif"
				}
				media := &payload.MediaAttachment{
					MediaHashKey: &uploadResult.MediaHashKey,
					Type:         ptr.Ptr(int32(attType)),
					Dimensions: &payload.MediaDimensions{
						Width:  &width,
						Height: &height,
					},
					FilesizeBytes: &size,
					Filename:      ptr.Ptr(filename),
				}
				duration := content.Info.Duration
				if duration <= 0 && content.MSC1767Audio != nil {
					duration = content.MSC1767Audio.Duration
				}
				if duration > 0 && (attType == payload.MediaTypeAudio || attType == payload.MediaTypeVideo || attType == payload.MediaTypeGif) {
					media.DurationMillis = ptr.Ptr(int64(duration))
				}
				opts.Attachments = append(opts.Attachments, &payload.MessageAttachment{Media: media})
			} else {
				mediaCategory := payload.MEDIA_CATEGORY_DM_IMAGE
				switch content.MsgType {
				case event.MsgVideo, event.MsgAudio:
					mediaCategory = payload.MEDIA_CATEGORY_DM_VIDEO
				default:
					if mimeType == "image/gif" || content.Info.MauGIF {
						mediaCategory = payload.MEDIA_CATEGORY_DM_GIF
					}
				}
				uploadResult, err := tc.client.UploadMedia(ctx, &payload.UploadMediaQuery{
					MediaType:     mimeType,
					MediaCategory: mediaCategory,
				}, data)
				if err != nil {
					return nil, wrapTwitterMatrixError(err)
				}
				size = int64(uploadResult.Size)
				opts.Attachments = append(opts.Attachments, &payload.MessageAttachment{
					Media: &payload.MediaAttachment{
						MediaHashKey: &uploadResult.MediaKey,
						Type:         ptr.Ptr(int32(attType)),
						Dimensions: &payload.MediaDimensions{
							Width:  &width,
							Height: &height,
						},
						FilesizeBytes: &size,
						Filename:      ptr.Ptr(content.FileName),
						AttachmentId:  &uploadResult.MediaIDString,
					},
				})
			}
		}
	default:
		return nil, fmt.Errorf("%w %s", bridgev2.ErrUnsupportedMessageType, content.MsgType)
	}

	if opts.Text != "" {
		urlAttachments, urlEntities := buildURLAttachments(opts.Text)
		if len(urlAttachments) > 0 {
			opts.Attachments = append(opts.Attachments, urlAttachments...)
		}
		if len(urlEntities) > 0 {
			opts.Entities = append(opts.Entities, urlEntities...)
		}
		mentionEntities := buildMentionEntities(opts.Text)
		if len(mentionEntities) > 0 {
			opts.Entities = append(opts.Entities, mentionEntities...)
		}
	}

	dbMsg := &database.Message{
		ID:        networkid.MessageID(messageID),
		SenderID:  MakeUserID(ParseUserLoginID(tc.userLogin.ID)),
		Timestamp: time.Now(),
		Metadata: &MessageMetadata{
			XChatClientMsgID: messageID,
		},
	}
	txnID := networkid.TransactionID(messageID)
	if sendMode == messageSendREST {
		return tc.sendDirectMessageREST(ctx, msg, conversationID, messageID, text, opts, dbMsg, txnID)
	}

	// The mutation response includes the real XChat sequence ID, so ignore the
	// later remote echo instead of leaving the send pending.
	msg.AddPendingToIgnore(txnID)

	var resp *response.SendMessageMutationResponse
	if sendMode == messageSendXChatPlaintext {
		resp, err = tc.client.SendUnencryptedMessage(ctx, opts)
	} else {
		resp, err = tc.client.SendEncryptedMessage(ctx, opts)
	}
	if err != nil {
		msg.RemovePending(txnID)
		if sendMode == messageSendXChatEncrypted && errors.Is(err, crypto.ErrKeyNotFound) {
			if msg.Content.MsgType == event.MsgFile || msg.Content.MsgType == event.CapMsgSticker {
				return nil, fmt.Errorf("%w %s without an X Chat conversation token", bridgev2.ErrUnsupportedMessageType, msg.Content.MsgType)
			}
			zerolog.Ctx(ctx).Debug().
				Str("conversation_id", conversationID).
				Msg("Falling back to REST API for message send (key/token not found)")
			return tc.sendDirectMessageREST(ctx, msg, conversationID, messageID, text, opts, dbMsg, txnID)
		}
		return nil, wrapTwitterMatrixError(err)
	}
	zerolog.Ctx(ctx).Debug().
		Str("conversation_id", conversationID).
		Str("message_id", messageID).
		Any("response", resp).
		Msg("XChat send message response")

	if resp == nil || resp.Data.XChatSendCreateMessageEvent.EncodedMessageEvent == "" {
		msg.RemovePending(txnID)
		return nil, bridgev2.WrapErrorInStatus(errors.New("XChat send message response did not include an encoded message event")).WithSendNotice(true).WithErrorAsMessage()
	}
	evt, err := twittermeow.DecodeSendMessageMutationMessageEvent(resp.Data.XChatSendCreateMessageEvent.EncodedMessageEvent)
	if err != nil {
		zerolog.Ctx(ctx).Debug().
			Err(err).
			Str("conversation_id", conversationID).
			Str("message_id", messageID).
			Msg("Failed to decode XChat send message response")
		msg.RemovePending(txnID)
		return nil, bridgev2.WrapErrorInStatus(fmt.Errorf("failed to decode XChat send message response: %w", err)).WithSendNotice(true).WithErrorAsMessage()
	} else if evt != nil && evt.SequenceId != nil && *evt.SequenceId != "" {
		zerolog.Ctx(ctx).Debug().
			Str("conversation_id", conversationID).
			Str("message_id", messageID).
			Msg("Decoded XChat send message event")
		dbMsg.ID = MakeMessageID(*evt.SequenceId)
	} else {
		msg.RemovePending(txnID)
		return nil, bridgev2.WrapErrorInStatus(errors.New("XChat send message response did not include a message ID")).WithSendNotice(true).WithErrorAsMessage()
	}

	return &bridgev2.MatrixMessageResponse{
		DB:            dbMsg,
		RemovePending: txnID,
	}, nil
}

func xchatMediaType(content *event.MessageEventContent) payload.MediaType {
	switch content.MsgType {
	case event.MsgVideo:
		if content.Info.MauGIF && ffmpeg.Supported() {
			return payload.MediaTypeGif
		}
		return payload.MediaTypeVideo
	case event.MsgAudio:
		if content.MSC3245Voice != nil {
			return payload.MediaTypeAudio
		}
		return payload.MediaTypeFile
	case event.MsgFile:
		return payload.MediaTypeFile
	default:
		if content.Info.MimeType == "image/gif" {
			return payload.MediaTypeGif
		}
		return payload.MediaTypeImage
	}
}

func buildReplyingToPreview(
	messageID string,
	sequenceID string,
	text string,
	displayName string,
	senderID *int64,
	attachments []*payload.MessageAttachment,
	includeContent bool,
) *payload.ReplyingToPreview {
	preview := &payload.ReplyingToPreview{
		ReplyingToMessageId:         ptr.Ptr(messageID),
		ReplyingToMessageSequenceId: ptr.Ptr(sequenceID),
		SenderId:                    senderID,
	}
	if displayName != "" {
		preview.SenderDisplayName = ptr.Ptr(displayName)
	}
	if includeContent {
		preview.MessageText = ptr.Ptr(text)
		preview.Attachments = attachments
	}
	return preview
}

// sendDirectMessageREST sends a message via the REST API for conversations
// that have not been observed on XChat.
func (tc *TwitterClient) sendDirectMessageREST(
	ctx context.Context,
	msg *bridgev2.MatrixMessage,
	conversationID string,
	messageID string,
	text string,
	opts twittermeow.SendEncryptedMessageOpts,
	dbMsg *database.Message,
	_ networkid.TransactionID,
) (*bridgev2.MatrixMessageResponse, error) {
	conversationID = ConvertConversationIDToRESTAPI(conversationID)
	log := zerolog.Ctx(ctx)
	log.Debug().
		Str("conversation_id", conversationID).
		Str("message_id", messageID).
		Msg("Sending message via REST API (legacy conversation)")

	pl := &payload.SendDirectMessagePayload{
		ConversationID: conversationID,
		RequestID:      messageID,
		Text:           opts.Text,
		CardsPlatform:  "Web-12",
		IncludeCards:   1,
	}

	// Handle replies for REST API
	if opts.ReplyTo != nil && opts.ReplyTo.ReplyingToMessageSequenceId != nil {
		pl.ReplyToDMID = *opts.ReplyTo.ReplyingToMessageSequenceId
	}

	// Handle media attachments for REST API
	content := msg.Content
	switch content.MsgType {
	case event.MsgVideo, event.MsgImage, event.MsgAudio:
		data, err := tc.connector.br.Bot.DownloadMedia(ctx, content.URL, content.File)
		if err != nil {
			return nil, err
		}

		mimeType := content.Info.MimeType
		// Convert audio to mp4 if needed
		if content.MsgType == event.MsgAudio && mimeType != "video/mp4" {
			converted, err := tc.client.ConvertAudioPayload(ctx, data, mimeType)
			if err != nil {
				return nil, err
			}
			data = converted
			mimeType = "video/mp4"
		}

		// Determine media category for REST API
		var mediaCategory payload.MediaCategory
		switch content.MsgType {
		case event.MsgVideo, event.MsgAudio:
			mediaCategory = payload.MEDIA_CATEGORY_DM_VIDEO
			if content.MsgType == event.MsgAudio {
				pl.AudioOnlyMediaAttachment = true
			}
		default:
			mediaCategory = payload.MEDIA_CATEGORY_DM_IMAGE
			if mimeType == "image/gif" || content.Info.MauGIF {
				mediaCategory = payload.MEDIA_CATEGORY_DM_GIF
			}
		}

		// Upload media using non-encrypted flow for REST API
		uploadQuery := &payload.UploadMediaQuery{
			MediaType:     mimeType,
			MediaCategory: mediaCategory,
		}
		uploadResult, err := tc.client.UploadMedia(ctx, uploadQuery, data)
		if err != nil {
			return nil, wrapTwitterMatrixError(fmt.Errorf("failed to upload media for REST API: %w", err))
		}

		pl.MediaID = uploadResult.MediaIDString
		log.Debug().
			Str("media_id", uploadResult.MediaIDString).
			Msg("Successfully uploaded media for REST API")
	}

	resp, err := tc.client.SendDirectMessage(ctx, pl)
	if err != nil {
		return nil, wrapTwitterMatrixError(err)
	}

	// Extract the message ID from the response
	if resp != nil && len(resp.Entries) > 0 {
		for _, entry := range resp.Entries {
			parsed := entry.ParseWithErrorLog(log)
			if msgEvt, ok := parsed.(*types.Message); ok && msgEvt.ConversationID == conversationID {
				dbMsg.ID = MakeMessageID(msgEvt.ID)
				break
			}
		}
	}

	return &bridgev2.MatrixMessageResponse{
		DB: dbMsg,
	}, nil
}

// lookupReplyMetadata fetches message metadata for a given message ID across all parts and merges them.
func (tc *TwitterClient) lookupReplyMetadata(ctx context.Context, portalKey networkid.PortalKey, msgID networkid.MessageID) *MessageMetadata {
	msgs, err := tc.connector.br.DB.Message.GetAllPartsByID(ctx, portalKey.Receiver, msgID)
	if err != nil {
		zerolog.Ctx(ctx).Debug().
			Err(err).
			Str("conversation_id", ParsePortalID(portalKey.ID)).
			Str("reply_to_id", ParseMessageID(msgID)).
			Msg("Failed to load reply target metadata from DB")
		return nil
	}
	var merged MessageMetadata
	for _, m := range msgs {
		if meta, ok := m.Metadata.(*MessageMetadata); ok && meta != nil {
			merged.CopyFrom(meta)
		}
	}
	return &merged
}

// fetchReplyInfoFromMatrix fetches reply text and sender display name from the Matrix event.
// Returns (messageText, senderDisplayName, attachments, ok).
// If GetEvent fails or the event can't be parsed, returns empty values with ok=false.
// The caller should send without reply metadata when ok=false.
func (tc *TwitterClient) fetchReplyInfoFromMatrix(ctx context.Context, portal *bridgev2.Portal, replyTo *database.Message) (text string, displayName string, attachments []*payload.MessageAttachment, ok bool) {
	if replyTo == nil || replyTo.MXID == "" {
		return "", "", nil, false
	}

	log := zerolog.Ctx(ctx)

	evt, err := tc.connector.br.Bot.GetEvent(ctx, portal.MXID, replyTo.MXID)
	if err != nil {
		log.Debug().
			Err(err).
			Stringer("event_id", replyTo.MXID).
			Msg("Failed to fetch Matrix event for reply, will send without reply metadata")
		return "", "", nil, false
	}

	content, _ := evt.Content.Parsed.(*event.MessageEventContent)
	if content == nil {
		return "", "", nil, false
	}

	// Get message text
	messageText := content.Body
	if strings.Contains(content.FormattedBody, "data-mx-forwarded-notice") {
		if messageText == "↷ Forwarded" {
			messageText = content.FileName
		} else {
			messageText = strings.TrimPrefix(messageText, "↷ Forwarded\n\n")
		}
	}

	// Get sender display name
	var senderDisplayName string
	// Try to get from ghost
	if networkUserID, ok := tc.connector.br.Matrix.ParseGhostMXID(evt.Sender); ok {
		ghost, err := tc.connector.br.GetGhostByID(ctx, networkUserID)
		if err == nil && ghost != nil && ghost.Name != "" {
			senderDisplayName = ghost.Name
		}
	}
	// Fallback to network user lookup
	if senderDisplayName == "" && replyTo.SenderID != "" {
		senderDisplayName = tc.getDisplayNameForUser(ctx, ParseUserID(replyTo.SenderID))
	}

	// Build attachments from Matrix media
	if content.MsgType.IsMedia() {
		attachments = findAttachmentsFromMatrixContent(evt.Content.VeryRaw)
	}

	return messageText, senderDisplayName, attachments, true
}

func (tc *TwitterClient) fetchReplyPreviewContent(ctx context.Context, portal *bridgev2.Portal, replyTo *database.Message, conversationID, replySeqID string, sendMode messageSendMode, skipMatrix bool) (text string, displayName string, attachments []*payload.MessageAttachment, ok bool) {
	if !skipMatrix {
		text, displayName, attachments, ok = tc.fetchReplyInfoFromMatrix(ctx, portal, replyTo)
	}
	if ok || sendMode == messageSendREST {
		return
	}
	original, err := tc.fetchOriginalXChatMessage(ctx, conversationID, replySeqID)
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).
			Str("reply_to_id", replySeqID).
			Msg("Could not fetch XChat reply target content")
		return
	}
	return original.Text, displayName, original.OriginalAttachments, true
}

func findAttachmentsFromMatrixContent(rawContent json.RawMessage) []*payload.MessageAttachment {
	res := gjson.GetBytes(rawContent, exgjson.Path("com.beeper.xchat.original_attachments"))
	if !res.IsObject() {
		return nil
	}
	var attachments []*payload.MessageAttachment
	err := json.Unmarshal(exstrings.UnsafeBytes(res.Raw), &attachments)
	if err != nil {
		return nil
	}
	return attachments
}

func (tc *TwitterClient) HandleMatrixReactionRemove(ctx context.Context, msg *bridgev2.MatrixReactionRemove) error {
	var senderID string
	if msg.TargetReaction != nil {
		senderID = ParseUserID(msg.TargetReaction.SenderID)
	}
	conversationID := ParsePortalID(msg.Portal.ID)
	targetMessageID := ParseMessageID(msg.TargetReaction.MessageID)

	emoji := msg.TargetReaction.Emoji
	if emoji == "" {
		emoji = string(msg.TargetReaction.EmojiID)
	}
	emoji = variationselector.FullyQualify(emoji)
	zerolog.Ctx(ctx).Info().
		Str("conversation_id", conversationID).
		Str("target_message_id", targetMessageID).
		Str("emoji", emoji).
		Str("sender_id", senderID).
		Stringer("sender_mxid", msg.Event.Sender).
		Msg("Handling Matrix reaction removal")
	meta := msg.Portal.Metadata.(*PortalMetadata)
	return tc.doHandleMatrixReaction(ctx, true, meta, conversationID, targetMessageID, emoji)
}

func (tc *TwitterClient) PreHandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (bridgev2.MatrixReactionPreResponse, error) {
	emoji := variationselector.FullyQualify(msg.Content.RelatesTo.Key)
	return bridgev2.MatrixReactionPreResponse{
		SenderID: MakeUserID(tc.client.GetCurrentUserID()),
		EmojiID:  networkid.EmojiID(emoji),
		Emoji:    emoji,
	}, nil
}

func (tc *TwitterClient) HandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (reaction *database.Reaction, err error) {
	conversationID := ParsePortalID(msg.Portal.ID)
	targetMessageID := ParseMessageID(msg.TargetMessage.ID)

	emoji := msg.PreHandleResp.Emoji
	meta := msg.Portal.Metadata.(*PortalMetadata)
	if err := tc.doHandleMatrixReaction(ctx, false, meta, conversationID, targetMessageID, emoji); err != nil {
		return nil, err
	}

	return &database.Reaction{}, nil
}

func (tc *TwitterClient) doHandleMatrixReaction(ctx context.Context, remove bool, meta *PortalMetadata, conversationID, messageID, emoji string) error {
	emoji = variationselector.FullyQualify(emoji)
	sendMode := selectMessageSendMode(meta)
	if sendMode == messageSendREST {
		reactionPayload := &payload.ReactionActionPayload{
			ConversationID: ConvertConversationIDToRESTAPI(conversationID),
			MessageID:      messageID,
			ReactionTypes:  []string{"Emoji"},
			EmojiReactions: []string{emoji},
		}
		reactionResponse, err := tc.client.React(ctx, reactionPayload, remove)
		if err != nil {
			return wrapTwitterMatrixError(err)
		}
		tc.client.Logger.Debug().
			Any("reactionResponse", reactionResponse).
			Any("payload", reactionPayload).
			Msg("Reaction response")
		if !remove && reactionResponse.Data.CreateDmReaction.Typename == "CreateDMReactionFailure" {
			return bridgev2.WrapErrorInStatus(errors.New("server rejected reaction")).WithMessage("X rejected the reaction").WithIsCertain(true).WithSendNotice(true).WithStatus(event.MessageStatusFail)
		}
		if remove && reactionResponse.Data.DeleteDmReaction.Typename == "DeleteDMReactionFailure" {
			return bridgev2.WrapErrorInStatus(errors.New("server rejected reaction removal")).WithMessage("X rejected the reaction removal").WithIsCertain(true).WithSendNotice(true).WithStatus(event.MessageStatusFail)
		}
		return nil
	}

	// XChat reactions are sent as MessageCreateEvents (reaction_add/reaction_remove).
	xchatConvID := NormalizeConversationID(conversationID)
	_, err := tc.client.SendXChatReaction(ctx, xchatConvID, messageID, emoji, remove, sendMode == messageSendXChatEncrypted)
	return wrapTwitterMatrixError(err)
}

func matrixReadReceiptTimes(msg *bridgev2.MatrixReadReceipt) (readUpTo, readAt time.Time) {
	readUpTo = msg.ReadUpTo
	if readUpTo.IsZero() {
		readUpTo = msg.Receipt.Timestamp
	}
	readAt = msg.Receipt.Timestamp
	if readAt.IsZero() {
		readAt = time.Now()
	}
	return readUpTo, readAt
}

func (tc *TwitterClient) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	if msg.Portal.MessageRequest {
		return nil
	}
	conversationID := ParsePortalID(msg.Portal.ID)
	readUpTo, readAt := matrixReadReceiptTimes(msg)

	canUseXChat := msg.Portal.Metadata.(*PortalMetadata).CanUseXChat()
	isAllDigits := func(s string) bool {
		if s == "" {
			return false
		}
		for i := 0; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		}
		return true
	}

	log := zerolog.Ctx(ctx)
	log.Debug().
		Str("conversation_id", conversationID).
		Str("portal_id", string(msg.Portal.ID)).
		Str("event_id", msg.EventID.String()).
		Bool("can_use_xchat", canUseXChat).
		Bool("implicit", msg.Implicit).
		Time("read_up_to", readUpTo).
		Time("read_at", readAt).
		Msg("Handling Matrix read receipt")

	lastReadEventID := ""
	if msg.ExactMessage != nil {
		candidate := ParseMessageID(msg.ExactMessage.ID)
		// XChat read receipts require a sequence ID; local echo message IDs can be UUIDs.
		if candidate != "" && (!canUseXChat || isAllDigits(candidate)) {
			lastReadEventID = candidate
		}
	}
	if lastReadEventID == "" && msg.EventID != "" {
		// If ExactMessage is nil (or not usable), try resolving the target by MXID.
		dbMsg, err := tc.userLogin.Bridge.DB.Message.GetPartByMXID(ctx, msg.EventID)
		if err != nil {
			return err
		}
		if dbMsg != nil {
			candidate := ParseMessageID(dbMsg.ID)
			if candidate != "" && (!canUseXChat || isAllDigits(candidate)) {
				lastReadEventID = candidate
			}
		}
	}
	if lastReadEventID == "" {
		var (
			lastMessage *database.Message
			err         error
		)
		if !canUseXChat {
			lastMessage, err = tc.userLogin.Bridge.DB.Message.GetLastPartAtOrBeforeTime(ctx, msg.Portal.PortalKey, readUpTo)
			if err != nil {
				return err
			}
			if lastMessage == nil {
				return nil
			}
			lastReadEventID = ParseMessageID(lastMessage.ID)
		} else {
			// For XChat, we must choose a numeric sequence ID. Timestamp-based queries can pick
			// local-echo/transaction placeholder messages, so scan recent history for a sequence ID.
			const scanN = 200
			recent, err := tc.userLogin.Bridge.DB.Message.GetLastNInPortal(ctx, msg.Portal.PortalKey, scanN)
			if err != nil {
				return err
			}
			for _, m := range recent {
				if m == nil || m.Timestamp.After(readUpTo) {
					continue
				}
				candidate := ParseMessageID(m.ID)
				if isAllDigits(candidate) {
					lastReadEventID = candidate
					break
				}
			}
		}
	}
	if lastReadEventID == "" {
		log.Debug().
			Str("conversation_id", conversationID).
			Bool("can_use_xchat", canUseXChat).
			Time("read_up_to", readUpTo).
			Msg("Not sending read receipt: no suitable target message found")
		return nil
	}

	log.Debug().
		Str("conversation_id", conversationID).
		Bool("can_use_xchat", canUseXChat).
		Str("last_read_event_id", lastReadEventID).
		Bool("last_read_event_id_is_numeric", isAllDigits(lastReadEventID)).
		Time("read_up_to", readUpTo).
		Time("read_at", readAt).
		Msg("Sending read receipt")

	// Check portal metadata for encryption capability
	if !canUseXChat {
		// No encryption keys - use REST API
		params := &payload.MarkConversationReadQuery{
			ConversationID:  ConvertConversationIDToRESTAPI(conversationID),
			LastReadEventID: lastReadEventID,
		}
		return tc.client.MarkConversationRead(ctx, params)
	}

	// Encrypted conversation - use XChat, with REST fallback on key not found
	xchatErr := tc.client.SendXChatReadReceipt(ctx, conversationID, lastReadEventID, readAt)
	if xchatErr != nil {
		if errors.Is(xchatErr, crypto.ErrKeyNotFound) {
			params := &payload.MarkConversationReadQuery{
				ConversationID:  ConvertConversationIDToRESTAPI(conversationID),
				LastReadEventID: lastReadEventID,
			}
			return tc.client.MarkConversationRead(ctx, params)
		}
		return xchatErr
	}

	return nil
}

func (tc *TwitterClient) HandleMatrixEdit(ctx context.Context, edit *bridgev2.MatrixEdit) error {
	portalMeta := edit.Portal.Metadata.(*PortalMetadata)

	// Editing is only supported for encrypted XChat conversations
	if !portalMeta.CanUseXChat() {
		return bridgev2.ErrEditsNotSupportedInPortal
	}

	targetMessageID := ParseMessageID(edit.EditTarget.ID)
	conversationID := ParsePortalID(edit.Portal.ID)

	var meta *MessageMetadata
	if edit.EditTarget != nil {
		if typedMeta, ok := edit.EditTarget.Metadata.(*MessageMetadata); ok {
			meta = typedMeta
		}
	}

	messageID := string(edit.InputTransactionID)
	if messageID == "" {
		messageID = uuid.NewString()
	}

	text := edit.Content.Body
	if edit.Content.Format == event.FormatHTML {
		text = tc.matrixParser.Parse(edit.Content.FormattedBody, format.NewContext(ctx))
	}
	if edit.Content.MsgType == event.MsgEmote {
		text = "/me " + text
	}
	_, entities := buildURLAttachments(text)
	entities = append(entities, buildMentionEntities(text)...)
	resp, err := tc.client.SendEncryptedEdit(ctx, twittermeow.SendEncryptedEditOpts{
		ConversationID:          conversationID,
		MessageID:               messageID,
		TargetMessageSequenceID: targetMessageID,
		UpdatedText:             text,
		Entities:                entities,
	})
	if err != nil {
		return wrapTwitterMatrixError(err)
	}
	tc.client.Logger.Debug().Any("editResponse", resp).Msg("XChat edit response")
	if meta != nil {
		meta.EditCount++
		if encoded := resp.Data.XChatSendCreateMessageEvent.EncodedMessageEvent; encoded != "" {
			if sentEvt, err := twittermeow.DecodeMessageEvent(encoded); err == nil {
				meta.LastXChatEditID = maxXChatSequenceID(meta.LastXChatEditID, ptr.Val(sentEvt.SequenceId))
			}
		}
	}
	return nil
}

func (tc *TwitterClient) HandleMatrixViewingChat(ctx context.Context, chat *bridgev2.MatrixViewingChat) error {
	conversationID := ""
	if chat.Portal != nil {
		conversationID = ParsePortalID(chat.Portal.ID)
		tc.resyncDMBlock(ctx, chat.Portal)
	}
	tc.client.SetActiveConversation(ConvertConversationIDToRESTAPI(conversationID))
	return nil
}

func (tc *TwitterClient) HandleMatrixDeleteChat(ctx context.Context, chat *bridgev2.MatrixDeleteChat) error {
	if chat.Content.DeleteForEveryone {
		return bridgev2.WrapErrorInStatus(errors.New("deleting chats for everyone is not supported on X")).WithIsCertain(true).WithErrorAsMessage().WithErrorReason(event.MessageStatusUnsupported).WithStatus(event.MessageStatusFail)
	}
	conversationID := ParsePortalID(chat.Portal.ID)
	restConversationID := ConvertConversationIDToRESTAPI(conversationID)
	reqQuery := payload.DMRequestQuery{}.Default()
	_, isRESTGroup := xchatGroupPortalAliasKey(chat.Portal.PortalKey)
	if isRESTGroup {
		err := tc.client.DeleteConversation(ctx, restConversationID, &reqQuery)
		if errors.Is(err, twittermeow.ErrClientNotPermitted) {
			zerolog.Ctx(ctx).Debug().Err(err).Msg("Group is no longer accessible on X, deleting portal anyway")
			return nil
		}
		return withoutNotice(wrapTwitterMatrixError(err))
	}

	portalMeta, _ := chat.Portal.Metadata.(*PortalMetadata)
	removedGroup := portalMeta != nil && portalMeta.XChatRemovedFromGroup
	isXChatGroup := strings.HasPrefix(conversationID, "g")

	xchatErr := tc.client.DeleteXChatConversation(ctx, conversationID)
	if xchatErr == nil {
		return nil
	}

	restErr := tc.client.DeleteConversation(ctx, restConversationID, &reqQuery)
	if restErr == nil {
		return nil
	}

	if (removedGroup && (isXChatPermanentDeleteRejection(xchatErr) || isXChatPermanentDeleteRejection(restErr))) ||
		(isXChatGroup && (isXChatDeleteInaccessible(xchatErr) || isXChatDeleteInaccessible(restErr))) {
		zerolog.Ctx(ctx).Debug().
			AnErr("xchat_error", xchatErr).
			AnErr("rest_error", restErr).
			Str("conversation_id", conversationID).
			Msg("Removed XChat group is no longer deletable on X, deleting portal locally")
		if err := tc.markDeletedRemovedGroup(ctx, conversationID); err != nil {
			return withoutNotice(wrapTwitterMatrixError(err))
		}
		return nil
	}
	return withoutNotice(wrapTwitterMatrixError(errors.Join(xchatErr, fmt.Errorf("delete REST conversation: %w", restErr))))
}

func isXChatDeleteInaccessible(err error) bool {
	return errors.Is(err, twittermeow.ErrClientNotPermitted) || errors.Is(err, twittermeow.ErrConversationDoesntExist)
}

func isXChatPermanentDeleteRejection(err error) bool {
	if err == nil || twittermeow.IsAuthError(err) || errors.Is(err, twittermeow.ErrRatelimitExceeded) {
		return false
	}
	if isXChatDeleteInaccessible(err) {
		return true
	}
	var gqlErr response.XChatGraphQLError
	if errors.As(err, &gqlErr) {
		return true
	}
	var twitterErrs *twittermeow.TwitterErrors
	return errors.As(err, &twitterErrs) && twitterErrs.StatusCode >= 400 && twitterErrs.StatusCode < 500
}

func (tc *TwitterClient) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	conversationID := ParsePortalID(msg.Portal.ID)
	if msg.TargetMessage == nil {
		return bridgev2.ErrTargetMessageNotFound
	}

	sequenceID := ParseMessageID(msg.TargetMessage.ID)
	if sequenceID == "" {
		return bridgev2.ErrTargetMessageNotFound
	}

	// Unencrypted conversations only support delete-for-self through the legacy API.
	if !msg.Portal.Metadata.(*PortalMetadata).CanUseXChat() {
		_, err := tc.client.DeleteMessageForMe(ctx, &payload.DMMessageDeleteMutationVariables{
			MessageID: sequenceID,
		})
		return wrapTwitterMatrixError(err)
	}

	return wrapTwitterMatrixError(tc.client.DeleteXChatMessage(ctx, xchatMessageRemovalOpts(conversationID, sequenceID)))
}

// Beeper handles delete-for-self locally, so a Matrix redaction always means delete for everyone.
func xchatMessageRemovalOpts(conversationID, sequenceID string) twittermeow.DeleteXChatMessageOpts {
	return twittermeow.DeleteXChatMessageOpts{
		ConversationID: conversationID,
		SequenceIDs:    []string{sequenceID},
		DeleteForAll:   true,
	}
}

func (tc *TwitterClient) HandleMatrixRoomAvatar(ctx context.Context, msg *bridgev2.MatrixRoomAvatar) (bool, error) {
	if msg.Portal.RoomType == database.RoomTypeDM {
		return false, bridgev2.ErrRoomMetadataNotAllowed
	} else if isXChatGroupPortal(msg.Portal) {
		return tc.handleXChatGroupAvatar(ctx, msg)
	}

	if msg.Content.URL != "" || msg.Content.MSC3414File != nil {
		data, err := msg.Portal.Bridge.Bot.DownloadMedia(ctx, msg.Content.URL, msg.Content.MSC3414File)
		if err != nil {
			return false, fmt.Errorf("failed to download avatar: %w", err)
		}

		var mediaType string
		if msg.Content.Info != nil {
			mediaType = msg.Content.Info.MimeType
		} else {
			mediaType = http.DetectContentType(data)
		}

		uploadMediaParams := &payload.UploadMediaQuery{
			MediaType: mediaType,
		}
		uploadedMediaResponse, err := tc.client.UploadMedia(ctx, uploadMediaParams, data)
		if err != nil {
			return false, withoutNotice(wrapTwitterMatrixError(err))
		}

		updateAvatarParams := &payload.DMRequestQuery{
			AvatarID: uploadedMediaResponse.MediaIDString,
		}
		err = tc.client.UpdateConversationAvatar(ctx, ParsePortalID(msg.Portal.ID), updateAvatarParams)
		if err != nil {
			return false, withoutNotice(wrapTwitterMatrixError(err))
		}
		return true, nil
	}
	return false, errors.New("avatar not found")
}

func (tc *TwitterClient) handleXChatGroupAvatar(ctx context.Context, msg *bridgev2.MatrixRoomAvatar) (bool, error) {
	if msg.Content.URL == "" && msg.Content.MSC3414File == nil {
		return false, fmt.Errorf("%w: removing X Chat group avatars", bridgev2.ErrRoomMetadataNotSupported)
	}
	data, err := msg.Portal.Bridge.Bot.DownloadMedia(ctx, msg.Content.URL, msg.Content.MSC3414File)
	if err != nil {
		return false, fmt.Errorf("failed to download avatar: %w", err)
	}
	avatarURL, err := tc.client.EditXChatGroupAvatar(ctx, ParsePortalID(msg.Portal.ID), data)
	if err != nil {
		return false, withoutNotice(wrapTwitterMatrixError(err))
	}
	msg.Portal.AvatarID = networkid.AvatarID(avatarURL)
	msg.Portal.AvatarMXC = msg.Content.URL
	msg.Portal.AvatarHash = sha256.Sum256(data)
	return true, nil
}

func (tc *TwitterClient) HandleMatrixRoomName(ctx context.Context, msg *bridgev2.MatrixRoomName) (bool, error) {
	if msg.Portal.RoomType == database.RoomTypeDM {
		return false, bridgev2.ErrRoomMetadataNotAllowed
	} else if isXChatGroupPortal(msg.Portal) {
		err := tc.client.EditXChatGroupTitle(ctx, ParsePortalID(msg.Portal.ID), msg.Content.Name)
		if err != nil {
			return false, withoutNotice(wrapTwitterMatrixError(err))
		}
		msg.Portal.Name = msg.Content.Name
		msg.Portal.NameSet = true
		return true, nil
	}

	updateNameParams := &payload.DMRequestQuery{
		Name: msg.Content.Name,
	}
	err := tc.client.UpdateConversationName(ctx, ParsePortalID(msg.Portal.ID), updateNameParams)
	if err != nil {
		return false, withoutNotice(wrapTwitterMatrixError(err))
	}
	return true, nil
}

const (
	xchatMemberPowerLevel = 0
	xchatAdminPowerLevel  = 50
	xchatLockedPowerLevel = 100
)

func (tc *TwitterClient) HandleMatrixPowerLevels(ctx context.Context, msg *bridgev2.MatrixPowerLevelChange) (bool, error) {
	if !isXChatGroupPortal(msg.Portal) {
		return false, bridgev2.ErrPowerLevelsNotSupported
	}
	conversationID := ParsePortalID(msg.Portal.ID)
	changed := false
	for _, plc := range msg.Users {
		wasAdmin := plc.OrigLevel >= xchatAdminPowerLevel
		isAdmin := plc.NewLevel >= xchatAdminPowerLevel
		if wasAdmin == isAdmin {
			continue
		}
		var userID string
		switch target := plc.Target.(type) {
		case *bridgev2.Ghost:
			userID = ParseUserID(target.ID)
		case *bridgev2.UserLogin:
			userID = ParseUserLoginID(target.ID)
		default:
			continue
		}
		if err := tc.client.SetXChatGroupAdmin(ctx, conversationID, userID, isAdmin); err != nil {
			return changed, withoutNotice(wrapTwitterMatrixError(err))
		}
		changed = true
	}
	return changed, nil
}

func (tc *TwitterClient) HandleMatrixMembership(ctx context.Context, msg *bridgev2.MatrixMembershipChange) (*bridgev2.MatrixMembershipResult, error) {
	if msg.Portal.RoomType == database.RoomTypeDM {
		return nil, nil
	}
	var participantID string
	switch target := msg.Target.(type) {
	case *bridgev2.Ghost:
		participantID = ParseUserID(target.ID)
	case *bridgev2.UserLogin:
		participantID = ParseUserLoginID(target.ID)
	}
	if isXChatGroupPortal(msg.Portal) {
		if participantID == "" {
			return nil, fmt.Errorf("%w: unknown membership target", bridgev2.ErrMembershipNotSupported)
		}
		var err error
		switch msg.Type {
		case bridgev2.Invite:
			err = tc.client.AddXChatGroupMembers(ctx, ParsePortalID(msg.Portal.ID), []string{participantID})
		case bridgev2.Kick:
			err = tc.client.RemoveXChatGroupMembers(ctx, ParsePortalID(msg.Portal.ID), []string{participantID})
		default:
			return nil, bridgev2.ErrMembershipNotSupported
		}
		if err != nil {
			return nil, withoutNotice(wrapTwitterMatrixError(err))
		}
		return &bridgev2.MatrixMembershipResult{}, nil
	} else if msg.Type != bridgev2.Invite {
		return nil, nil
	}
	_, err := tc.client.AddParticipants(ctx, &payload.AddParticipantsPayload{
		ConversationID:    ParsePortalID(msg.Portal.ID),
		AddedParticipants: []string{participantID},
	})
	if err != nil {
		return nil, withoutNotice(wrapTwitterMatrixError(err))
	}
	return &bridgev2.MatrixMembershipResult{}, nil
}

func (tc *TwitterClient) HandleRoomTag(ctx context.Context, msg *bridgev2.MatrixRoomTag) error {
	pinnedTag := tc.connector.Config.PinnedTag
	if pinnedTag == "" {
		return nil
	}
	conversationID := ParsePortalID(msg.Portal.ID)
	_, isPinned := msg.Content.Tags[pinnedTag]
	if msg.PrevContent != nil {
		if _, wasPinned := msg.PrevContent.Tags[pinnedTag]; isPinned == wasPinned {
			return nil
		}
	}
	if isPinned == tc.isConversationPinned(conversationID) {
		return nil
	}

	var err error
	if isPinned {
		err = tc.client.SendXChatPinConversation(ctx, conversationID)
	} else {
		err = tc.client.SendXChatUnpinConversation(ctx, conversationID)
	}
	if err != nil {
		return err
	}
	tc.setConversationPinnedLocal(ctx, conversationID, isPinned)
	return nil
}

func (tc *TwitterClient) HandleMarkedUnread(ctx context.Context, msg *bridgev2.MatrixMarkedUnread) error {
	meta, _ := msg.Portal.Metadata.(*PortalMetadata)
	if !msg.Content.Unread || !meta.CanUseXChat() {
		return nil
	}
	return tc.client.SendXChatMarkConversationUnread(ctx, NormalizeConversationID(ParsePortalID(msg.Portal.ID)))
}

func (tc *TwitterClient) HandleMute(ctx context.Context, msg *bridgev2.MatrixMute) error {
	// X only has indefinite mutes, so timed mutes stay local to Beeper.
	muted := msg.Content.GetMuteDuration() < 0
	if tc.consumeMuteEcho(msg.Portal.ID, muted) {
		return nil
	} else if remoteMuted, known := tc.remoteMuteState(ctx, msg.Portal); known && remoteMuted == muted {
		return nil
	}
	conversationID := ParsePortalID(msg.Portal.ID)
	var err error
	if muted {
		err = tc.client.MuteConversation(ctx, conversationID)
	} else {
		err = tc.client.UnmuteConversation(ctx, conversationID)
	}
	if err != nil {
		return err
	}
	tc.userLocalLock.Lock()
	delete(tc.pendingMuteEchoes, msg.Portal.ID)
	tc.userLocalLock.Unlock()
	return tc.setRemoteMuteState(ctx, msg.Portal, muted)
}

func (tc *TwitterClient) isXChatConversationTrusted(ctx context.Context, conversationID string) bool {
	resp, err := tc.client.GetConversationData(ctx, payload.NewInboxPageConversationDataQueryVariables(conversationID, true))
	var item response.XChatInboxItem
	if err == nil {
		item, err = resp.Item(conversationID)
	}
	if err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Str("conversation_id", conversationID).Msg("Failed to check X Chat trust after accept returned 279")
		return false
	}
	trusted := xchatInboxItemTrust(&item)
	return trusted != nil && *trusted
}

func (tc *TwitterClient) HandleMatrixAcceptMessageRequest(ctx context.Context, msg *bridgev2.MatrixAcceptMessageRequest) error {
	var err error
	conversationID := ParsePortalID(msg.Portal.ID)
	meta, _ := msg.Portal.Metadata.(*PortalMetadata)
	if otherUserID := dmOtherUserID(msg.Portal.ID, ParseUserLoginID(tc.userLogin.ID)); otherUserID != "" && meta.IsXChatConversation() {
		var rebound *payload.MessageEvent
		rebound, err = tc.client.AcceptMessageRequest(ctx, conversationID, otherUserID)
		if rebound != nil && rebound.Detail != nil && rebound.Detail.MessageFailureEvent != nil {
			err = twittermeow.XChatSendFailure{Type: payload.FailureType(ptr.Val(rebound.Detail.MessageFailureEvent.FailureType))}
		}
	} else {
		err = tc.client.AcceptConversation(ctx, ConvertConversationIDToRESTAPI(conversationID))
		// Already-accepted conversations will throw a 279 error when trying to accept again.
		if errors.Is(err, twittermeow.ErrConversationDoesntExist) && (!strings.HasPrefix(conversationID, "g") || tc.isXChatConversationTrusted(ctx, conversationID)) {
			err = nil
		}
	}
	if err == nil && msg != nil && msg.Portal != nil {
		_, ok := msg.Portal.Metadata.(*PortalMetadata)
		if ok {
			chatInfo := &bridgev2.ChatInfo{}
			tc.applyXChatTrustToChatInfo(chatInfo, true)
			msg.Portal.UpdateInfo(ctx, chatInfo, tc.userLogin, nil, time.Time{})
		}
	}
	return withoutNotice(wrapTwitterMatrixError(err))
}

func (tc *TwitterClient) HandleMatrixBlockUser(ctx context.Context, msg *bridgev2.MatrixBlockUser) error {
	if msg.Content.ReportSpam {
		return bridgev2.WrapErrorInStatus(errors.New("reporting spam is not supported on X")).WithIsCertain(true).WithErrorAsMessage().WithErrorReason(event.MessageStatusUnsupported).WithStatus(event.MessageStatusFail)
	}
	otherUserID := dmOtherUserID(msg.Portal.ID, ParseUserLoginID(tc.userLogin.ID))
	if otherUserID == "" {
		return errors.New("DM recipient is unknown")
	}
	return withoutNotice(wrapTwitterMatrixError(tc.client.SetUserDMBlocked(ctx, otherUserID, msg.Content.Block)))
}

func wrapTwitterMatrixError(err error) error {
	if err == nil || errors.As(err, &bridgev2.MessageStatus{}) {
		return err
	}
	var twitterErrs *twittermeow.TwitterErrors
	hasTwitterErrs := errors.As(err, &twitterErrs)
	var sendFailure twittermeow.XChatSendFailure
	switch {
	case errors.As(err, &sendFailure):
		status := event.MessageStatusFail
		if sendFailure.Retriable() {
			status = event.MessageStatusRetriable
		}
		return bridgev2.WrapErrorInStatus(err).
			WithMessage(sendFailure.Error()).
			WithStatus(status).
			WithErrorReason(event.MessageStatusNetworkError).
			WithIsCertain(true).
			WithSendNotice(true)
	case errors.Is(err, twittermeow.ErrRatelimitExceeded), hasTwitterErrs && twitterErrs.StatusCode == http.StatusTooManyRequests:
		return bridgev2.WrapErrorInStatus(err).
			WithMessage("rate limited by X").
			WithErrorReason(event.MessageStatusNetworkError).
			WithIsCertain(true).
			WithSendNotice(true)
	case errors.Is(err, twittermeow.ErrCouldNotAuthenticate):
		return bridgev2.WrapErrorInStatus(err).
			WithMessage("your X session is no longer valid, please log in again").
			WithErrorReason(event.MessageStatusNoPermission).
			WithStatus(event.MessageStatusFail).
			WithIsCertain(true).
			WithSendNotice(true)
	case twittermeow.IsAuthError(err):
		return bridgev2.WrapErrorInStatus(err).
			WithMessage("your X account is suspended or locked").
			WithErrorReason(event.MessageStatusNoPermission).
			WithStatus(event.MessageStatusFail).
			WithIsCertain(true).
			WithSendNotice(true)
	case errors.Is(err, twittermeow.ErrConversationDoesntExist):
		return bridgev2.WrapErrorInStatus(err).
			WithMessage("you don't have access to this X conversation").
			WithErrorReason(event.MessageStatusNoPermission).
			WithStatus(event.MessageStatusFail).
			WithIsCertain(true).
			WithSendNotice(true)
	case errors.Is(err, twittermeow.ErrClientNotPermitted):
		return bridgev2.WrapErrorInStatus(err).
			WithMessage("X doesn't allow you to do that").
			WithErrorReason(event.MessageStatusNoPermission).
			WithStatus(event.MessageStatusFail).
			WithIsCertain(true).
			WithSendNotice(true)
	case hasTwitterErrs && twitterErrs.StatusCode >= 500:
		return bridgev2.WrapErrorInStatus(err).
			WithMessage("X had a server error").
			WithErrorReason(event.MessageStatusNetworkError).
			WithIsCertain(false).
			WithSendNotice(true)
	case hasTwitterErrs, errors.As(err, new(response.XChatGraphQLError)):
		return bridgev2.WrapErrorInStatus(err).
			WithMessage("X rejected the request").
			WithErrorReason(event.MessageStatusNetworkError).
			WithIsCertain(true).
			WithSendNotice(true)
	default:
		return bridgev2.WrapErrorInStatus(err).
			WithMessage("request to X failed").
			WithIsCertain(false).
			WithSendNotice(true)
	}
}

func withoutNotice(err error) error {
	var ms bridgev2.MessageStatus
	if errors.As(err, &ms) {
		return ms.WithSendNotice(false)
	}
	return err
}

func (tc *TwitterClient) HandleMatrixDisappearingTimer(ctx context.Context, msg *bridgev2.MatrixDisappearingTimer) (bool, error) {
	if !msg.Portal.Metadata.(*PortalMetadata).CanUseXChat() {
		return false, fmt.Errorf("disappearing messages are only supported in encrypted X chats")
	}
	if msg.Content.Type != event.DisappearingTypeNone && msg.Content.Type != event.DisappearingTypeAfterRead {
		return false, fmt.Errorf("unsupported disappearing timer type %q", msg.Content.Type)
	}
	timer := msg.Content.Timer.Duration
	if msg.Content.Type == event.DisappearingTypeNone || timer <= 0 {
		timer = 0
	} else if !isSupportedXChatDisappearTimer(timer) {
		return false, fmt.Errorf("unsupported X Chat disappearing timer duration %s", timer)
	}
	err := tc.client.SetXChatConversationTTL(ctx, ParsePortalID(msg.Portal.ID), timer)
	if err != nil {
		return false, wrapTwitterMatrixError(err)
	}
	msg.Portal.Disappear = xchatDisappearSetting(timer)
	return true, nil
}
