package connector

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/crypto"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/methods"
)

var (
	_ bridgev2.BackfillingNetworkAPI           = (*TwitterClient)(nil)
	_ bridgev2.BackfillingNetworkAPIWithLimits = (*TwitterClient)(nil)
)

const xchatBackfillMaxInt = "9223372036854775807"
const restFallbackCursorPrefix = "rest_fallback:"
const restPaginationCursorPrefix = "rest_cursor:"

func (tc *TwitterClient) GetBackfillMaxBatchCount(_ context.Context, portal *bridgev2.Portal, _ *database.BackfillTask) int {
	overrideKey := "dm"
	if strings.HasPrefix(ParsePortalID(portal.PortalKey.ID), "g") {
		overrideKey = "group_dm"
	}
	return portal.Bridge.Config.Backfill.Queue.GetOverride(overrideKey)
}

type restBackfillCursorMode int

const (
	restBackfillCursorModeRaw restBackfillCursorMode = iota
	restBackfillCursorModeFallback
	restBackfillCursorModePagination
)

func parseRESTBackfillCursorMode(cursor networkid.PaginationCursor) restBackfillCursorMode {
	cursorStr := string(cursor)
	switch {
	case strings.HasPrefix(cursorStr, restFallbackCursorPrefix):
		return restBackfillCursorModeFallback
	case strings.HasPrefix(cursorStr, restPaginationCursorPrefix):
		return restBackfillCursorModePagination
	default:
		return restBackfillCursorModeRaw
	}
}

func prepareRESTBackfillFetchParams(
	fetchParams bridgev2.FetchMessagesParams,
	mode restBackfillCursorMode,
) bridgev2.FetchMessagesParams {
	restParams := fetchParams
	switch mode {
	case restBackfillCursorModeFallback:
		restParams.Cursor = networkid.PaginationCursor(strings.TrimPrefix(string(fetchParams.Cursor), restFallbackCursorPrefix))
	case restBackfillCursorModePagination:
		restParams.Cursor = networkid.PaginationCursor(strings.TrimPrefix(string(fetchParams.Cursor), restPaginationCursorPrefix))
	}
	return restParams
}

func (tc *TwitterClient) fetchRESTMessagesForCursorMode(
	ctx context.Context,
	conversationID string,
	fetchParams bridgev2.FetchMessagesParams,
	mode restBackfillCursorMode,
) (*bridgev2.FetchMessagesResponse, error) {
	restResp, err := tc.fetchRESTMessages(ctx, conversationID, prepareRESTBackfillFetchParams(fetchParams, mode))
	if err != nil {
		return nil, err
	}
	return ensureRESTFallbackCursor(restResp), nil
}

func (tc *TwitterClient) FetchMessages(ctx context.Context, fetchParams bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	conversationID := ParsePortalID(fetchParams.Portal.PortalKey.ID)
	meta := fetchParams.Portal.Metadata.(*PortalMetadata)
	cursorMode := parseRESTBackfillCursorMode(fetchParams.Cursor)

	// XChat history pages include missing key-change events, so a stored
	// conversation token is enough to bootstrap keys for encrypted backfill.
	if !meta.CanBackfillXChat() {
		return tc.fetchRESTMessagesForCursorMode(ctx, conversationID, fetchParams, cursorMode)
	}

	// Prefixed cursors indicate an in-progress XChat -> REST transition.
	if cursorMode != restBackfillCursorModeRaw {
		return tc.fetchRESTMessagesForCursorMode(ctx, conversationID, fetchParams, cursorMode)
	}

	if fetchParams.Forward {
		return tc.fetchXChatForwardCatchup(ctx, conversationID, fetchParams)
	}

	// Priority: Cursor > AnchorMessage > xchatBackfillMaxInt
	var minSeqID string
	var cursorSource string
	if fetchParams.Cursor != "" {
		minSeqID = string(fetchParams.Cursor)
		cursorSource = "cursor"
	} else if fetchParams.AnchorMessage != nil {
		minSeqID = ParseMessageID(fetchParams.AnchorMessage.ID)
		cursorSource = "anchor_message"
	} else {
		// No cursor or anchor - fetch from the beginning (max int = oldest first)
		minSeqID = xchatBackfillMaxInt
		cursorSource = "max_int"
	}

	zerolog.Ctx(ctx).Info().
		Str("conversation_id", conversationID).
		Bool("forward", fetchParams.Forward).
		Str("cursor", minSeqID).
		Str("cursor_source", cursorSource).
		Int("count", fetchParams.Count).
		Msg("XChat backfill requested")

	if minSeqID == "" {
		return &bridgev2.FetchMessagesResponse{HasMore: false}, nil
	}
	if _, err := strconv.ParseUint(minSeqID, 10, 64); err != nil {
		return nil, fmt.Errorf("oldest message id is not numeric (cannot use for XChat backfill): %q", minSeqID)
	}

	count := fetchParams.Count
	if count <= 0 {
		count = 50
	}

	parsed, err := tc.fetchXChatPage(ctx, fetchParams.Portal, conversationID, minSeqID, count, nil, false)
	if err != nil {
		return nil, err
	}
	msgs := parsed.messages
	nextCursor := parsed.nextCursor

	hasMore := parsed.pageHasMore
	if nextCursor == "" || nextCursor == string(fetchParams.Cursor) {
		// Nothing decodable on the page or the server returned the same page
		// again; there is no cursor to paginate further with.
		hasMore = false
	}

	xchatResp := &bridgev2.FetchMessagesResponse{
		Messages: msgs,
		Cursor:   networkid.PaginationCursor(nextCursor),
		HasMore:  hasMore,
	}
	dedupeUndecryptableNotices(ctx, fetchParams.Portal, xchatResp)
	if hasMore {
		return xchatResp, nil
	}

	// If XChat is exhausted but returned a final page, schedule one more batch at the
	// terminal cursor so the next call can attempt REST fallback for legacy history.
	// Guard against loops by not reusing the same cursor repeatedly.
	if len(msgs) > 0 && nextCursor != "" && string(fetchParams.Cursor) != nextCursor {
		zerolog.Ctx(ctx).Debug().
			Str("conversation_id", conversationID).
			Str("xchat_terminal_cursor", nextCursor).
			Int("xchat_message_count", len(msgs)).
			Msg("XChat backfill exhausted, scheduling REST fallback on next batch")
		xchatResp.Cursor = networkid.PaginationCursor(restFallbackCursorPrefix + nextCursor)
		xchatResp.HasMore = true
		return xchatResp, nil
	}

	zerolog.Ctx(ctx).Debug().
		Str("conversation_id", conversationID).
		Str("cursor", string(fetchParams.Cursor)).
		Bool("had_xchat_messages", len(msgs) > 0).
		Bool("page_has_more", parsed.pageHasMore).
		Int("encoded_event_count", parsed.encodedEventCount).
		Msg("XChat backfill exhausted, attempting REST fallback")
	restResp, err := tc.fetchRESTMessagesForCursorMode(ctx, conversationID, fetchParams, restBackfillCursorModeFallback)
	if err != nil {
		return nil, err
	}
	return restResp, nil
}

type xchatForwardCatchupOptions struct {
	PageSize        int
	MaxMessages     int
	MaxPages        int
	RequireComplete bool
}

type xchatForwardPageFetcher func(context.Context, string, int) (*parsedXChatPage, error)

type xchatBundledBackfill struct {
	item      *response.XChatInboxItem
	fullInbox bool
}

func xchatInboxItemEncodedEvents(item *response.XChatInboxItem) []string {
	if item == nil {
		return nil
	}
	encoded := make([]string, 0, len(item.LatestMessageEvents)+len(item.EncodedMessageEvents))
	encoded = append(encoded, item.LatestMessageEvents...)
	encoded = append(encoded, item.EncodedMessageEvents...)
	return encoded
}

func portalCanPaginateBackwards(portal *bridgev2.Portal) bool {
	return portal != nil && portal.Bridge != nil && portal.Bridge.Config != nil && portal.Bridge.Config.Backfill.Queue.AnyEnabled()
}

func (tc *TwitterClient) canUseBundledXChatItem(
	ctx context.Context,
	portal *bridgev2.Portal,
	conversationID string,
	item *response.XChatInboxItem,
	inboxExhausted bool,
) bool {
	var unreadThreshold time.Duration
	if !inboxExhausted {
		if !portalCanPaginateBackwards(portal) {
			return false
		}
		unreadThreshold = time.Duration(portal.Bridge.Config.Backfill.UnreadHoursThreshold) * time.Hour
		if unreadThreshold <= 0 {
			return false
		}
	}
	for _, enc := range item.LatestConversationKeyChangeEvents {
		evt, err := twittermeow.DecodeMessageEvent(enc)
		if err != nil || !normalizeXChatBackfillEventConversation(evt, conversationID) ||
			evt.Detail == nil || evt.Detail.ConversationKeyChangeEvent == nil {
			return false
		}
		if err := tc.storeConversationKeyFromChangeEvent(ctx, evt, evt.Detail.ConversationKeyChangeEvent); err != nil {
			return false
		}
	}
	encodedEvents := xchatInboxItemEncodedEvents(item)
	seenSeqIDs := make(map[string]struct{}, len(encodedEvents))
	events := make([]*payload.MessageEvent, 0, len(encodedEvents))
	for _, enc := range encodedEvents {
		evt, err := twittermeow.DecodeMessageEvent(enc)
		if err != nil || !normalizeXChatBackfillEventConversation(evt, conversationID) || evt.Detail == nil {
			return false
		}
		if seqID := ptr.Val(evt.SequenceId); seqID != "" {
			if _, seen := seenSeqIDs[seqID]; seen {
				continue
			}
			seenSeqIDs[seqID] = struct{}{}
		}
		if evt.Detail.ConversationKeyChangeEvent != nil {
			if err := tc.storeConversationKeyFromChangeEvent(ctx, evt, evt.Detail.ConversationKeyChangeEvent); err != nil {
				return false
			}
			continue
		}
		events = append(events, evt)
	}
	var msgCount int
	var newestTS time.Time
	for _, evt := range events {
		if evt.Detail.MessageCreateEvent == nil {
			continue
		}
		msg, ts, _, skipReason := tc.decodeXChatMessageCreateForBackfill(ctx, conversationID, evt)
		if skipReason == xchatSkipReasonNewEncryption {
			if ptr.Val(evt.SequenceId) == "" {
				continue
			}
			ts = methods.ParseMsecTimestamp(ptr.Val(evt.CreatedAtMsec))
		} else if msg == nil {
			if skipReason == xchatSkipReasonKeyMissing || isCriticalXChatBackfillSkip(skipReason) {
				return false
			}
			continue
		} else {
			msgID := msg.SequenceID
			if msgID == "" {
				msgID = msg.ID
			}
			if ts.IsZero() && msg.Time != "" {
				ts = methods.ParseMsecTimestamp(msg.Time)
			}
			if ts.IsZero() && msgID != "" {
				ts = methods.ParseSnowflake(msgID)
			}
		}
		msgCount++
		if ts.After(newestTS) {
			newestTS = ts
		}
	}
	if inboxExhausted {
		return true
	}
	return msgCount > 0 && !newestTS.IsZero() && time.Since(newestTS) > unreadThreshold
}

func (tc *TwitterClient) xchatItemReadUpTo(item *response.XChatInboxItem, messages []*bridgev2.BackfillMessage) time.Time {
	if tc.userLogin == nil || item == nil || len(messages) == 0 {
		return time.Time{}
	}
	ownUserID := ParseUserLoginID(tc.userLogin.ID)
	var readUpTo time.Time
	for _, readEvt := range item.LatestReadEventsPerParticipant {
		if readEvt.LatestMarkConversationReadEvent == "" {
			continue
		}
		evt, err := twittermeow.DecodeMessageEvent(readEvt.LatestMarkConversationReadEvent)
		if err != nil || evt.Detail == nil || evt.Detail.MarkConversationReadEvent == nil {
			continue
		}
		senderID := ptr.Val(evt.SenderId)
		if senderID == "" {
			senderID = readEvt.ParticipantID.RestID
		}
		if senderID != ownUserID {
			continue
		}
		read := evt.Detail.MarkConversationReadEvent
		var candidate time.Time
		if seenSeqID := ptr.Val(read.SeenUntilSequenceId); seenSeqID != "" {
			for i := len(messages) - 1; i >= 0; i-- {
				if compareIntStrings(ParseMessageID(messages[i].ID), seenSeqID) <= 0 {
					candidate = messages[i].Timestamp
					break
				}
			}
		} else if read.SeenAtMillis != nil && *read.SeenAtMillis > 0 {
			candidate = time.UnixMilli(*read.SeenAtMillis)
		}
		if candidate.After(readUpTo) {
			readUpTo = candidate
		}
	}
	return readUpTo
}

func (tc *TwitterClient) buildBundledXChatInitialBackfill(
	ctx context.Context,
	portal *bridgev2.Portal,
	conversationID string,
	bundle xchatBundledBackfill,
	count int,
	allowNotifiableFallback bool,
) *bridgev2.FetchMessagesResponse {
	item := bundle.item
	encodedEvents := xchatInboxItemEncodedEvents(item)
	parsed := tc.parseXChatPage(ctx, portal, conversationID, "", response.XChatConversationPage{
		EncodedMessageEvents:               encodedEvents,
		MissingConversationKeyChangeEvents: item.LatestConversationKeyChangeEvents,
		HasMore:                            item.HasMore,
	}, nil, false)
	notifiableFallback := false
	if allowNotifiableFallback && len(parsed.messages) == 0 && item.LatestNotifiableMessageCreateEvent != "" {
		fallback := tc.parseXChatPage(ctx, portal, conversationID, "", response.XChatConversationPage{
			EncodedMessageEvents:               []string{item.LatestNotifiableMessageCreateEvent},
			MissingConversationKeyChangeEvents: item.LatestConversationKeyChangeEvents,
			HasMore:                            item.HasMore,
		}, nil, false)
		if len(fallback.messages) > 0 {
			parsed = fallback
			notifiableFallback = true
		}
	}

	msgs := parsed.messages
	hasMore := item.HasMore || !bundle.fullInbox
	cursor := parsed.nextCursor
	if count > 0 && len(msgs) > count {
		msgs = msgs[len(msgs)-count:]
		hasMore = true
		cursor = ParseMessageID(msgs[0].ID)
		notifiableFallback = false
	}

	resp := &bridgev2.FetchMessagesResponse{
		Forward:  true,
		Messages: msgs,
		ReadUpTo: tc.xchatItemReadUpTo(item, msgs),
	}
	dedupeUndecryptableNotices(ctx, portal, resp)
	if !notifiableFallback && cursor != "" {
		if hasMore {
			resp.Cursor = networkid.PaginationCursor(cursor)
			resp.HasMore = true
			resp.UpdateBackfillTask = true
		} else if len(resp.Messages) > 0 {
			resp.Cursor = networkid.PaginationCursor(restFallbackCursorPrefix + cursor)
			resp.HasMore = true
			resp.UpdateBackfillTask = true
		}
	}
	return resp
}

// fetchXChatForwardCatchup fills gaps of messages newer than the anchor, e.g. ones
// missed while the bridge was disconnected. GetConversationPage only paginates from
// newest to oldest, so this walks pages backwards from the top until it passes the
// anchor's timestamp and returns everything newer than it.
func (tc *TwitterClient) fetchXChatForwardCatchup(ctx context.Context, conversationID string, fetchParams bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	count := fetchParams.Count
	pageSize := payload.DefaultGetConversationPageQuerySettings().ConversationEventLimit
	if count <= 0 {
		count = 50
		if fetchParams.AnchorMessage == nil {
			count = pageSize
		}
	}
	var bundle xchatBundledBackfill
	var hasBundle bool
	if fetchParams.AnchorMessage == nil {
		bundle, hasBundle = fetchParams.BundledData.(xchatBundledBackfill)
		hasBundle = hasBundle && bundle.item != nil
		if hasBundle {
			inboxExhausted := bundle.fullInbox && !bundle.item.HasMore
			if tc.canUseBundledXChatItem(ctx, fetchParams.Portal, conversationID, bundle.item, inboxExhausted) {
				return tc.buildBundledXChatInitialBackfill(ctx, fetchParams.Portal, conversationID, bundle, count, false), nil
			}
		}
	}
	maxPages := int(math.Ceil(float64(count) / float64(pageSize)))
	resp, err := fetchXChatForwardCatchupPages(ctx, conversationID, fetchParams.AnchorMessage, xchatForwardCatchupOptions{
		PageSize:    count,
		MaxMessages: count,
		MaxPages:    maxPages,
	}, func(ctx context.Context, cursor string, pageSize int) (*parsedXChatPage, error) {
		return tc.fetchXChatPage(ctx, fetchParams.Portal, conversationID, cursor, pageSize, fetchParams.AnchorMessage, true)
	})
	if err != nil {
		if fetchParams.AnchorMessage == nil && hasBundle && ctx.Err() == nil {
			bundledResp := tc.buildBundledXChatInitialBackfill(ctx, fetchParams.Portal, conversationID, bundle, count, true)
			if len(bundledResp.Messages) > 0 {
				zerolog.Ctx(ctx).Warn().
					Err(err).
					Str("conversation_id", conversationID).
					Int("message_count", len(bundledResp.Messages)).
					Msg("Failed fetching initial XChat forward backfill, using bundled inbox messages")
				return bundledResp, nil
			}
		}
		return nil, err
	}
	if fetchParams.AnchorMessage == nil && hasBundle && resp != nil {
		resp.ReadUpTo = tc.xchatItemReadUpTo(bundle.item, resp.Messages)
	}
	dedupeUndecryptableNotices(ctx, fetchParams.Portal, resp)
	return resp, nil
}

// fetchCompleteXChatForwardCatchup is used for automatic gap repair. Unlike a
// user-requested catch-up batch, it must reach the anchor (or exhaust remote
// history) before the conversation can be marked caught up.
func (tc *TwitterClient) fetchCompleteXChatForwardCatchup(ctx context.Context, conversationID string, fetchParams bridgev2.FetchMessagesParams) (*bridgev2.FetchMessagesResponse, error) {
	pageSize := fetchParams.Count
	if pageSize <= 0 {
		pageSize = 50
	}
	resp, err := fetchXChatForwardCatchupPages(ctx, conversationID, fetchParams.AnchorMessage, xchatForwardCatchupOptions{
		PageSize:        pageSize,
		RequireComplete: true,
	}, func(ctx context.Context, cursor string, pageSize int) (*parsedXChatPage, error) {
		return tc.fetchXChatPage(ctx, fetchParams.Portal, conversationID, cursor, pageSize, fetchParams.AnchorMessage, true)
	})
	dedupeUndecryptableNotices(ctx, fetchParams.Portal, resp)
	return resp, err
}

func fetchXChatForwardCatchupPages(
	ctx context.Context,
	conversationID string,
	anchorMessage *database.Message,
	options xchatForwardCatchupOptions,
	fetchPage xchatForwardPageFetcher,
) (*bridgev2.FetchMessagesResponse, error) {
	emptyResp := &bridgev2.FetchMessagesResponse{
		Forward: true,
		HasMore: false,
	}
	if anchorMessage == nil && options.RequireComplete {
		return emptyResp, nil
	}
	var anchorTS time.Time
	if anchorMessage != nil {
		anchorTS = anchorMessage.Timestamp
	}
	if anchorMessage != nil && anchorTS.IsZero() {
		zerolog.Ctx(ctx).Warn().
			Str("conversation_id", conversationID).
			Str("anchor_message_id", string(anchorMessage.ID)).
			Msg("XChat forward catchup skipped: anchor message has no timestamp")
		if options.RequireComplete {
			return nil, errors.New("XChat forward catch-up anchor has no timestamp")
		}
		return emptyResp, nil
	}
	if fetchPage == nil {
		return nil, errors.New("XChat forward catch-up page fetcher is nil")
	}
	if options.PageSize <= 0 {
		options.PageSize = 50
	}

	var collected []*bridgev2.BackfillMessage
	// The server may re-return events at page boundaries, and unlike backward
	// backfill there is no bridgev2 cutoff between pages collected here, so
	// deduplicate by message ID across the whole walk.
	seenIDs := make(map[networkid.MessageID]struct{})
	duplicateCount := 0
	cursor := xchatBackfillMaxInt
	reachedAnchor := false
	historyExhausted := false
	pagesFetched := 0
	seenCursors := make(map[string]struct{})

	for options.MaxPages <= 0 || pagesFetched < options.MaxPages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, seen := seenCursors[cursor]; seen {
			return nil, fmt.Errorf("XChat forward catch-up cursor loop at %q", cursor)
		}
		seenCursors[cursor] = struct{}{}

		parsed, err := fetchPage(ctx, cursor, options.PageSize)
		if err != nil {
			return nil, err
		}
		if parsed == nil {
			return nil, errors.New("XChat forward catch-up returned a nil page")
		}
		pagesFetched++
		if options.RequireComplete {
			unconvertedNewerMessages := 0
			messagesWithoutTimestamps := 0
			for _, unconverted := range parsed.unconvertedMessages {
				if unconverted.timestamp.IsZero() || !unconverted.timestamp.Before(anchorTS) {
					unconvertedNewerMessages++
				}
			}
			for _, msg := range parsed.messages {
				if msg.Timestamp.IsZero() {
					messagesWithoutTimestamps++
				}
			}
			if parsed.decodeFailedCount > 0 || parsed.keyStoreFailedCount > 0 ||
				unconvertedNewerMessages > 0 || messagesWithoutTimestamps > 0 {
				return nil, fmt.Errorf(
					"XChat forward catch-up page was incomplete: %d decode failures, %d key-store failures, %d unconverted newer messages, and %d messages without timestamps",
					parsed.decodeFailedCount,
					parsed.keyStoreFailedCount,
					unconvertedNewerMessages,
					messagesWithoutTimestamps,
				)
			}
		}

		for _, msg := range parsed.messages {
			if anchorMessage != nil && (msg.ID == anchorMessage.ID || msg.Timestamp.Before(anchorTS)) {
				continue
			}
			if _, seen := seenIDs[msg.ID]; seen {
				duplicateCount++
				continue
			}
			seenIDs[msg.ID] = struct{}{}
			collected = append(collected, msg)
		}

		if anchorMessage != nil && !parsed.oldestEventTS.IsZero() && parsed.oldestEventTS.Before(anchorTS) {
			reachedAnchor = true
			break
		}
		if !parsed.pageHasMore {
			historyExhausted = true
			break
		}
		if parsed.nextCursor == "" || parsed.nextCursor == cursor {
			if options.RequireComplete {
				return nil, fmt.Errorf("XChat forward catch-up cursor did not advance from %q", cursor)
			}
			break
		}
		if options.MaxMessages > 0 && len(collected) >= options.MaxMessages {
			break
		}
		cursor = parsed.nextCursor
	}
	if options.RequireComplete && !reachedAnchor && !historyExhausted {
		return nil, fmt.Errorf("XChat forward catch-up stopped before reaching the anchor")
	}

	sortBackfillMessages(collected)
	droppedOverLimit := 0
	if options.MaxMessages > 0 && len(collected) > options.MaxMessages {
		// Keep the newest messages, matching the catchup limit semantics. This leaves
		// a hole just above the anchor, which cannot be filled later — log it.
		droppedOverLimit = len(collected) - options.MaxMessages
		collected = collected[droppedOverLimit:]
	}

	zerolog.Ctx(ctx).Info().
		Str("conversation_id", conversationID).
		Time("anchor_ts", anchorTS).
		Bool("reached_anchor", reachedAnchor).
		Bool("history_exhausted", historyExhausted).
		Int("pages_fetched", pagesFetched).
		Int("message_count", len(collected)).
		Int("duplicate_count", duplicateCount).
		Int("dropped_over_limit", droppedOverLimit).
		Msg("XChat forward catchup finished")

	return &bridgev2.FetchMessagesResponse{
		Forward:                 true,
		Messages:                collected,
		HasMore:                 false,
		AggressiveDeduplication: options.RequireComplete,
	}, nil
}

// parsedXChatPage is the result of fetching and parsing one GetConversationPage response.
type parsedXChatPage struct {
	// messages contains the converted messages, sorted oldest first.
	messages []*bridgev2.BackfillMessage
	// nextCursor is the minimum sequence ID across all decoded events on the page,
	// not just the ones that converted into bridged messages, so that pages of key
	// changes, read events or undecryptable messages don't terminate pagination
	// while older history remains.
	nextCursor string
	// oldestEventTS is the oldest created_at timestamp across all decoded events
	// on the page (zero if no event carried a usable timestamp).
	oldestEventTS time.Time
	pageHasMore   bool

	encodedEventCount   int
	decodeFailedCount   int
	keyStoreFailedCount int
	unconvertedMessages []xchatUnconvertedMessage
}

type xchatUnconvertedMessage struct {
	timestamp time.Time
}

func normalizeXChatBackfillEventConversation(evt *payload.MessageEvent, conversationID string) bool {
	if evt == nil || conversationID == "" {
		return false
	}
	eventConversationID := ptr.Val(evt.ConversationId)
	if eventConversationID == "" {
		evt.ConversationId = ptr.Ptr(conversationID)
		return true
	}
	return eventConversationID == conversationID
}

func (tc *TwitterClient) fetchXChatPage(ctx context.Context, portal *bridgev2.Portal, conversationID, minSeqID string, count int, anchor *database.Message, forward bool) (*parsedXChatPage, error) {
	settings := payload.DefaultGetConversationPageQuerySettings()
	if count < settings.ConversationEventLimit {
		settings.ConversationEventLimit = count
	}

	minKeyVersion := xchatBackfillMaxInt
	if km := tc.client.GetKeyManager(); km != nil {
		if ck, err := km.GetLatestConversationKey(ctx, conversationID); err == nil && ck != nil && ck.KeyVersion != "" {
			minKeyVersion = ck.KeyVersion
		}
	}

	vars := payload.NewGetConversationPageQueryVariables(conversationID, minSeqID, minKeyVersion, settings)
	resp, err := tc.client.GetConversationPage(ctx, vars)
	if err != nil {
		return nil, err
	}

	return tc.parseXChatPage(ctx, portal, conversationID, minSeqID, resp.Data.GetConversationPage, anchor, forward), nil
}

func (tc *TwitterClient) parseXChatPage(ctx context.Context, portal *bridgev2.Portal, conversationID, minSeqID string, page response.XChatConversationPage, anchor *database.Message, forward bool) *parsedXChatPage {
	result := &parsedXChatPage{
		messages:          make([]*bridgev2.BackfillMessage, 0, len(page.EncodedMessageEvents)),
		pageHasMore:       page.HasMore,
		encodedEventCount: len(page.EncodedMessageEvents),
	}
	advanceCursor := func(seq string) {
		if seq != "" && (result.nextCursor == "" || compareIntStrings(seq, result.nextCursor) < 0) {
			result.nextCursor = seq
		}
	}
	advanceOldestEventTimestamp := func(createdAtMsec string) {
		if evtTS := methods.ParseMsecTimestamp(createdAtMsec); !evtTS.IsZero() &&
			(result.oldestEventTS.IsZero() || evtTS.Before(result.oldestEventTS)) {
			result.oldestEventTS = evtTS
		}
	}

	// Process missing key change events first to maximize decryption success.
	missingKeyStoreFailedCount := 0
	for _, enc := range page.MissingConversationKeyChangeEvents {
		evt, err := twittermeow.DecodeMessageEvent(enc)
		if err != nil || !normalizeXChatBackfillEventConversation(evt, conversationID) {
			missingKeyStoreFailedCount++
			continue
		}
		// These are supplemental keys needed to decrypt the current page, not
		// members of the paginated event stream. Their older sequence/timestamp
		// must not move the message cursor or falsely indicate that we reached the
		// Matrix anchor.
		if evt.Detail == nil || evt.Detail.ConversationKeyChangeEvent == nil {
			missingKeyStoreFailedCount++
			continue
		}
		if err := tc.storeConversationKeyFromChangeEvent(ctx, evt, evt.Detail.ConversationKeyChangeEvent); err != nil {
			missingKeyStoreFailedCount++
		}
	}
	result.keyStoreFailedCount = missingKeyStoreFailedCount

	var keyChangeEventCount, nonMessageEventCount, convertFailedCount int
	skipReasonCounts := make(map[string]int)

	events := make([]*payload.MessageEvent, 0, len(page.EncodedMessageEvents))
	seenEventSeqIDs := make(map[string]struct{}, len(page.EncodedMessageEvents))
	for _, enc := range page.EncodedMessageEvents {
		evt, err := twittermeow.DecodeMessageEvent(enc)
		if err != nil || !normalizeXChatBackfillEventConversation(evt, conversationID) {
			result.decodeFailedCount++
			continue
		}
		if seqID := ptr.Val(evt.SequenceId); seqID != "" {
			if _, seen := seenEventSeqIDs[seqID]; seen {
				continue
			}
			seenEventSeqIDs[seqID] = struct{}{}
		}
		advanceCursor(ptr.Val(evt.SequenceId))
		advanceOldestEventTimestamp(ptr.Val(evt.CreatedAtMsec))
		if evt.Detail == nil {
			result.decodeFailedCount++
			continue
		}

		if evt.Detail.ConversationKeyChangeEvent != nil {
			keyChangeEventCount++
			if err := tc.storeConversationKeyFromChangeEvent(ctx, evt, evt.Detail.ConversationKeyChangeEvent); err != nil {
				result.keyStoreFailedCount++
			}
			continue
		}
		events = append(events, evt)
	}

	var newestTTLChange *types.XChatConversationTTLChange
	for _, evt := range events {
		if evt.Detail.MessageCreateEvent == nil {
			nonMessageEventCount++
			if ttlChange := twittermeow.XChatConversationTTLChangeFromEvent(evt); ttlChange != nil && forward {
				if newestTTLChange == nil || compareIntStrings(ttlChange.ID, newestTTLChange.ID) > 0 {
					newestTTLChange = ttlChange
				}
			}
			continue
		}

		msg, ts, streamOrder, skipReason := tc.decodeXChatMessageCreateForBackfill(ctx, conversationID, evt)
		if skipReason == xchatSkipReasonNewEncryption {
			skipReasonCounts[skipReason]++
			seqID := ptr.Val(evt.SequenceId)
			ts = methods.ParseMsecTimestamp(ptr.Val(evt.CreatedAtMsec))
			if seqID == "" || anchor != nil && (MakeMessageID(seqID) == anchor.ID || ts.Before(anchor.Timestamp)) {
				continue
			}
			result.messages = append(result.messages, &bridgev2.BackfillMessage{
				ConvertedMessage: unsupportedEncryptionNotice(),
				Sender:           tc.MakeEventSender(ptr.Val(evt.SenderId)),
				ID:               MakeMessageID(seqID),
				TxnID:            networkid.TransactionID(seqID),
				Timestamp:        ts,
				StreamOrder:      methods.ParseSnowflakeInt(seqID),
			})
			continue
		} else if msg == nil {
			skipReasonCounts[skipReason]++
			if isCriticalXChatBackfillSkip(skipReason) {
				result.unconvertedMessages = append(result.unconvertedMessages, xchatUnconvertedMessage{
					timestamp: methods.ParseMsecTimestamp(ptr.Val(evt.CreatedAtMsec)),
				})
			}
			continue
		}

		originalTS := ts
		msgID := msg.SequenceID
		if msgID == "" {
			msgID = msg.ID
		}

		if ts.IsZero() && msg.Time != "" {
			ts = methods.ParseMsecTimestamp(msg.Time)
		}
		if ts.IsZero() && msgID != "" {
			ts = methods.ParseSnowflake(msgID)
		}
		// Forward catch-up must not download media for messages it will discard.
		if anchor != nil && !ts.IsZero() && (MakeMessageID(msgID) == anchor.ID || ts.Before(anchor.Timestamp)) {
			if ptr.Val(evt.SequenceId) == "" {
				advanceCursor(msgID)
			}
			continue
		}

		converted := tc.convertToMatrix(ctx, portal, tc.connector.br.Bot, &msg.MessageData)
		if converted == nil || len(converted.Parts) == 0 {
			convertFailedCount++
			result.unconvertedMessages = append(result.unconvertedMessages, xchatUnconvertedMessage{
				timestamp: originalTS,
			})
			continue
		}

		if streamOrder == 0 && msgID != "" {
			streamOrder = methods.ParseSnowflakeInt(msgID)
		}

		result.messages = append(result.messages, &bridgev2.BackfillMessage{
			ConvertedMessage: converted,
			Sender:           tc.makeMessageEventSender(&msg.MessageData),
			ID:               MakeMessageID(msgID),
			TxnID:            networkid.TransactionID(msgID),
			Timestamp:        ts,
			StreamOrder:      streamOrder,
		})

		if ptr.Val(evt.SequenceId) == "" {
			advanceCursor(msgID)
		}
	}
	if newestTTLChange != nil {
		// Forward backfill can run inside the portal's event handling, so queue the newest change separately.
		go tc.userLogin.QueueRemoteEvent(tc.makeXChatDisappearTimerChange(newestTTLChange))
	}

	sortBackfillMessages(result.messages)

	zerolog.Ctx(ctx).Debug().
		Str("conversation_id", conversationID).
		Str("min_seq_id", minSeqID).
		Int("encoded_event_count", result.encodedEventCount).
		Int("missing_key_change_event_count", len(page.MissingConversationKeyChangeEvents)).
		Int("missing_key_store_failed_count", missingKeyStoreFailedCount).
		Bool("page_has_more", page.HasMore).
		Int("decode_failed_count", result.decodeFailedCount).
		Int("key_change_event_count", keyChangeEventCount).
		Int("non_message_event_count", nonMessageEventCount).
		Interface("message_skip_reason_counts", skipReasonCounts).
		Int("convert_failed_count", convertFailedCount).
		Int("converted_message_count", len(result.messages)).
		Str("next_cursor", result.nextCursor).
		Time("oldest_event_ts", result.oldestEventTS).
		Msg("XChat backfill page parsed")

	return result
}

func ensureRESTFallbackCursor(resp *bridgev2.FetchMessagesResponse) *bridgev2.FetchMessagesResponse {
	if resp == nil || !resp.HasMore || resp.Cursor == "" || strings.HasPrefix(string(resp.Cursor), restPaginationCursorPrefix) {
		return resp
	}
	resp.Cursor = networkid.PaginationCursor(restPaginationCursorPrefix + string(resp.Cursor))
	return resp
}

const (
	xchatSkipReasonEmptyContents = "empty_contents"
	xchatSkipReasonUserMetadata  = "user_metadata"
	xchatSkipReasonKeyMissing    = "key_missing"
	xchatSkipReasonKeyLoadFailed = "key_load_failed"
	xchatSkipReasonDecryptFailed = "decrypt_failed"
	xchatSkipReasonUndecryptable = "undecryptable"
	xchatSkipReasonParseFailed   = "parse_failed"
	xchatSkipReasonEmptyEntry    = "empty_entry"
	xchatSkipReasonNoContent     = "no_content"
	xchatSkipReasonConvertFailed = "convert_failed"
	xchatSkipReasonNewEncryption = "unsupported_encryption"
)

func isCriticalXChatBackfillSkip(reason string) bool {
	switch reason {
	case xchatSkipReasonKeyLoadFailed,
		xchatSkipReasonDecryptFailed,
		xchatSkipReasonParseFailed,
		xchatSkipReasonConvertFailed:
		return true
	default:
		return false
	}
}

func isEncryptedXChatBackfillMessage(mce *payload.MessageCreateEvent) bool {
	return mce != nil && ptr.Val(mce.ConversationKeyVersion) != ""
}

func (tc *TwitterClient) decodeXChatMessageCreateForBackfill(ctx context.Context, conversationID string, evt *payload.MessageEvent) (*types.Message, time.Time, int64, string) {
	mce := evt.Detail.MessageCreateEvent
	keyVersion := ptr.Val(mce.ConversationKeyVersion)
	contentsBytes := mce.Contents
	isUserMetadata := isEncryptedXChatBackfillMessage(mce) && mce.IsUserMetadata()

	if !crypto.SupportsContentsEncryption(mce) {
		if isUserMetadata {
			return nil, time.Time{}, 0, xchatSkipReasonUserMetadata
		}
		return nil, time.Time{}, 0, xchatSkipReasonNewEncryption
	}
	if len(contentsBytes) == 0 {
		if isUserMetadata {
			return nil, time.Time{}, 0, xchatSkipReasonDecryptFailed
		}
		return nil, time.Time{}, 0, xchatSkipReasonEmptyContents
	}

	var entry *payload.MessageEntryContents

	if isEncryptedXChatBackfillMessage(mce) {
		km := tc.client.GetKeyManager()
		convKey, err := km.GetConversationKey(ctx, conversationID, keyVersion)
		if errors.Is(err, crypto.ErrKeyNotForUs) && !isUserMetadata {
			notice := twittermeow.ConvertXChatUndecryptableNotice(evt)
			return notice, methods.ParseMsecTimestamp(notice.Time), methods.ParseSnowflakeInt(notice.SequenceID), ""
		} else if errors.Is(err, crypto.ErrKeyNotFound) || errors.Is(err, crypto.ErrKeyNotForUs) || (err == nil && (convKey == nil || len(convKey.Key) == 0)) {
			return nil, time.Time{}, 0, xchatSkipReasonKeyMissing
		} else if err != nil {
			return nil, time.Time{}, 0, xchatSkipReasonKeyLoadFailed
		}

		debugLog := zerolog.Ctx(ctx).With().
			Str("component", "xchat_backfill_decrypt").
			Str("conversation_id", conversationID).
			Str("key_version", keyVersion).
			Int16("contents_encryption_version", ptr.Val(mce.ContentsEncryptionVersion)).
			Logger()

		contentsKey, err := crypto.MessageContentsKey(convKey.Key, evt, mce)
		if err != nil {
			return nil, time.Time{}, 0, xchatSkipReasonUndecryptable
		}
		if isUserMetadata {
			_, err = crypto.DecryptUserMetadataBytes(contentsBytes, contentsKey)
			if errors.Is(err, crypto.ErrDecryptFailed) {
				return nil, time.Time{}, 0, xchatSkipReasonUndecryptable
			} else if err != nil {
				return nil, time.Time{}, 0, xchatSkipReasonDecryptFailed
			}
			return nil, time.Time{}, 0, xchatSkipReasonUserMetadata
		}

		decrypted, err := crypto.DecryptMessageEntryContentsBytesDebug(contentsBytes, contentsKey, &debugLog)
		if errors.Is(err, crypto.ErrDecryptFailed) {
			return nil, time.Time{}, 0, xchatSkipReasonUndecryptable
		} else if err != nil {
			return nil, time.Time{}, 0, xchatSkipReasonDecryptFailed
		}
		entry = decrypted
	} else {
		parsed, err := crypto.ParseMessageEntryContentsBytes(contentsBytes)
		if err != nil {
			return nil, time.Time{}, 0, xchatSkipReasonParseFailed
		}
		entry = parsed
	}
	if notice := twittermeow.ConvertXChatNoticeEntry(evt, entry, keyVersion); notice != nil {
		return notice, methods.ParseMsecTimestamp(notice.Time), methods.ParseSnowflakeInt(notice.SequenceID), ""
	}
	if entry == nil || entry.Message == nil {
		return nil, time.Time{}, 0, xchatSkipReasonEmptyEntry
	}

	if entry.Message.MessageText == nil && len(entry.Message.Attachments) == 0 && !twittermeow.HasForwardedText(entry.Message.ForwardedMessage) {
		return nil, time.Time{}, 0, xchatSkipReasonNoContent
	}

	msg := twittermeow.ConvertXChatMessageContentsToMessage(evt, entry.Message, keyVersion)
	if msg == nil {
		return nil, time.Time{}, 0, xchatSkipReasonConvertFailed
	}

	msgID := msg.SequenceID
	if msgID == "" {
		msgID = msg.ID
	}

	ts := methods.ParseMsecTimestamp(msg.Time)
	streamOrder := methods.ParseSnowflakeInt(msgID)
	return msg, ts, streamOrder, ""
}

func (tc *TwitterClient) storeConversationKeyFromChangeEvent(ctx context.Context, evt *payload.MessageEvent, ckce *payload.ConversationKeyChangeEvent) error {
	conversationID := ptr.Val(evt.ConversationId)
	newKeyVersion := ptr.Val(ckce.ConversationKeyVersion)
	if conversationID == "" || newKeyVersion == "" {
		return errors.New("XChat conversation key event is missing conversation ID or key version")
	}

	signingKey, err := tc.client.GetKeyManager().GetOwnSigningKey(ctx)
	if err != nil {
		return err
	}
	if signingKey == nil || signingKey.DecryptKeyB64 == "" {
		return errors.New("own XChat decryption key is missing")
	}

	ownUserID := tc.client.GetCurrentUserID()
	if ownUserID == "" {
		return errors.New("current user ID is empty while storing XChat conversation key")
	}

	var ourEncryptedKey string
	for _, pk := range ckce.ConversationParticipantKeys {
		if ptr.Val(pk.UserId) == ownUserID {
			ourEncryptedKey = ptr.Val(pk.EncryptedConversationKey)
			break
		}
	}
	if ourEncryptedKey == "" {
		return nil
	}

	convKeyBytes, err := crypto.UnwrapConversationKey(ourEncryptedKey, signingKey.DecryptKeyB64)
	if errors.Is(err, crypto.ErrKeyNotForUs) {
		return tc.client.GetKeyManager().PutConversationKeyNotForUs(ctx, conversationID, newKeyVersion)
	} else if err != nil {
		return err
	}

	keyCreatedAt := methods.ParseMsecTimestamp(ptr.Val(evt.CreatedAtMsec))
	if keyCreatedAt.IsZero() {
		return fmt.Errorf("missing valid XChat key timestamp for conversation %s key %s", conversationID, newKeyVersion)
	}

	return tc.client.GetKeyManager().PutConversationKey(ctx, &crypto.ConversationKey{
		ConversationID: conversationID,
		KeyVersion:     newKeyVersion,
		Key:            convKeyBytes,
		CreatedAt:      keyCreatedAt,
	})
}

func (tc *TwitterClient) fetchRESTMessages(
	ctx context.Context,
	conversationID string,
	fetchParams bridgev2.FetchMessagesParams,
) (*bridgev2.FetchMessagesResponse, error) {
	log := zerolog.Ctx(ctx)
	reqQuery := payload.DMRequestQuery{}.Default()
	if fetchParams.Count > 0 {
		reqQuery.Count = fetchParams.Count
	}

	// REST APIs require dash-form conversation IDs.
	restConvID := ConvertConversationIDToRESTAPI(conversationID)
	if restConvID == "" {
		log.Warn().
			Str("conversation_id", conversationID).
			Msg("Skipping REST backfill: empty conversation ID")
		return &bridgev2.FetchMessagesResponse{
			Messages: []*bridgev2.BackfillMessage{},
			HasMore:  false,
			Forward:  fetchParams.Forward,
		}, nil
	}

	cursorForQuery := fetchParams.Cursor
	if fetchParams.Forward {
		if cursorForQuery != "" {
			reqQuery.MinID = string(cursorForQuery)
		} else if fetchParams.AnchorMessage != nil {
			reqQuery.MinID = ParseMessageID(fetchParams.AnchorMessage.ID)
		}
	} else if cursorForQuery != "" {
		reqQuery.MaxID = string(cursorForQuery)
	} else if fetchParams.AnchorMessage != nil {
		reqQuery.MaxID = ParseMessageID(fetchParams.AnchorMessage.ID)
	} else {
		log.Debug().
			Str("conversation_id", restConvID).
			Msg("REST backward backfill: no cursor or anchor message, bootstrapping from latest page")
	}

	log.Debug().
		Str("conversation_id", restConvID).
		Str("max_id", reqQuery.MaxID).
		Str("min_id", reqQuery.MinID).
		Int("count", reqQuery.Count).
		Bool("forward", fetchParams.Forward).
		Msg("REST API backfill request")

	resp, err := tc.client.FetchConversationContext(ctx, restConvID, &reqQuery, payload.CONTEXT_FETCH_DM_CONVERSATION_HISTORY)
	if err != nil {
		var twitterErr twittermeow.TwitterError
		// Treat "conversation doesn't exist" as terminal for this backfill task.
		if errors.As(err, &twitterErr) && twitterErr.Code == 279 {
			log.Warn().
				Str("conversation_id", restConvID).
				Int("twitter_error_code", twitterErr.Code).
				Msg("REST backfill conversation not found, marking task complete")
			return &bridgev2.FetchMessagesResponse{
				Messages: []*bridgev2.BackfillMessage{},
				HasMore:  false,
				Forward:  fetchParams.Forward,
			}, nil
		}
		return nil, fmt.Errorf("fetch conversation context: %w", err)
	}

	inbox := resp.ConversationTimeline
	if inbox == nil {
		return &bridgev2.FetchMessagesResponse{
			HasMore: false,
			Forward: fetchParams.Forward,
		}, nil
	}

	messageMap := inbox.SortedMessages(ctx)
	messages := messageMap[restConvID]
	selectedMessageConversationID := restConvID
	if len(messages) == 0 {
		// Older pages can sometimes use colon-format conversation IDs in entry payloads.
		altConvID := NormalizeConversationID(restConvID)
		if altConvID != "" && altConvID != restConvID {
			if altMessages := messageMap[altConvID]; len(altMessages) > 0 {
				messages = altMessages
				selectedMessageConversationID = altConvID
			}
		}
	}
	if len(messages) == 0 && conversationID != "" && conversationID != selectedMessageConversationID {
		if altMessages := messageMap[conversationID]; len(altMessages) > 0 {
			messages = altMessages
			selectedMessageConversationID = conversationID
		}
	}

	rawMessageCount := len(messages)
	filteredAnchorCount := 0
	filteredAnchorIDCount := 0
	filteredAnchorTimeCount := 0
	canonicalIDFromMessageDataCount := 0
	canonicalIDFromEntryCount := 0
	canonicalIDMissingCount := 0
	canonicalTSFromSnowflakeMessageDataIDCount := 0
	canonicalTSFromSnowflakeEntryIDCount := 0
	canonicalTSFromMessageDataTimeCount := 0
	canonicalTSFromEntryTimeCount := 0
	canonicalTSMissingCount := 0

	backfillMessages := make([]*bridgev2.BackfillMessage, 0, len(messages))
	for _, msg := range messages {
		canonicalID, canonicalIDSource := restMessageCanonicalID(msg)
		switch canonicalIDSource {
		case restCanonicalIDSourceMessageData:
			canonicalIDFromMessageDataCount++
		case restCanonicalIDSourceEntry:
			canonicalIDFromEntryCount++
		default:
			canonicalIDMissingCount++
		}

		timestamp, canonicalTSSource := restMessageCanonicalTimestamp(msg, canonicalID, canonicalIDSource)
		switch canonicalTSSource {
		case restCanonicalTSSourceSnowflakeMessageDataID:
			canonicalTSFromSnowflakeMessageDataIDCount++
		case restCanonicalTSSourceSnowflakeEntryID:
			canonicalTSFromSnowflakeEntryIDCount++
		case restCanonicalTSSourceMessageDataTime:
			canonicalTSFromMessageDataTimeCount++
		case restCanonicalTSSourceEntryTime:
			canonicalTSFromEntryTimeCount++
		default:
			canonicalTSMissingCount++
		}

		converted := tc.convertToMatrix(ctx, fetchParams.Portal, tc.connector.br.Bot, &msg.MessageData)
		if converted == nil || len(converted.Parts) == 0 {
			log.Warn().
				Str("conversation_id", restConvID).
				Str("entry_id", msg.ID).
				Str("message_id", canonicalID).
				Msg("Failed to convert REST backfill message")
			continue
		}

		// Keep only messages strictly on the requested side of the anchor.
		// This avoids poisoning the queue when transitioning from XChat IDs to REST IDs.
		if fetchParams.AnchorMessage != nil {
			anchorID := ParseMessageID(fetchParams.AnchorMessage.ID)
			if canonicalID != "" && canonicalID == anchorID {
				filteredAnchorCount++
				filteredAnchorIDCount++
				continue
			}
			// Compatibility fallback for previously bridged rows keyed by entry ID.
			if msg.ID == anchorID {
				filteredAnchorCount++
				filteredAnchorIDCount++
				continue
			}
			if fetchParams.Forward && !timestamp.IsZero() && timestamp.Before(fetchParams.AnchorMessage.Timestamp) {
				filteredAnchorCount++
				filteredAnchorTimeCount++
				continue
			}
			if !fetchParams.Forward && !timestamp.IsZero() && timestamp.After(fetchParams.AnchorMessage.Timestamp) {
				filteredAnchorCount++
				filteredAnchorTimeCount++
				continue
			}
		}

		messageIDForBridge := canonicalID
		if messageIDForBridge == "" {
			messageIDForBridge = msg.ID
		}
		if timestamp.IsZero() && messageIDForBridge != "" {
			timestamp = methods.ParseSnowflake(messageIDForBridge)
		}

		streamOrder := methods.ParseSnowflakeInt(messageIDForBridge)
		if streamOrder == 0 && msg.ID != "" {
			streamOrder = methods.ParseSnowflakeInt(msg.ID)
		}

		backfillMessages = append(backfillMessages, &bridgev2.BackfillMessage{
			ConvertedMessage: converted,
			Sender:           tc.MakeEventSender(msg.MessageData.SenderID),
			ID:               MakeMessageID(messageIDForBridge),
			TxnID:            networkid.TransactionID(messageIDForBridge),
			Timestamp:        timestamp,
			StreamOrder:      streamOrder,
		})
	}

	sortBackfillMessages(backfillMessages)

	hasMore := inbox.Status == types.PaginationStatusHasMore
	forcedOlderPage := false
	result := &bridgev2.FetchMessagesResponse{
		Messages: backfillMessages,
		HasMore:  hasMore,
		Forward:  fetchParams.Forward,
	}
	if conv, ok := fetchParams.BundledData.(*types.Conversation); ok && conv != nil {
		result.ReadUpTo = methods.ParseSnowflake(conv.LastReadEventID)
	}
	if fetchParams.Forward {
		if hasMore && inbox.MaxEntryID != "" {
			result.Cursor = networkid.PaginationCursor(inbox.MaxEntryID)
		}
	} else if hasMore && inbox.MinEntryID != "" {
		result.Cursor = networkid.PaginationCursor(inbox.MinEntryID)
	}
	// When transitioning from XChat to REST, the first REST page may contain only
	// newer messages than the anchor. Keep paginating backward using min_entry_id
	// even if status doesn't advertise has_more yet.
	if len(backfillMessages) == 0 &&
		!fetchParams.Forward &&
		fetchParams.AnchorMessage != nil &&
		inbox.MinEntryID != "" &&
		reqQuery.MaxID != inbox.MinEntryID {
		result.HasMore = true
		result.Cursor = networkid.PaginationCursor(inbox.MinEntryID)
		forcedOlderPage = true
	}
	if len(backfillMessages) == 0 && result.HasMore && result.Cursor == "" {
		result.HasMore = false
	}
	if rawMessageCount == 0 {
		messageMapKeys := make([]string, 0, len(messageMap))
		for key := range messageMap {
			messageMapKeys = append(messageMapKeys, key)
		}
		slices.Sort(messageMapKeys)
		log.Debug().
			Str("conversation_id", restConvID).
			Str("selected_message_conversation_id", selectedMessageConversationID).
			Strs("message_map_keys", messageMapKeys).
			Int("entry_count", len(inbox.Entries)).
			Str("timeline_status", string(inbox.Status)).
			Str("min_entry_id", inbox.MinEntryID).
			Str("max_entry_id", inbox.MaxEntryID).
			Msg("REST backfill parsed zero messages from timeline entries")
	}

	log.Debug().
		Int("raw_message_count", rawMessageCount).
		Int("filtered_anchor_count", filteredAnchorCount).
		Int("filtered_anchor_id_count", filteredAnchorIDCount).
		Int("filtered_anchor_time_count", filteredAnchorTimeCount).
		Int("canonical_id_from_message_data_count", canonicalIDFromMessageDataCount).
		Int("canonical_id_from_entry_count", canonicalIDFromEntryCount).
		Int("canonical_id_missing_count", canonicalIDMissingCount).
		Int("canonical_ts_from_snowflake_message_data_id_count", canonicalTSFromSnowflakeMessageDataIDCount).
		Int("canonical_ts_from_snowflake_entry_id_count", canonicalTSFromSnowflakeEntryIDCount).
		Int("canonical_ts_from_message_data_time_count", canonicalTSFromMessageDataTimeCount).
		Int("canonical_ts_from_entry_time_count", canonicalTSFromEntryTimeCount).
		Int("canonical_ts_missing_count", canonicalTSMissingCount).
		Int("converted_message_count", len(backfillMessages)).
		Int("message_count", len(backfillMessages)).
		Bool("has_more", hasMore).
		Str("min_entry_id", inbox.MinEntryID).
		Str("max_entry_id", inbox.MaxEntryID).
		Str("selected_message_conversation_id", selectedMessageConversationID).
		Str("cursor", string(result.Cursor)).
		Bool("forward", fetchParams.Forward).
		Bool("forced_older_page", forcedOlderPage).
		Msg("REST API backfill response")

	return result, nil
}

const (
	restCanonicalIDSourceMessageData = "message_data_id"
	restCanonicalIDSourceEntry       = "entry_id"
	restCanonicalIDSourceNone        = "none"
)

func restMessageCanonicalID(msg *types.Message) (id string, source string) {
	if msg == nil {
		return "", restCanonicalIDSourceNone
	}
	if msg.MessageData.ID != "" {
		return msg.MessageData.ID, restCanonicalIDSourceMessageData
	}
	if msg.ID != "" {
		return msg.ID, restCanonicalIDSourceEntry
	}
	return "", restCanonicalIDSourceNone
}

const (
	restCanonicalTSSourceSnowflakeMessageDataID = "snowflake_message_data_id"
	restCanonicalTSSourceSnowflakeEntryID       = "snowflake_entry_id"
	restCanonicalTSSourceMessageDataTime        = "message_data_time"
	restCanonicalTSSourceEntryTime              = "entry_time"
	restCanonicalTSSourceNone                   = "none"
)

func restMessageCanonicalTimestamp(msg *types.Message, canonicalID, canonicalIDSource string) (ts time.Time, source string) {
	if canonicalID != "" {
		if ts = methods.ParseSnowflake(canonicalID); !ts.IsZero() {
			if canonicalIDSource == restCanonicalIDSourceMessageData {
				return ts, restCanonicalTSSourceSnowflakeMessageDataID
			}
			return ts, restCanonicalTSSourceSnowflakeEntryID
		}
	}
	if msg != nil && msg.MessageData.Time != "" {
		if ts = methods.ParseMsecTimestamp(msg.MessageData.Time); !ts.IsZero() {
			return ts, restCanonicalTSSourceMessageDataTime
		}
	}
	if msg != nil && msg.Time != "" {
		if ts = methods.ParseMsecTimestamp(msg.Time); !ts.IsZero() {
			return ts, restCanonicalTSSourceEntryTime
		}
	}
	return time.Time{}, restCanonicalTSSourceNone
}

func compareIntStrings(a, b string) int {
	a, aValid := normalizeDecimalString(a)
	b, bValid := normalizeDecimalString(b)
	if !aValid {
		if !bValid {
			return 0
		}
		return -1
	} else if !bValid {
		return 1
	}
	if len(a) < len(b) {
		return -1
	} else if len(a) > len(b) {
		return 1
	}
	return strings.Compare(a, b)
}

func normalizeDecimalString(value string) (string, bool) {
	if value == "" {
		return "0", true
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return "", false
		}
	}
	value = strings.TrimLeft(value, "0")
	if value == "" {
		return "0", true
	}
	return value, true
}

func sortBackfillMessages(msgs []*bridgev2.BackfillMessage) {
	slices.SortFunc(msgs, func(a, b *bridgev2.BackfillMessage) int {
		if a == nil || b == nil {
			return 0
		}
		switch {
		case a.StreamOrder != 0 && b.StreamOrder != 0:
			switch {
			case a.StreamOrder < b.StreamOrder:
				return -1
			case a.StreamOrder > b.StreamOrder:
				return 1
			default:
				return 0
			}
		case !a.Timestamp.IsZero() && !b.Timestamp.IsZero():
			if a.Timestamp.Before(b.Timestamp) {
				return -1
			} else if a.Timestamp.After(b.Timestamp) {
				return 1
			}
			return 0
		default:
			return 0
		}
	})
}
