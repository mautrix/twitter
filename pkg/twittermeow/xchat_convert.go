package twittermeow

import (
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/util/ptr"
	"go.mau.fi/util/variationselector"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/crypto"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/endpoints"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/methods"
)

const maxXChatAttachments = 20

// convertXChatMessageToTwitterMessage converts an XChat MessageEvent with decrypted contents to a types.Message.
// keyVersion is the conversation key version attached to the message, if any.
func convertXChatMessageToTwitterMessage(evt *payload.MessageEvent, contents *payload.MessageContents, keyVersion string) *types.Message {
	seqID := ptr.Val(evt.SequenceId)
	msgData := types.MessageData{
		ID:                     seqID,
		Time:                   ptr.Val(evt.CreatedAtMsec),
		SenderID:               ptr.Val(evt.SenderId),
		Text:                   ptr.Val(contents.MessageText),
		ConversationKeyVersion: keyVersion,
	}

	// Convert entities
	if len(contents.Entities) > 0 {
		msgData.Entities = convertXChatEntities(contents.Entities)
	}
	if fwd := contents.ForwardedMessage; fwd != nil {
		msgData.Forwarded = true
		msgData.ForwardedText = ptr.Val(fwd.MessageText)
		if len(fwd.Entities) > 0 {
			msgData.ForwardedEntities = convertXChatEntities(fwd.Entities)
		}
		msgData.Text, msgData.Entities = ComposeForwardedText(msgData.ForwardedText, msgData.ForwardedEntities, msgData.Text, msgData.Entities)
	}

	// Convert attachments
	attachments := contents.Attachments
	if len(attachments) > maxXChatAttachments {
		attachments = attachments[:maxXChatAttachments]
	}
	if len(attachments) > 0 {
		msgData.Attachments = convertXChatAttachments(evt, attachments)
		if len(msgData.Attachments) > 0 {
			msgData.Attachment = msgData.Attachments[0]
		}
		for _, attachment := range msgData.Attachments {
			var linkURL string
			if attachment.Card != nil {
				linkURL = attachment.Card.BindingValues.CardURL.StringValue
			} else if attachment.Tweet != nil {
				linkURL = attachment.Tweet.ExpandedURL
			}
			if linkURL != "" && !strings.Contains(msgData.Text, linkURL) {
				if msgData.Text != "" {
					msgData.Text += "\n"
				}
				msgData.Text += linkURL
			}
		}
		msgData.OriginalAttachments = attachments
	}

	// Convert reply data
	if contents.ReplyingToPreview != nil {
		msgData.ReplyData = convertXChatReplyPreview(contents.ReplyingToPreview)
	}
	if evt.Detail != nil && evt.Detail.MessageCreateEvent != nil {
		msgData.TTL = time.Duration(ptr.Val(evt.Detail.MessageCreateEvent.TtlMsec)) * time.Millisecond
	}

	return &types.Message{
		ID:                     seqID,
		Time:                   ptr.Val(evt.CreatedAtMsec),
		SequenceID:             seqID,
		RequestID:              ptr.Val(evt.MessageId),
		ConversationID:         ptr.Val(evt.ConversationId),
		Trusted:                evt.IsTrusted,
		ConversationKeyVersion: keyVersion,
		MessageData:            msgData,
	}
}

// ConvertXChatMessageContentsToMessage converts an XChat MessageEvent with decrypted contents to a types.Message.
// keyVersion is the conversation key version attached to the message, if any.
func ConvertXChatMessageContentsToMessage(evt *payload.MessageEvent, contents *payload.MessageContents, keyVersion string) *types.Message {
	return convertXChatMessageToTwitterMessage(evt, contents, keyVersion)
}

// ConvertXChatNoticeEntry converts call entries to notice messages.
// It returns nil for entries that aren't shown as notices.
func ConvertXChatNoticeEntry(evt *payload.MessageEvent, contents *payload.MessageEntryContents, keyVersion string) *types.Message {
	var notice types.MessageNotice
	switch {
	case contents == nil:
		return nil
	case contents.AvCallStarted != nil:
		notice = types.MessageNotice{
			Type:      types.MessageNoticeCallStarted,
			AudioOnly: ptr.Val(contents.AvCallStarted.IsAudioOnly),
			CallCard:  &payload.ReplyAVCallCard{Started: contents.AvCallStarted},
		}
	case contents.AvCallEnded != nil:
		notice = types.MessageNotice{
			Type:            types.MessageNoticeCallEnded,
			AudioOnly:       ptr.Val(contents.AvCallEnded.IsAudioOnly),
			DurationSeconds: ptr.Val(contents.AvCallEnded.DurationSeconds),
			CallCard:        &payload.ReplyAVCallCard{Ended: contents.AvCallEnded},
		}
	case contents.AvCallMissed != nil:
		notice = types.MessageNotice{
			Type:      types.MessageNoticeCallMissed,
			AudioOnly: ptr.Val(contents.AvCallMissed.IsAudioOnly),
			CallCard:  &payload.ReplyAVCallCard{Missed: contents.AvCallMissed},
		}
	default:
		return nil
	}
	notice.SenderID = ptr.Val(evt.SenderId)
	return newXChatNoticeMessage(evt, &notice, keyVersion)
}

func ConvertXChatUndecryptableNotice(evt *payload.MessageEvent) *types.Message {
	var keyVersion string
	if evt != nil && evt.Detail != nil && evt.Detail.MessageCreateEvent != nil {
		keyVersion = ptr.Val(evt.Detail.MessageCreateEvent.ConversationKeyVersion)
	}
	return newXChatNoticeMessage(evt, &types.MessageNotice{
		Type:       types.MessageNoticeUndecryptable,
		SenderID:   ptr.Val(evt.SenderId),
		KeyVersion: keyVersion,
	}, "")
}

func newXChatNoticeMessage(evt *payload.MessageEvent, notice *types.MessageNotice, keyVersion string) *types.Message {
	seqID := ptr.Val(evt.SequenceId)
	return &types.Message{
		ID:                     seqID,
		Time:                   ptr.Val(evt.CreatedAtMsec),
		SequenceID:             seqID,
		RequestID:              ptr.Val(evt.MessageId),
		ConversationID:         ptr.Val(evt.ConversationId),
		Trusted:                evt.IsTrusted,
		ConversationKeyVersion: keyVersion,
		MessageData: types.MessageData{
			ID:                     seqID,
			Time:                   ptr.Val(evt.CreatedAtMsec),
			SenderID:               ptr.Val(evt.SenderId),
			ConversationKeyVersion: keyVersion,
			Notice:                 notice,
		},
	}
}

// convertXChatMessageEdit converts an XChat MessageEdit to types.MessageEdit.
func convertXChatMessageEdit(evt *payload.MessageEvent, edit *payload.MessageEdit, keyVersion string) *types.MessageEdit {
	targetMsgID := ptr.Val(edit.MessageSequenceId)
	if targetMsgID == "" {
		targetMsgID = ptr.Val(evt.MessageId)
	}
	if targetMsgID == "" {
		targetMsgID = ptr.Val(evt.SequenceId)
	}

	msgData := types.MessageData{
		ID:                     targetMsgID,
		Time:                   ptr.Val(evt.CreatedAtMsec),
		SenderID:               ptr.Val(evt.SenderId),
		Text:                   ptr.Val(edit.UpdatedText),
		ConversationKeyVersion: keyVersion,
	}
	if len(edit.Entities) > 0 {
		msgData.Entities = convertXChatEntities(edit.Entities)
	}

	return (*types.MessageEdit)(&types.Message{
		ID:                     ptr.Val(evt.SequenceId),
		Time:                   ptr.Val(evt.CreatedAtMsec),
		SequenceID:             ptr.Val(evt.SequenceId),
		RequestID:              ptr.Val(evt.MessageId),
		ConversationID:         ptr.Val(evt.ConversationId),
		Trusted:                evt.IsTrusted,
		ConversationKeyVersion: keyVersion,
		MessageData:            msgData,
	})
}

// convertXChatEntities converts XChat RichTextEntity to types.Entities
func convertXChatEntities(entities []*payload.RichTextEntity) *types.Entities {
	result := &types.Entities{
		Hashtags:     []any{},
		Symbols:      []any{},
		UserMentions: []types.UserMention{},
		URLs:         []types.URLs{},
	}

	for _, entity := range entities {
		if entity == nil || entity.Content == nil {
			continue
		}

		startIdx := int(ptr.Val(entity.StartIndex))
		endIdx := int(ptr.Val(entity.EndIndex))
		indices := []int{startIdx, endIdx}

		content := entity.Content

		// Handle different entity types
		if content.Url != nil {
			result.URLs = append(result.URLs, types.URLs{
				Indices: indices,
			})
		}
		if content.Mention != nil {
			result.UserMentions = append(result.UserMentions, types.UserMention{
				Indices: indices,
			})
		}
		if content.Hashtag != nil {
			result.Hashtags = append(result.Hashtags, map[string]any{
				"indices": indices,
			})
		}
		if content.Cashtag != nil {
			result.Symbols = append(result.Symbols, map[string]any{
				"indices": indices,
			})
		}
	}

	return result
}

// convertXChatAttachments converts XChat MessageAttachments to ordered types.Attachments.
func convertXChatAttachments(evt *payload.MessageEvent, attachments []*payload.MessageAttachment) []*types.Attachment {
	result := make([]*types.Attachment, 0, len(attachments))
	var mce *payload.MessageCreateEvent
	if evt != nil && evt.Detail != nil {
		mce = evt.Detail.MessageCreateEvent
	}

	position := 0
	for _, att := range attachments {
		if att == nil {
			continue
		}
		if att.Payment != nil {
			result = append(result, &types.Attachment{XChatKind: xchatAttachmentKind(att)})
			continue
		}
		index := position
		position++

		converted := &types.Attachment{}
		if att.Media != nil {
			media := att.Media
			legacyURL := ptr.Val(media.LegacyMediaUrlHttps)
			if legacyURL == "" {
				legacyURL = ptr.Val(media.LegacyMediaPreviewUrl)
			}
			info := types.AttachmentInfo{
				IDStr:         ptr.Val(media.AttachmentId),
				MediaURLHTTPS: legacyURL,
				MediaHashKey:  ptr.Val(media.MediaHashKey),
				Filename:      ptr.Val(media.Filename),
				FilesizeBytes: ptr.Val(media.FilesizeBytes),
			}

			if media.Dimensions != nil {
				info.OriginalInfo = types.OriginalInfo{
					Width:  int(ptr.Val(media.Dimensions.Width)),
					Height: int(ptr.Val(media.Dimensions.Height)),
				}
			}
			info.VideoInfo.DurationMillis = int(ptr.Val(media.DurationMillis))

			mediaType := payload.MediaType(ptr.Val(media.Type))
			switch mediaType {
			case payload.MediaTypeImage:
				info.Type = "photo"
				converted.Photo = &info
			case payload.MediaTypeGif:
				info.Type = "animated_gif"
				converted.AnimatedGif = &info
			case payload.MediaTypeVideo:
				info.Type = "video"
				converted.Video = &info
			case payload.MediaTypeAudio:
				info.Type = "audio"
				info.AudioOnly = true
				converted.Video = &info
			case payload.MediaTypeFile, payload.MediaTypeSvg:
				info.Type = "file"
				converted.File = &info
			default:
				info.Type = "photo"
				converted.Photo = &info
			}
		}

		if att.Post != nil {
			restID := strings.TrimSpace(ptr.Val(att.Post.RestId))
			postURL := strings.TrimSpace(ptr.Val(att.Post.PostUrl))
			if !isValidPostID(restID) {
				restID = ExtractPostIDFromURL(postURL)
			}
			if postURL == "" && restID != "" {
				postURL = endpoints.BASE_URL + "/i/status/" + restID
			}
			converted.Tweet = &types.AttachmentTweet{
				RestID:      restID,
				ExpandedURL: postURL,
			}
		}

		if att.Url != nil {
			rawURL := strings.TrimSpace(ptr.Val(att.Url.Url))
			displayTitle := strings.TrimSpace(ptr.Val(att.Url.DisplayTitle))
			if att.Url.BannerImageMediaHashKey == nil && displayTitle == "" {
				if postID := extractPostMediaIDFromURL(rawURL); postID != "" {
					converted.Tweet = &types.AttachmentTweet{
						RestID:      postID,
						ExpandedURL: rawURL,
					}
				}
			}
			if converted.Tweet == nil {
				converted.Card = &types.AttachmentCard{
					BindingValues: types.AttachmentCardBinding{
						CardURL: types.AttachmentCardBindingValue{
							StringValue: rawURL,
						},
						Title: types.AttachmentCardBindingValue{
							StringValue: ptr.Val(att.Url.DisplayTitle),
						},
					},
				}
				if att.Url.BannerImageMediaHashKey != nil {
					converted.URLBannerMediaHashKey = ptr.Val(att.Url.BannerImageMediaHashKey.MediaHashKey)
				}
			}
		}

		if att.UnifiedCard != nil {
			rawURL := strings.TrimSpace(ptr.Val(att.UnifiedCard.Url))
			if postID := extractPostMediaIDFromURL(rawURL); postID != "" {
				converted.Tweet = &types.AttachmentTweet{
					RestID:      postID,
					ExpandedURL: rawURL,
				}
			} else {
				converted.Card = &types.AttachmentCard{
					BindingValues: types.AttachmentCardBinding{
						CardURL: types.AttachmentCardBindingValue{
							StringValue: rawURL,
						},
					},
				}
			}
		}

		converted.XChatKind = xchatAttachmentKind(att)

		switch {
		case att.Media != nil:
			converted.XChatKeyInfo = crypto.NewAttachmentKeyInfo(evt, mce, att.Media.AttachmentId, index)
		case att.Url != nil && converted.Card != nil:
			converted.XChatKeyInfo = crypto.NewAttachmentKeyInfo(evt, mce, att.Url.AttachmentId, index)
		}

		result = append(result, converted)
	}

	return result
}

func xchatAttachmentKind(att *payload.MessageAttachment) string {
	switch {
	case att.Media != nil:
		return "media"
	case att.Post != nil:
		return "post"
	case att.Url != nil:
		return "url"
	case att.UnifiedCard != nil:
		return "unified_card"
	case att.Money != nil:
		return "money"
	case att.Jetfuel != nil:
		return "jetfuel"
	case att.Payment != nil:
		return "payment_receipt"
	case att.BotMessage != nil:
		return "bot_message_" + strconv.Itoa(int(ptr.Val(att.BotMessage.Type)))
	default:
		return "unknown"
	}
}

// convertXChatReplyPreview converts XChat ReplyingToPreview to types.ReplyData
func convertXChatReplyPreview(preview *payload.ReplyingToPreview) types.ReplyData {
	if preview == nil {
		return types.ReplyData{}
	}

	// Use SequenceId as primary ID (matches how messages are stored in DB)
	replyID := ptr.Val(preview.ReplyingToMessageSequenceId)
	if replyID == "" {
		replyID = ptr.Val(preview.ReplyingToMessageId)
	}

	senderID := ""
	if preview.SenderId != nil {
		senderID = strconv.FormatInt(*preview.SenderId, 10)
	}

	return types.ReplyData{
		ID:       replyID,
		SenderID: senderID,
		Text:     ptr.Val(preview.MessageText),
	}
}

// convertXChatReactionAdd converts XChat MessageReactionAdd to types.MessageReactionCreate
func convertXChatReactionAdd(evt *payload.MessageEvent, reaction *payload.MessageReactionAdd) *types.MessageReactionCreate {
	emoji := variationselector.FullyQualify(ptr.Val(reaction.Emoji))
	targetMsgID := ptr.Val(reaction.MessageSequenceId)
	if targetMsgID == "" {
		targetMsgID = ptr.Val(evt.MessageId)
	}
	if targetMsgID == "" {
		targetMsgID = ptr.Val(evt.SequenceId)
	}
	return (*types.MessageReactionCreate)(&types.MessageReaction{
		ID:             ptr.Val(evt.SequenceId),
		Time:           ptr.Val(evt.CreatedAtMsec),
		ConversationID: ptr.Val(evt.ConversationId),
		MessageID:      targetMsgID,
		EmojiReaction:  emoji,
		SenderID:       ptr.Val(evt.SenderId),
	})
}

// convertXChatReactionRemove converts XChat MessageReactionRemove to types.MessageReactionDelete
func convertXChatReactionRemove(evt *payload.MessageEvent, reaction *payload.MessageReactionRemove) *types.MessageReactionDelete {
	emoji := variationselector.FullyQualify(ptr.Val(reaction.Emoji))
	targetMsgID := ptr.Val(reaction.MessageSequenceId)
	if targetMsgID == "" {
		targetMsgID = ptr.Val(evt.MessageId)
	}
	if targetMsgID == "" {
		targetMsgID = ptr.Val(evt.SequenceId)
	}
	return (*types.MessageReactionDelete)(&types.MessageReaction{
		ID:             ptr.Val(evt.SequenceId),
		Time:           ptr.Val(evt.CreatedAtMsec),
		ConversationID: ptr.Val(evt.ConversationId),
		MessageID:      targetMsgID,
		EmojiReaction:  emoji,
		SenderID:       ptr.Val(evt.SenderId),
	})
}

// convertXChatMarkReadEvent converts XChat MarkConversationReadEvent to types.ConversationRead
func convertXChatMarkReadEvent(evt *payload.MessageEvent, read *payload.MarkConversationReadEvent) *types.ConversationRead {
	readAt := ptr.Val(evt.CreatedAtMsec)
	if read.SeenAtMillis != nil {
		readAt = strconv.FormatInt(*read.SeenAtMillis, 10)
	}
	return &types.ConversationRead{
		ID:              ptr.Val(evt.SequenceId),
		Time:            readAt,
		ConversationID:  ptr.Val(evt.ConversationId),
		LastReadEventID: ptr.Val(read.SeenUntilSequenceId),
		SenderID:        ptr.Val(evt.SenderId),
	}
}

// convertXChatMessageDelete converts XChat MessageDeleteEvent to types.MessageDelete
func convertXChatMessageDelete(evt *payload.MessageEvent, del *payload.MessageDeleteEvent) *types.MessageDelete {
	messages := make([]types.MessagesDeleted, len(del.SequenceIds))
	for i, seqID := range del.SequenceIds {
		messages[i] = types.MessagesDeleted{
			MessageID:            seqID,
			MessageCreateEventID: seqID,
		}
	}

	return &types.MessageDelete{
		ID:             ptr.Val(evt.SequenceId),
		Time:           ptr.Val(evt.CreatedAtMsec),
		ConversationID: ptr.Val(evt.ConversationId),
		Messages:       messages,
		OnlyForMe:      payload.DeleteMessageAction(ptr.Val(del.DeleteMessageAction)) == payload.DeleteMessageActionDeleteForSelf,
	}
}

// convertXChatConversationDelete converts XChat ConversationDeleteEvent to types.ConversationDelete
func convertXChatConversationDelete(evt *payload.MessageEvent, del *payload.ConversationDeleteEvent) *types.ConversationDelete {
	return &types.ConversationDelete{
		ID:             ptr.Val(evt.SequenceId),
		Time:           ptr.Val(evt.CreatedAtMsec),
		ConversationID: ptr.Val(del.ConversationId),
	}
}

// convertXChatGroupMemberAdd converts XChat GroupMemberAddChange to types.ParticipantsJoin
func convertXChatGroupMemberAdd(evt *payload.MessageEvent, add *payload.GroupMemberAddChange) *types.ParticipantsJoin {
	participants := make([]types.Participant, len(add.MemberIds))
	for i, memberID := range add.MemberIds {
		participants[i] = types.Participant{
			UserID: memberID,
		}
	}

	return &types.ParticipantsJoin{
		ID:             ptr.Val(evt.SequenceId),
		Time:           ptr.Val(evt.CreatedAtMsec),
		ConversationID: ptr.Val(evt.ConversationId),
		SenderID:       ptr.Val(evt.SenderId),
		Participants:   participants,
	}
}

// convertXChatGroupMemberRemove converts XChat GroupMemberRemoveChange to types.ParticipantsLeave
func convertXChatGroupMemberRemove(evt *payload.MessageEvent, remove *payload.GroupMemberRemoveChange) *types.ParticipantsLeave {
	participants := make([]types.Participant, len(remove.MemberIds))
	for i, memberID := range remove.MemberIds {
		participants[i] = types.Participant{
			UserID: memberID,
		}
	}

	return &types.ParticipantsLeave{
		ID:             ptr.Val(evt.SequenceId),
		Time:           ptr.Val(evt.CreatedAtMsec),
		ConversationID: ptr.Val(evt.ConversationId),
		Participants:   participants,
	}
}

// convertXChatGroupTitleChange converts XChat GroupTitleChange to types.ConversationNameUpdate
func convertXChatGroupTitleChange(evt *payload.MessageEvent, title *payload.GroupTitleChange) *types.ConversationNameUpdate {
	customTitle := ptr.Val(title.CustomTitle)
	// Group names are encrypted with the conversation secretbox key. Prefix the key
	// version so the connector can decrypt even if it doesn't have the latest key.
	if keyVersion := ptr.Val(title.ConversationKeyVersion); keyVersion != "" && customTitle != "" && !strings.Contains(customTitle, ":") {
		customTitle = keyVersion + ":" + customTitle
	}
	return &types.ConversationNameUpdate{
		ID:               ptr.Val(evt.SequenceId),
		Time:             ptr.Val(evt.CreatedAtMsec),
		ConversationID:   ptr.Val(evt.ConversationId),
		ConversationName: customTitle,
		ByUserID:         ptr.Val(evt.SenderId),
	}
}

func convertXChatGroupAdminChange(evt *payload.MessageEvent, adminIDs []string, isAdmin bool) *types.XChatGroupAdminChange {
	return &types.XChatGroupAdminChange{
		ID:             ptr.Val(evt.SequenceId),
		Time:           ptr.Val(evt.CreatedAtMsec),
		ConversationID: ptr.Val(evt.ConversationId),
		SenderID:       ptr.Val(evt.SenderId),
		AdminIDs:       adminIDs,
		IsAdmin:        isAdmin,
	}
}

// convertXChatGroupAvatarChange converts XChat GroupAvatarUrlChange to types.ConversationAvatarUpdate
func convertXChatGroupAvatarChange(evt *payload.MessageEvent, avatar *payload.GroupAvatarUrlChange) *types.ConversationAvatarUpdate {
	return &types.ConversationAvatarUpdate{
		ID:                           ptr.Val(evt.SequenceId),
		Time:                         ptr.Val(evt.CreatedAtMsec),
		ConversationID:               ptr.Val(evt.ConversationId),
		ConversationAvatarImageHttps: ptr.Val(avatar.CustomAvatarUrl),
		ConversationKeyVersion:       ptr.Val(avatar.ConversationKeyVersion),
		ByUserID:                     ptr.Val(evt.SenderId),
	}
}

// convertXChatTypingEvent converts XChat MessageTypingEvent to a typing notification
func convertXChatTypingEvent(evt *payload.MessageEvent, typing *payload.MessageTypingEvent) (conversationID, senderID string) {
	if typing.ConversationId != nil {
		conversationID = *typing.ConversationId
	} else {
		conversationID = ptr.Val(evt.ConversationId)
	}
	senderID = ptr.Val(evt.SenderId)
	return
}

// ConvertXChatUserToUser converts an XChatUser from the initial inbox response
// to a types.User for cache compatibility with existing code.
func ConvertXChatUserToUser(xu *response.XChatUser) *types.User {
	if xu == nil {
		return nil
	}

	user := &types.User{
		IDStr: xu.RestID,
	}

	if xu.Core != nil {
		user.Name = xu.Core.Name
		user.ScreenName = xu.Core.ScreenName
	}

	if xu.Avatar != nil {
		user.ProfileImageURLHTTPS = xu.Avatar.ImageURL
	}

	if xu.Verification != nil {
		user.Verified = xu.Verification.Verified
		user.IsBlueVerified = xu.Verification.IsBlueVerified
	}

	if xu.Privacy != nil {
		user.Protected = xu.Privacy.Protected
	}

	return user
}

// XChatConversationTTLChangeFromEvent returns the disappearing timer change in a message event, if it is one.
func XChatConversationTTLChangeFromEvent(evt *payload.MessageEvent) *types.XChatConversationTTLChange {
	if evt == nil || evt.Detail == nil || evt.Detail.ConversationMetadataChangeEvent == nil {
		return nil
	}
	change := evt.Detail.ConversationMetadataChangeEvent.ConversationMetadataChange
	if change == nil || (change.MessageDurationChange == nil && change.MessageDurationRemove == nil) {
		return nil
	}
	ttlChange := &types.XChatConversationTTLChange{
		ID:             ptr.Val(evt.SequenceId),
		ConversationID: ptr.Val(evt.ConversationId),
		SenderID:       ptr.Val(evt.SenderId),
		Timestamp:      methods.ParseMsecTimestamp(ptr.Val(evt.CreatedAtMsec)),
	}
	if change.MessageDurationChange != nil {
		ttlChange.TTL = time.Duration(ptr.Val(change.MessageDurationChange.TtlMsec)) * time.Millisecond
	}
	return ttlChange
}

func HasForwardedText(fwd *payload.ForwardedMessage) bool {
	return fwd != nil && ptr.Val(fwd.MessageText) != ""
}

// ComposeForwardedText puts the forwarded text first and the sender's own comment after it, like X does.
func ComposeForwardedText(fwdText string, fwdEntities *types.Entities, text string, entities *types.Entities) (string, *types.Entities) {
	if fwdText == "" {
		return text, entities
	} else if text == "" {
		return fwdText, fwdEntities
	}
	prefix := fwdText + "\n\n"
	offset := utf8.RuneCountInString(prefix)
	combined := &types.Entities{}
	for _, src := range []*types.Entities{fwdEntities, entities} {
		if src == nil {
			continue
		}
		shift := 0
		if src == entities {
			shift = offset
		}
		for _, url := range src.URLs {
			url.Indices = shiftIndices(url.Indices, shift)
			combined.URLs = append(combined.URLs, url)
		}
		for _, mention := range src.UserMentions {
			mention.Indices = shiftIndices(mention.Indices, shift)
			combined.UserMentions = append(combined.UserMentions, mention)
		}
		combined.Hashtags = append(combined.Hashtags, shiftIndexedEntities(src.Hashtags, shift)...)
		combined.Symbols = append(combined.Symbols, shiftIndexedEntities(src.Symbols, shift)...)
		combined.Media = append(combined.Media, src.Media...)
	}
	return prefix + text, combined
}

func shiftIndices(indices []int, shift int) []int {
	shifted := make([]int, len(indices))
	for i, idx := range indices {
		shifted[i] = idx + shift
	}
	return shifted
}

func shiftIndexedEntities(entities []any, shift int) []any {
	shifted := make([]any, 0, len(entities))
	for _, entity := range entities {
		if m, ok := entity.(map[string]any); ok {
			if indices, ok := m["indices"].([]int); ok {
				copied := make(map[string]any, len(m))
				for k, v := range m {
					copied[k] = v
				}
				copied["indices"] = shiftIndices(indices, shift)
				entity = copied
			}
		}
		shifted = append(shifted, entity)
	}
	return shifted
}
