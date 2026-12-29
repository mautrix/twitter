package twittermeow

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"go.mau.fi/util/ptr"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/crypto"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/methods"
)

func (c *Client) SendXChatReadReceipt(ctx context.Context, conversationID, lastReadEventID string, readAt time.Time) error {
	if conversationID == "" {
		return errors.New("conversation ID is required")
	}
	if lastReadEventID == "" {
		return errors.New("last read event ID is required")
	}

	createdAt := time.Now()
	if readAt.IsZero() {
		readAt = createdAt
	}

	senderID := c.GetCurrentUserID()
	if senderID == "" {
		return errors.New("sender ID is required")
	}

	conversationToken, err := c.ensureConversationToken(ctx, conversationID)
	if err != nil {
		return err
	}

	keyPair, err := c.keyManager.GetOwnSigningKey(ctx)
	if err != nil {
		return fmt.Errorf("get signing key: %w", err)
	}
	event, err := buildXChatReadReceiptEvent(
		uuid.NewString(), senderID, conversationID, conversationToken,
		lastReadEventID, createdAt, readAt, keyPair,
	)
	if err != nil {
		return err
	}

	return c.sendMessageEventMutation(ctx, event)
}

func (c *Client) SendXChatMarkConversationUnread(ctx context.Context, conversationID string) error {
	senderID := c.GetCurrentUserID()
	if conversationID == "" || senderID == "" {
		return errors.New("conversation and sender IDs are required")
	}
	conversationToken, err := c.ensureConversationToken(ctx, conversationID)
	if err != nil {
		return err
	}
	keyPair, err := c.keyManager.GetOwnSigningKey(ctx)
	if err != nil {
		return fmt.Errorf("get signing key: %w", err)
	} else if keyPair == nil || keyPair.SigningKey == nil || keyPair.KeyVersion == "" {
		return errors.New("complete signing key is required")
	}
	messageID := uuid.NewString()
	signature, err := crypto.SignMarkConversationUnreadEvent(keyPair.SigningKey, messageID, senderID, conversationID)
	if err != nil {
		return fmt.Errorf("sign mark unread: %w", err)
	}
	signingPublicKey, err := crypto.EncodePublicKeySPKI(&keyPair.SigningKey.PublicKey)
	if err != nil {
		return fmt.Errorf("encode signing public key: %w", err)
	}
	createdAtMsec := strconv.FormatInt(time.Now().UnixMilli(), 10)
	sigVersion := crypto.SignatureVersion7
	return c.sendMessageEventMutation(ctx, &payload.MessageEvent{
		MessageId:         &messageID,
		SenderId:          &senderID,
		ConversationId:    &conversationID,
		ConversationToken: &conversationToken,
		CreatedAtMsec:     &createdAtMsec,
		Detail: &payload.MessageEventDetail{
			MarkConversationUnreadEvent: &payload.MarkConversationUnreadEvent{},
		},
		MessageEventSignature: &payload.MessageEventSignature{
			Signature:        &signature,
			PublicKeyVersion: &keyPair.KeyVersion,
			SignatureVersion: &sigVersion,
			SigningPublicKey: &signingPublicKey,
		},
	})
}

func buildXChatReadReceiptEvent(
	messageID, senderID, conversationID, conversationToken, lastReadEventID string,
	createdAt, seenAt time.Time,
	keyPair *crypto.SigningKeyPair,
) (*payload.MessageEvent, error) {
	if keyPair == nil || keyPair.SigningKey == nil || keyPair.KeyVersion == "" {
		return nil, errors.New("complete signing key is required")
	}

	seenAtMillis := seenAt.UnixMilli()
	createdAtMsec := strconv.FormatInt(createdAt.UnixMilli(), 10)
	signature, err := crypto.SignMarkConversationReadEvent(
		keyPair.SigningKey,
		messageID,
		senderID,
		conversationID,
		lastReadEventID,
		seenAtMillis,
	)
	if err != nil {
		return nil, fmt.Errorf("sign read receipt: %w", err)
	}
	signingPublicKey, err := crypto.EncodePublicKeySPKI(&keyPair.SigningKey.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("encode signing public key: %w", err)
	}

	sigVersion := crypto.SignatureVersion7
	return &payload.MessageEvent{
		MessageId:         &messageID,
		SenderId:          &senderID,
		ConversationId:    &conversationID,
		ConversationToken: &conversationToken,
		CreatedAtMsec:     &createdAtMsec,
		Detail: &payload.MessageEventDetail{
			MarkConversationReadEvent: &payload.MarkConversationReadEvent{
				SeenUntilSequenceId: &lastReadEventID,
				SeenAtMillis:        &seenAtMillis,
			},
		},
		MessageEventSignature: &payload.MessageEventSignature{
			Signature:        &signature,
			PublicKeyVersion: &keyPair.KeyVersion,
			SignatureVersion: &sigVersion,
			SigningPublicKey: &signingPublicKey,
		},
	}, nil
}

func (c *Client) ensureConversationToken(ctx context.Context, conversationID string) (string, error) {
	token, err := c.keyManager.GetConversationToken(ctx, conversationID)
	if err == nil {
		return token, nil
	}
	if err != nil && !errors.Is(err, crypto.ErrKeyNotFound) {
		return "", fmt.Errorf("get conversation token: %w", err)
	}

	if err := c.refreshConversationToken(ctx, conversationID); err != nil && !errors.Is(err, crypto.ErrKeyNotFound) {
		return "", err
	}

	token, err = c.keyManager.GetConversationToken(ctx, conversationID)
	if err != nil {
		return "", fmt.Errorf("get conversation token: %w", err)
	}
	return token, nil
}

func (c *Client) refreshConversationToken(ctx context.Context, conversationID string) error {
	vars := payload.NewInboxPageConversationDataQueryVariables(conversationID, false)
	resp, err := c.GetConversationData(ctx, vars)
	if err != nil {
		return fmt.Errorf("fetch conversation data: %w", err)
	}

	item, err := resp.Item(conversationID)
	if err != nil {
		return err
	}
	encoded := make([]string, 0, len(item.LatestMessageEvents)+len(item.EncodedMessageEvents)+len(item.LatestConversationKeyChangeEvents)+2)
	encoded = append(encoded, item.LatestMessageEvents...)
	encoded = append(encoded, item.EncodedMessageEvents...)
	encoded = append(encoded, item.LatestConversationKeyChangeEvents...)
	if item.LatestNotifiableMessageCreateEvent != "" {
		encoded = append(encoded, item.LatestNotifiableMessageCreateEvent)
	}
	if item.ConversationDetail.LatestGroupTitleChangeMessageEvent != "" {
		encoded = append(encoded, item.ConversationDetail.LatestGroupTitleChangeMessageEvent)
	}
	for _, readEvt := range item.LatestReadEventsPerParticipant {
		encoded = append(encoded, readEvt.LatestMarkConversationReadEvent)
	}

	for _, encodedEvt := range encoded {
		err := c.putConversationTokenFromEncodedEvent(ctx, conversationID, encodedEvt)
		if err == nil {
			return nil
		}
		if !errors.Is(err, crypto.ErrKeyNotFound) {
			return err
		}
	}

	return crypto.ErrKeyNotFound
}

func (c *Client) putConversationTokenFromEncodedEvent(ctx context.Context, conversationID, encoded string) error {
	if encoded == "" {
		return crypto.ErrKeyNotFound
	}
	evt, err := DecodeMessageEvent(encoded)
	if err != nil {
		return crypto.ErrKeyNotFound
	}
	if evt == nil || evt.ConversationToken == nil || *evt.ConversationToken == "" {
		return crypto.ErrKeyNotFound
	}
	if evt.ConversationId != nil && *evt.ConversationId != "" {
		conversationID = *evt.ConversationId
	}
	return c.keyManager.PutConversationToken(ctx, conversationID, *evt.ConversationToken)
}

// getSelfConversationID returns the user's self-conversation ID (user_id:user_id format).
func (c *Client) getSelfConversationID() string {
	userID := c.GetCurrentUserID()
	return userID + ":" + userID
}

// SendXChatPinConversation pins a conversation via XChat.
func (c *Client) SendXChatPinConversation(ctx context.Context, targetConversationID string) error {
	if targetConversationID == "" {
		return errors.New("target conversation ID is required")
	}

	selfConvID := c.getSelfConversationID()

	messageID := uuid.NewString()

	builder := crypto.NewMessageBuilder(c.keyManager, c.GetCurrentUserID()).
		SetMessageID(messageID).
		SetConversationID(selfConvID).
		SetPinConversation(targetConversationID)

	_, err := c.sendBuiltMessage(ctx, builder, selfConvID, messageID)
	return err
}

// SendXChatUnpinConversation unpins a conversation via XChat.
func (c *Client) SendXChatUnpinConversation(ctx context.Context, targetConversationID string) error {
	if targetConversationID == "" {
		return errors.New("target conversation ID is required")
	}

	selfConvID := c.getSelfConversationID()

	messageID := uuid.NewString()

	builder := crypto.NewMessageBuilder(c.keyManager, c.GetCurrentUserID()).
		SetMessageID(messageID).
		SetConversationID(selfConvID).
		SetUnpinConversation(targetConversationID)

	_, err := c.sendBuiltMessage(ctx, builder, selfConvID, messageID)
	return err
}

// SendXChatTypingNotification sends a typing indicator via XChat WebSocket.
func (c *Client) SendXChatTypingNotification(ctx context.Context, conversationID string) error {
	if conversationID == "" {
		return errors.New("conversation ID is required")
	}

	conversationToken, err := c.ensureConversationToken(ctx, conversationID)
	if err != nil {
		return err
	}

	senderID := c.GetCurrentUserID()
	if senderID == "" {
		return errors.New("sender ID is required")
	}

	messageID := uuid.NewString()
	createdAtMsec := strconv.FormatInt(time.Now().UnixMilli(), 10)

	event := &payload.MessageEvent{
		MessageId:         &messageID,
		SenderId:          &senderID,
		ConversationId:    &conversationID,
		ConversationToken: &conversationToken,
		CreatedAtMsec:     &createdAtMsec,
		Detail: &payload.MessageEventDetail{
			MessageTypingEvent: &payload.MessageTypingEvent{
				ConversationId: &conversationID,
			},
		},
	}

	return c.SendXChatPayload(ctx, &payload.Message{MessageEvent: event})
}

func UnwrapOwnConversationKey(participantKeys []*payload.ConversationParticipantKey, ownUserID string, signingKey *crypto.SigningKeyPair) ([]byte, string, int, error) {
	if signingKey == nil || signingKey.DecryptKeyB64 == "" {
		return nil, "", 0, errors.New("own XChat decryption key is missing")
	}
	var matchingVersion, fallback []*payload.ConversationParticipantKey
	ownKeyCount := 0
	for _, pk := range participantKeys {
		if pk == nil || ptr.Val(pk.UserId) != ownUserID {
			continue
		}
		ownKeyCount++
		if ptr.Val(pk.EncryptedConversationKey) == "" {
			continue
		}
		if signingKey.KeyVersion != "" && ptr.Val(pk.PublicKeyVersion) == signingKey.KeyVersion {
			matchingVersion = append(matchingVersion, pk)
		} else {
			fallback = append(fallback, pk)
		}
	}
	candidates := append(matchingVersion, fallback...)
	if len(candidates) == 0 {
		return nil, "", ownKeyCount, nil
	}
	var lastErr error
	var lastPubKeyVersion string
	matchingNotForUs := false
	for i, pk := range candidates {
		pubKeyVersion := ptr.Val(pk.PublicKeyVersion)
		convKeyBytes, err := crypto.UnwrapConversationKey(ptr.Val(pk.EncryptedConversationKey), signingKey.DecryptKeyB64)
		if err == nil {
			return convKeyBytes, pubKeyVersion, ownKeyCount, nil
		}
		isMatching := i < len(matchingVersion)
		if isMatching && errors.Is(err, crypto.ErrKeyNotForUs) {
			matchingNotForUs = true
			lastErr = err
			lastPubKeyVersion = pubKeyVersion
			continue
		}
		if matchingNotForUs {
			continue
		}
		if lastErr == nil || (errors.Is(lastErr, crypto.ErrKeyNotForUs) && !errors.Is(err, crypto.ErrKeyNotForUs)) {
			lastErr = err
			lastPubKeyVersion = pubKeyVersion
		}
	}
	return nil, lastPubKeyVersion, ownKeyCount, lastErr
}

// RefreshConversationKeys fetches conversation data and processes key change events.
// Called when message decryption fails due to missing keys.
// Also invokes the conversation data callback (if set) to sync room data.
func (c *Client) RefreshConversationKeys(ctx context.Context, conversationID string) error {
	fetchErr, storeErr, eventErr := c.refreshConversationKeys(ctx, conversationID)
	if fetchErr != nil {
		return fetchErr
	}
	return errors.Join(storeErr, eventErr)
}

func (c *Client) refreshConversationKeys(ctx context.Context, conversationID string) (fetchErr, storeErr, eventErr error) {
	vars := payload.NewInboxPageConversationDataQueryVariables(conversationID, true)
	resp, err := c.GetConversationData(ctx, vars)
	if err != nil {
		return fmt.Errorf("fetch conversation data: %w", err), nil, nil
	}

	item, err := resp.Item(conversationID)
	if err != nil {
		return fmt.Errorf("fetch conversation data: %w", err), nil, nil
	}

	// Sync room data even if one key event was malformed: the response may still
	// contain complete member/profile data and other usable keys.
	storeErr, eventErr = c.processKeyChangeEventsFromItem(ctx, conversationID, &item)
	c.notifyConversationDataRefresh(ctx, conversationID, item)
	return nil, storeErr, eventErr
}

func (c *Client) notifyConversationDataRefresh(ctx context.Context, conversationID string, item response.XChatInboxItem) {
	callback := c.onConversationDataRefresh
	if callback == nil {
		return
	}
	// Room refresh may queue on the portal currently converting this message, so never wait inline.
	go callback(ctx, conversationID, &item)
}

func (c *Client) processKeyChangeEventsFromItem(ctx context.Context, conversationID string, item *response.XChatInboxItem) (storeErr, eventErr error) {
	if conversationID == "" {
		return errors.New("conversation ID is empty"), nil
	}
	if item == nil || len(item.LatestConversationKeyChangeEvents)+len(item.EncodedMessageEvents) == 0 {
		return nil, nil
	}

	signingKey, err := c.keyManager.GetOwnSigningKey(ctx)
	if err != nil {
		return fmt.Errorf("get signing key: %w", err), nil
	}
	if signingKey == nil || signingKey.DecryptKeyB64 == "" {
		return errors.New("own XChat decryption key is missing"), nil
	}
	ownUserID := c.GetCurrentUserID()
	if ownUserID == "" {
		return fmt.Errorf("current user ID is empty"), nil
	}

	var storeErrs, eventErrs []error
	keyEventCount := len(item.LatestConversationKeyChangeEvents)
	encodedEvents := make([]string, 0, keyEventCount+len(item.EncodedMessageEvents))
	encodedEvents = append(encodedEvents, item.LatestConversationKeyChangeEvents...)
	encodedEvents = append(encodedEvents, item.EncodedMessageEvents...)
	for index, encoded := range encodedEvents {
		fromKeyList := index < keyEventCount
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			if fromKeyList {
				eventErrs = append(eventErrs, fmt.Errorf("decode conversation key event %d: %w", index, err))
			}
			continue
		}
		var evt payload.MessageEvent
		if err := payload.Decode(data, &evt); err != nil {
			if fromKeyList {
				eventErrs = append(eventErrs, fmt.Errorf("decode conversation key event %d thrift: %w", index, err))
			}
			continue
		}
		if evt.Detail == nil {
			if fromKeyList {
				eventErrs = append(eventErrs, fmt.Errorf("conversation key event %d has no detail", index))
			}
			continue
		}
		eventConversationID := ptr.Val(evt.ConversationId)
		if eventConversationID != "" && eventConversationID != conversationID {
			if fromKeyList {
				eventErrs = append(eventErrs, fmt.Errorf("conversation key event %d belongs to a different conversation", index))
			}
			continue
		}
		ckce := evt.Detail.ConversationKeyChangeEvent
		if ckce == nil {
			continue
		}

		keyVersion := ptr.Val(ckce.ConversationKeyVersion)
		convKeyBytes, ourPublicKeyVersion, ownKeyCount, err := UnwrapOwnConversationKey(ckce.ConversationParticipantKeys, ownUserID, signingKey)
		if err == nil && len(convKeyBytes) == 0 {
			continue
		}
		if errors.Is(err, crypto.ErrKeyNotForUs) {
			c.Logger.Debug().
				Str("conversation_id", conversationID).
				Str("key_version", keyVersion).
				Str("public_key_version", ourPublicKeyVersion).
				Str("own_public_key_version", signingKey.KeyVersion).
				Int("own_key_count", ownKeyCount).
				Msg("Conversation key in key change event is not encrypted for our key pair")
			if keyVersion != "" {
				if putErr := c.keyManager.PutConversationKeyNotForUs(ctx, conversationID, keyVersion); putErr != nil {
					storeErrs = append(storeErrs, fmt.Errorf("store conversation key event %d: %w", index, putErr))
				}
				continue
			}
			err = fmt.Errorf("public key version %q, own public key version %q, %d keys for us: %w", ourPublicKeyVersion, signingKey.KeyVersion, ownKeyCount, err)
		}
		if err != nil {
			eventErrs = append(eventErrs, fmt.Errorf("unwrap conversation key event %d: %w", index, err))
			continue
		}
		if keyVersion == "" {
			eventErrs = append(eventErrs, fmt.Errorf("conversation key event %d has no key version", index))
			continue
		}
		keyCreatedAt := methods.ParseMsecTimestamp(ptr.Val(evt.CreatedAtMsec))
		if keyCreatedAt.IsZero() {
			c.Logger.Warn().
				Str("conversation_id", conversationID).
				Str("key_version", keyVersion).
				Str("created_at_msec", ptr.Val(evt.CreatedAtMsec)).
				Msg("Skipping conversation key update without valid XChat timestamp")
			eventErrs = append(eventErrs, fmt.Errorf("conversation key event %d has no valid timestamp", index))
			continue
		}

		err = c.keyManager.PutConversationKey(ctx, &crypto.ConversationKey{
			ConversationID: conversationID,
			KeyVersion:     keyVersion,
			Key:            convKeyBytes,
			CreatedAt:      keyCreatedAt,
		})
		if err != nil {
			storeErrs = append(storeErrs, fmt.Errorf("store conversation key event %d: %w", index, err))
		}
	}
	return errors.Join(storeErrs...), errors.Join(eventErrs...)
}
