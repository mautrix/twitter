package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"
	"golang.org/x/sync/errgroup"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/methods"
)

var errXChatInboxCursorStalled = errors.New("xchat inbox cursor did not advance")

type xchatInboxCatchupState struct {
	MaxSequenceID      string
	MessagePullVersion *int
	Cursor             *payload.XChatCursor
}

type xchatInboxCatchupResult struct {
	MaxSequenceID             string
	MessagePullVersion        *int
	PendingMaxSequenceID      string
	PendingMessagePullVersion *int
	Pages                     int
	Items                     int
	CheckpointBlocked         bool
}

type xchatInboxPageProcessResult struct {
	MaxSequenceID     string
	CheckpointBlocked bool
}

type xchatInboxCatchupOps struct {
	FetchInitial func(context.Context, *payload.GetInitialXChatPageQueryVariables) (response.XChatInboxPage, error)
	FetchNext    func(context.Context, *payload.GetInboxPageRequestQueryVariables) (response.XChatInboxPage, error)
	ProcessPage  func(context.Context, response.XChatInboxPage) (xchatInboxPageProcessResult, error)
	Checkpoint   func(context.Context, *payload.XChatCursor, string, *int) error
}

func cloneXChatInt(value *int) *int {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func cloneXChatCursor(cursor *payload.XChatCursor) *payload.XChatCursor {
	if cursor == nil {
		return nil
	}
	copy := *cursor
	return &copy
}

func maxXChatSequenceID(current, candidate string) string {
	if compareIntStrings(candidate, current) > 0 {
		return candidate
	}
	return current
}

func runXChatInboxCatchup(
	ctx context.Context,
	state xchatInboxCatchupState,
	ops xchatInboxCatchupOps,
) (xchatInboxCatchupResult, error) {
	result := xchatInboxCatchupResult{
		MaxSequenceID:      state.MaxSequenceID,
		MessagePullVersion: cloneXChatInt(state.MessagePullVersion),
	}
	cursor := cloneXChatCursor(state.Cursor)
	pendingMaxSequenceID := result.MaxSequenceID
	pendingMessagePullVersion := cloneXChatInt(result.MessagePullVersion)
	if ops.ProcessPage == nil {
		return result, errors.New("XChat inbox page processor is nil")
	}

	processPage := func(page response.XChatInboxPage) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(page.Errors) > 0 {
			return fmt.Errorf("XChat inbox page returned %d errors", len(page.Errors))
		}
		processed, err := ops.ProcessPage(ctx, page)
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		pendingMaxSequenceID = maxXChatSequenceID(pendingMaxSequenceID, processed.MaxSequenceID)
		if page.MaxUserSequenceID != nil {
			pendingMaxSequenceID = maxXChatSequenceID(pendingMaxSequenceID, *page.MaxUserSequenceID)
		}
		if page.MessagePullVersion != nil {
			pendingMessagePullVersion = cloneXChatInt(page.MessagePullVersion)
		}
		result.PendingMaxSequenceID = pendingMaxSequenceID
		result.PendingMessagePullVersion = cloneXChatInt(pendingMessagePullVersion)
		result.Pages++
		result.Items += len(page.Items) + len(page.EncodedMessageEvents)
		result.CheckpointBlocked = processed.CheckpointBlocked
		return nil
	}

	checkpoint := func() error {
		if result.CheckpointBlocked {
			// Keep the cursor as well as the sequence behind the gap so a restart
			// retries the unresolved page instead of skipping its conversation.
			return nil
		}
		result.MaxSequenceID = pendingMaxSequenceID
		result.MessagePullVersion = cloneXChatInt(pendingMessagePullVersion)
		if ops.Checkpoint != nil {
			return ops.Checkpoint(ctx, cursor, result.MaxSequenceID, result.MessagePullVersion)
		}
		return nil
	}

	if cursor == nil {
		if ops.FetchInitial == nil {
			return result, errors.New("initial XChat inbox fetcher is nil")
		}
		variables := payload.NewInitialXChatPageQueryVariables(result.MaxSequenceID)
		if result.MessagePullVersion != nil {
			variables.MessagePullVersion = cloneXChatInt(result.MessagePullVersion)
		}
		page, err := ops.FetchInitial(ctx, variables)
		if err != nil {
			return result, fmt.Errorf("fetch initial XChat catch-up page: %w", err)
		}
		if err = processPage(page); err != nil {
			return result, fmt.Errorf("process initial XChat catch-up page: %w", err)
		}
		cursor, err = validatedNextXChatInboxCursor(page)
		if err != nil {
			return result, fmt.Errorf("read initial XChat catch-up cursor: %w", err)
		}
		if err = checkpoint(); err != nil {
			return result, fmt.Errorf("save initial XChat catch-up checkpoint: %w", err)
		}
	}

	for cursor != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if ops.FetchNext == nil {
			return result, errors.New("continuation XChat inbox fetcher is nil")
		}
		requestCursor := cloneXChatCursor(cursor)
		page, err := ops.FetchNext(ctx, payload.NewInboxPageRequestQueryVariables(requestCursor))
		if err != nil {
			return result, fmt.Errorf("fetch XChat catch-up page: %w", err)
		}
		if err = processPage(page); err != nil {
			return result, fmt.Errorf("process XChat catch-up page: %w", err)
		}

		nextCursor, err := validatedNextXChatInboxCursor(page)
		if err != nil {
			return result, fmt.Errorf("read XChat catch-up cursor: %w", err)
		}
		if nextCursor != nil && ((nextCursor.CursorId != "" && nextCursor.CursorId == requestCursor.CursorId) ||
			(nextCursor.MaxLocalSequenceID != "" && compareIntStrings(nextCursor.MaxLocalSequenceID, requestCursor.MaxLocalSequenceID) <= 0)) {
			return result, fmt.Errorf("%w from %q", errXChatInboxCursorStalled, requestCursor.CursorId)
		}
		cursor = nextCursor
		if err = checkpoint(); err != nil {
			return result, fmt.Errorf("save XChat catch-up checkpoint: %w", err)
		}
	}

	return result, nil
}

func (tc *TwitterClient) processXChatInboxPage(
	ctx context.Context,
	page response.XChatInboxPage,
	totalItems *atomic.Int32,
	repairTruncatedItems bool,
	onGapRateLimit func(conversationID string, reset time.Time),
) ([]string, error) {
	if page.MessageEventsCursor != nil {
		processor := tc.client.GetXChatProcessor()
		if err := processor.RetryFailedEventPersistence(ctx); err != nil {
			return nil, err
		}
		return nil, processor.ProcessEncodedMessageEvents(ctx, page.EncodedMessageEvents)
	}
	log := zerolog.Ctx(ctx)
	var pageMissing []string
	unavailableCount := 0
	for i := range page.Items {
		item := &page.Items[i]
		if item.ConversationUnavailable {
			unavailableCount++
			continue
		}
		if item.ConversationDetail.ConversationID == "" {
			return nil, fmt.Errorf("XChat inbox item %d has no conversation ID", i)
		}
		if totalItems != nil {
			totalItems.Add(1)
		}
		pageMissing = append(pageMissing, tc.cacheUsersFromItem(item)...)
	}
	if unavailableCount > 0 {
		log.Warn().Int("unavailable_conversations", unavailableCount).Msg("Skipping unavailable XChat conversations")
	}

	if len(pageMissing) > 0 {
		if err := tc.ensureUsersInCacheByID(ctx, pageMissing); err != nil {
			log.Warn().
				Err(err).
				Int("missing_users", len(pageMissing)).
				Msg("Failed to prefetch missing users for inbox page")
		}
	}

	processor := tc.client.GetXChatProcessor()
	if err := processor.RetryFailedEventPersistence(ctx); err != nil {
		return pageMissing, err
	}
	g, pageCtx := errgroup.WithContext(ctx)
	g.SetLimit(10)
	for i := range page.Items {
		item := &page.Items[i]
		if item.ConversationUnavailable {
			continue
		}
		g.Go(func() error {
			conversationID := item.ConversationDetail.ConversationID
			handledSequenceID := processor.ConversationSequenceID(conversationID)
			if tc.isXChatItemDeletedByViewer(item) {
				kept, err := tc.deleteExistingXChatPortal(pageCtx, item)
				if err != nil {
					return err
				}
				if !kept {
					log.Debug().Str("conversation_id", conversationID).Msg("Skipping XChat conversation deleted by viewer")
					processor.MarkConversationCaughtUp(conversationID)
					tc.xchatUncheckedInboxGaps.Delete(conversationID)
					return processor.ResolveInboxItemFailures(pageCtx, item)
				}
			}
			if tc.shouldSkipDeletedRemovedGroupItem(item) {
				log.Debug().Str("conversation_id", conversationID).Msg("Skipping locally deleted removed XChat group")
				processor.MarkConversationCaughtUp(conversationID)
				tc.xchatUncheckedInboxGaps.Delete(conversationID)
				return processor.ResolveInboxItemFailures(pageCtx, item)
			}
			if tc.isDeletedXChatConversationWithoutRoom(pageCtx, item) {
				log.Debug().Str("conversation_id", conversationID).Msg("Skipping XChat conversation deleted after its last message")
				processor.MarkConversationCaughtUp(conversationID)
				tc.xchatUncheckedInboxGaps.Delete(conversationID)
				return processor.ResolveInboxItemFailures(pageCtx, item)
			}
			keyErr := processor.ProcessKeyChangeEvents(pageCtx, item)
			if keyErr != nil {
				if errors.Is(keyErr, twittermeow.ErrXChatFailurePersistence) {
					return keyErr
				}
				log.Warn().
					Err(keyErr).
					Str("conversation_id", conversationID).
					Msg("Failed to process key change events")
				processor.MarkConversationGapUnresolved(conversationID)
				if pageCtx.Err() != nil {
					return pageCtx.Err()
				}
			}

			latestMessage, syncErr := tc.syncXChatChannel(pageCtx, item, nil)
			if syncErr != nil {
				log.Warn().
					Err(syncErr).
					Str("conversation_id", conversationID).
					Msg("Failed to sync XChat channel")
				processor.MarkConversationGapUnresolved(conversationID)
				if pageCtx.Err() != nil {
					return pageCtx.Err()
				}
			}
			detail := item.ConversationDetail
			removedFromGroup := isXChatGroupDetail(detail) && isXChatGroupRemovedForSelf(detail, tc.currentUserID(), xchatGroupMembersAreFull(detail))
			itemSequenceID := xchatItemGapMaxSequenceID(item)
			truncated := latestMessage != nil && item.HasMore && !xchatItemReachesMessage(item, latestMessage)
			if truncated && !repairTruncatedItems && !removedFromGroup {
				tc.xchatUncheckedInboxGaps.Store(conversationID, struct{}{})
			}
			_, unchecked := tc.xchatUncheckedInboxGaps.Load(conversationID)
			itemHandled := !unchecked && itemSequenceID != "" && handledSequenceID != "" && compareIntStrings(itemSequenceID, handledSequenceID) <= 0
			repairConversationGap := !removedFromGroup && latestMessage != nil && keyErr == nil && syncErr == nil && ((repairTruncatedItems && truncated && !itemHandled) ||
				processor.ConversationGapUnresolved(conversationID))
			if removedFromGroup && keyErr == nil && syncErr == nil {
				processor.MarkConversationCaughtUp(conversationID)
				tc.xchatUncheckedInboxGaps.Delete(conversationID)
			}
			if repairConversationGap {
				if gapErr := tc.catchupXChatConversationGap(pageCtx, conversationID, "", ""); gapErr != nil {
					log.Warn().
						Err(gapErr).
						Str("conversation_id", conversationID).
						Msg("Failed to repair XChat inbox conversation gap; continuing with latest events")
					processor.MarkConversationGapUnresolved(conversationID)
					if onGapRateLimit != nil && errors.Is(gapErr, twittermeow.ErrRatelimitExceeded) {
						var rateLimitErr twittermeow.RateLimitError
						errors.As(gapErr, &rateLimitErr)
						onGapRateLimit(conversationID, rateLimitErr.Reset)
					}
				} else {
					processor.MarkConversationCaughtUp(conversationID)
					tc.xchatUncheckedInboxGaps.Delete(conversationID)
				}
			}

			if syncErr != nil {
				return syncErr
			}
			var latestMessageTS time.Time
			var latestMessageID string
			if latestMessage != nil {
				latestMessageTS, latestMessageID = latestMessage.Timestamp, ParseMessageID(latestMessage.ID)
			}
			messageErr := processor.ProcessMessageAndReadEvents(pageCtx, item, latestMessageTS, latestMessageID)
			if messageErr != nil {
				if errors.Is(messageErr, twittermeow.ErrXChatFailurePersistence) {
					return messageErr
				}
				log.Warn().
					Err(messageErr).
					Str("conversation_id", conversationID).
					Msg("Failed to process message/read events")
				if pageCtx.Err() != nil {
					return pageCtx.Err()
				}
			} else if keyErr == nil && !processor.ConversationGapUnresolved(conversationID) {
				return processor.ResolveInboxItemFailures(pageCtx, item)
			}
			return nil
		})
	}
	return pageMissing, errors.Join(g.Wait(), processor.FailedEventPersistenceError())
}

const maxXChatGapRepairRateLimitWait = 2 * time.Minute

func (tc *TwitterClient) retryRateLimitedXChatGaps(
	ctx context.Context,
	log zerolog.Logger,
	gaps map[string]time.Time,
	maxSequenceID string,
	messagePullVersion *int,
	onCheckpoint func(),
) {
	processor := tc.client.GetXChatProcessor()
	var conversationIDs []string
	var reset time.Time
	for id, r := range gaps {
		if !processor.ConversationGapUnresolved(id) {
			continue
		}
		conversationIDs = append(conversationIDs, id)
		if r.After(reset) {
			reset = r
		}
	}
	if len(conversationIDs) == 0 {
		return
	}
	wait := maxXChatGapRepairRateLimitWait
	if !reset.IsZero() {
		wait = time.Until(reset)
	}
	if wait > maxXChatGapRepairRateLimitWait {
		log.Warn().Int("conversations", len(conversationIDs)).Time("rate_limit_reset", reset).Msg("Skipping rate-limited XChat gap retry; wait exceeds cap")
		return
	}
	go func() {
		if !waitForXChatInboxRetry(ctx, wait) {
			return
		}
		var repaired []string
		for _, id := range conversationIDs {
			if !processor.ConversationGapUnresolved(id) {
				continue
			}
			if err := tc.catchupXChatConversationGap(ctx, id, "", ""); err != nil {
				log.Warn().Err(err).Str("conversation_id", id).Msg("Failed to repair XChat gap after rate limit reset")
				if errors.Is(err, twittermeow.ErrRatelimitExceeded) || ctx.Err() != nil {
					break
				}
				continue
			}
			repaired = append(repaired, id)
		}
		tc.xchatInboxSyncLock.Lock()
		defer tc.xchatInboxSyncLock.Unlock()
		if ctx.Err() != nil {
			return
		}
		for _, id := range repaired {
			processor.MarkConversationCaughtUp(id)
			tc.xchatUncheckedInboxGaps.Delete(id)
		}
		checkpointBlocked := processor.SequenceCheckpointBlocked()
		log.Info().Int("conversations", len(conversationIDs)).Int("repaired", len(repaired)).Bool("checkpoint_blocked", checkpointBlocked).Msg("Finished retrying rate-limited XChat gap repairs")
		if checkpointBlocked {
			return
		}
		if err := tc.saveXChatInboxCheckpoint(ctx, nil, maxSequenceID, messagePullVersion); err == nil {
			onCheckpoint()
		}
	}()
}

func xchatItemGapMaxSequenceID(item *response.XChatInboxItem) string {
	if item == nil {
		return ""
	}
	conversationID := item.ConversationDetail.ConversationID
	maxSeqID := xchatItemMaxSequenceID(item)
	update := func(raw string) {
		if raw == "" {
			return
		}
		evt, err := twittermeow.DecodeMessageEvent(raw)
		if err != nil || evt.SequenceId == nil || *evt.SequenceId == "" {
			return
		}
		if evt.ConversationId != nil && *evt.ConversationId != "" && conversationID != "" && *evt.ConversationId != conversationID {
			return
		}
		if compareIntStrings(*evt.SequenceId, maxSeqID) > 0 {
			maxSeqID = *evt.SequenceId
		}
	}
	for _, raw := range item.LatestConversationKeyChangeEvents {
		update(raw)
	}
	for _, readEvt := range item.LatestReadEventsPerParticipant {
		update(readEvt.LatestMarkConversationReadEvent)
	}
	return maxSeqID
}

func xchatItemReachesMessage(item *response.XChatInboxItem, message *database.Message) bool {
	sequenceID := ParseMessageID(message.ID)
	for _, raw := range slices.Concat(item.LatestMessageEvents, item.EncodedMessageEvents) {
		evt, err := twittermeow.DecodeMessageEvent(raw)
		if err == nil && evt.SequenceId != nil && compareIntStrings(*evt.SequenceId, sequenceID) <= 0 {
			return true
		}
	}
	return false
}

func xchatItemDeleteTimestamps(item *response.XChatInboxItem) (deletedAt, lastMessageAt time.Time, deleteSeqID string) {
	encoded := slices.Concat(item.LatestMessageEvents, item.EncodedMessageEvents, []string{item.LatestNotifiableMessageCreateEvent})
	for _, raw := range encoded {
		if raw == "" {
			continue
		}
		evt, err := twittermeow.DecodeMessageEvent(raw)
		if err != nil || evt.Detail == nil {
			continue
		}
		ts := methods.ParseMsecTimestamp(ptr.Val(evt.CreatedAtMsec))
		if evt.Detail.ConversationDeleteEvent != nil && ts.After(deletedAt) {
			deletedAt = ts
			deleteSeqID = ptr.Val(evt.SequenceId)
		} else if evt.Detail.MessageCreateEvent != nil && ts.After(lastMessageAt) {
			lastMessageAt = ts
		}
	}
	return deletedAt, lastMessageAt, deleteSeqID
}

func (tc *TwitterClient) isXChatItemDeletedByViewer(item *response.XChatInboxItem) bool {
	if item == nil || !item.IsDeletedByViewer {
		return false
	}
	deletedAt, lastMessageAt, _ := xchatItemDeleteTimestamps(item)
	return deletedAt.IsZero() || !lastMessageAt.After(deletedAt)
}

func (tc *TwitterClient) isDeletedXChatConversationWithoutRoom(ctx context.Context, item *response.XChatInboxItem) bool {
	deletedAt, lastMessageAt, _ := xchatItemDeleteTimestamps(item)
	if deletedAt.IsZero() || lastMessageAt.After(deletedAt) {
		return false
	}
	portalKeys := []networkid.PortalKey{tc.MakePortalKeyFromID(item.ConversationDetail.ConversationID)}
	if restKey, ok := restGroupPortalAliasKey(portalKeys[0]); ok {
		portalKeys = append(portalKeys, restKey)
	}
	for _, portalKey := range portalKeys {
		portal, err := tc.connector.br.GetExistingPortalByKey(ctx, portalKey)
		if err != nil || (portal != nil && portal.MXID != "") {
			return false
		}
	}
	return true
}

func (tc *TwitterClient) deleteExistingXChatPortal(ctx context.Context, item *response.XChatInboxItem) (kept bool, err error) {
	conversationID := item.ConversationDetail.ConversationID
	if tc.connector == nil || tc.connector.br == nil || tc.userLogin == nil || conversationID == "" {
		return false, nil
	}
	deletedAt, lastMessageAt, deleteSeqID := xchatItemDeleteTimestamps(item)
	cutoffTS := deletedAt
	streamOrder := methods.ParseSnowflakeInt(deleteSeqID)
	if cutoffTS.IsZero() {
		cutoffTS = lastMessageAt
		streamOrder = methods.ParseSnowflakeInt(xchatItemMaxSequenceID(item))
	}
	portalKeys := []networkid.PortalKey{tc.MakePortalKeyFromID(conversationID)}
	if restKey, ok := restGroupPortalAliasKey(portalKeys[0]); ok {
		portalKeys = append(portalKeys, restKey)
	}
	for _, portalKey := range portalKeys {
		portal, err := tc.connector.br.GetExistingPortalByKey(ctx, portalKey)
		if err != nil {
			return false, fmt.Errorf("check existing XChat portal for deletion: %w", err)
		}
		if portal == nil || portal.MXID == "" {
			continue
		}
		if !cutoffTS.IsZero() {
			newerMessage, err := tc.connector.br.DB.Message.GetFirstNonFakePartAfterTime(ctx, portalKey, cutoffTS)
			if err != nil {
				return false, fmt.Errorf("check newer messages before deleting XChat portal %s: %w", conversationID, err)
			} else if newerMessage != nil {
				kept = true
				continue
			}
		}
		result := tc.userLogin.QueueRemoteEvent(&simplevent.ChatDelete{
			EventMeta: simplevent.EventMeta{
				Type:      bridgev2.RemoteEventChatDelete,
				PortalKey: portalKey,
				LogContext: func(c zerolog.Context) zerolog.Context {
					return c.Str("conversation_id", conversationID)
				},
				StreamOrder: streamOrder,
				Timestamp:   cutoffTS,
			},
			OnlyForMe: true,
		})
		if !xchatRemoteEventHandled(result) {
			return false, fmt.Errorf("delete XChat portal %s: %v", conversationID, result.Error)
		}
	}
	return kept, nil
}

type xchatHandoffResume struct {
	Cursor             *payload.XChatCursor
	MaxSequenceID      string
	MessagePullVersion *int
}

func (tc *TwitterClient) syncXChatInboxAfterConnect(
	ctx context.Context,
	getMaxSequenceID func() string,
	setMaxSequenceID func(string),
	getMessagePullVersion func() *int,
	setMessagePullVersion func(*int),
	resume *xchatHandoffResume,
	drain twittermeow.XChatLiveDrain,
) (*xchatHandoffResume, error) {
	tc.xchatInboxSyncLock.Lock()
	defer tc.xchatInboxSyncLock.Unlock()
	if ctx.Err() != nil {
		return resume, ctx.Err()
	}

	log := zerolog.Ctx(ctx).With().Str("component", "xchat_socket_catchup").Logger()
	meta := tc.userLogin.Metadata.(*UserLoginMetadata)
	maxSequenceID := maxXChatSequenceID(getMaxSequenceID(), meta.MaxUserSequenceID)
	messagePullVersion := getMessagePullVersion()
	if meta.MessagePullVersion != nil {
		messagePullVersion = cloneXChatInt(meta.MessagePullVersion)
	}

	processor := tc.client.GetXChatProcessor()
	publishedSequence := maxSequenceID
	processor.SetSequenceIDCallback(nil)
	defer func() {
		processor.CapHandledSequenceID(publishedSequence)
		processor.SetSequenceIDCallback(setMaxSequenceID)
	}()

	state := xchatInboxCatchupState{
		MaxSequenceID:      maxSequenceID,
		MessagePullVersion: messagePullVersion,
		Cursor:             xchatInboxCursorFromMetadata(meta.XChatInboxCursor),
	}
	if resume != nil {
		state.MaxSequenceID = resume.MaxSequenceID
		if resume.MessagePullVersion != nil {
			state.MessagePullVersion = cloneXChatInt(resume.MessagePullVersion)
		}
		state.Cursor = resume.Cursor
	}
	var rateLimited bool
	var rateLimitedCursor *payload.XChatCursor
	var fetchedSequenceID string
	var fetchedMessagePullVersion *int
	fetched := func(page response.XChatInboxPage) response.XChatInboxPage {
		if page.MaxUserSequenceID != nil {
			fetchedSequenceID = maxXChatSequenceID(fetchedSequenceID, *page.MaxUserSequenceID)
		}
		if page.MessagePullVersion != nil {
			fetchedMessagePullVersion = cloneXChatInt(page.MessagePullVersion)
		}
		return page
	}
	var totalItems atomic.Int32
	var rateLimitedMu sync.Mutex
	rateLimitedGaps := map[string]time.Time{}
	onGapRateLimit := func(conversationID string, reset time.Time) {
		rateLimitedMu.Lock()
		if prev, ok := rateLimitedGaps[conversationID]; !ok || reset.After(prev) {
			rateLimitedGaps[conversationID] = reset
		}
		rateLimitedMu.Unlock()
	}
	ops := xchatInboxCatchupOps{
		FetchInitial: func(ctx context.Context, variables *payload.GetInitialXChatPageQueryVariables) (response.XChatInboxPage, error) {
			log.Info().Str("max_sequence_id", variables.MaxLocalSequenceId).Msg("Fetching XChat reconnect catch-up page")
			resp, err := tc.client.GetInitialXChatPage(ctx, variables)
			if err != nil {
				rateLimited = errors.Is(err, twittermeow.ErrRatelimitExceeded)
				return response.XChatInboxPage{}, err
			}
			return fetched(resp.Data.GetInboxPage), nil
		},
		FetchNext: func(ctx context.Context, variables *payload.GetInboxPageRequestQueryVariables) (response.XChatInboxPage, error) {
			resp, err := tc.client.GetInboxPageRequest(ctx, variables)
			if err != nil {
				if errors.Is(err, twittermeow.ErrRatelimitExceeded) {
					rateLimited, rateLimitedCursor = true, variables.ContinueCursor
				}
				return response.XChatInboxPage{}, err
			}
			return fetched(resp.Data.GetInboxPage), nil
		},
		ProcessPage: func(ctx context.Context, page response.XChatInboxPage) (xchatInboxPageProcessResult, error) {
			_, err := tc.processXChatInboxPage(ctx, page, &totalItems, true, onGapRateLimit)
			if err != nil {
				rateLimited = false
			}
			return xchatInboxPageProcessResult{
				CheckpointBlocked: processor.SequenceCheckpointBlocked(),
			}, err
		},
	}
	var result xchatInboxCatchupResult
	for {
		partial := resume != nil && state.Cursor != nil
		runDrain := drain
		if partial {
			runDrain = nil
		}
		rateLimited, rateLimitedCursor = false, nil
		fetchedSequenceID = state.MaxSequenceID
		fetchedMessagePullVersion = cloneXChatInt(state.MessagePullVersion)
		var err error
		result, err = runXChatPriorityCatchup(ctx, state, ops, tc.prepareXChatSnapshotProfiles, processor.ConversationRecoveryPending, runDrain)
		if err != nil {
			if !rateLimited {
				return nil, err
			}
			next := &xchatHandoffResume{
				Cursor:             rateLimitedCursor,
				MaxSequenceID:      state.MaxSequenceID,
				MessagePullVersion: cloneXChatInt(state.MessagePullVersion),
			}
			if rateLimitedCursor != nil {
				next.MaxSequenceID = fetchedSequenceID
				next.MessagePullVersion = cloneXChatInt(fetchedMessagePullVersion)
			}
			return next, err
		}
		if !partial {
			break
		}
		state.MaxSequenceID = fetchedSequenceID
		state.MessagePullVersion = cloneXChatInt(fetchedMessagePullVersion)
		state.Cursor = nil
	}

	if !processor.SequenceCheckpointBlocked() {
		if err := tc.saveXChatInboxCheckpoint(ctx, nil, result.MaxSequenceID, result.MessagePullVersion); err != nil {
			return nil, err
		}
		publishedSequence = result.MaxSequenceID
	}
	setMaxSequenceID(publishedSequence)
	if !processor.SequenceCheckpointBlocked() {
		setMessagePullVersion(result.MessagePullVersion)
	}
	result.CheckpointBlocked = processor.SequenceCheckpointBlocked()
	completionLog := log.Info()
	if result.CheckpointBlocked {
		failed, failedConversations, unresolvedGaps, oldestFailed := processor.CheckpointBlockers()
		completionLog = log.Warn().
			Int("pending_failed_events", failed).
			Int("pending_failed_conversations", failedConversations).
			Int("unresolved_conversation_gaps", unresolvedGaps).
			Str("oldest_pending_failed_sequence_id", oldestFailed)
	}
	completionLog.
		Int("pages", result.Pages).
		Int("items", result.Items).
		Str("max_sequence_id", publishedSequence).
		Bool("checkpoint_blocked", result.CheckpointBlocked).
		Bool("resumed", resume != nil).
		Msg("XChat reconnect catch-up completed")
	if len(rateLimitedGaps) > 0 {
		retrySeq := maxXChatSequenceID(result.MaxSequenceID, result.PendingMaxSequenceID)
		retryPullVer := result.MessagePullVersion
		if result.PendingMessagePullVersion != nil {
			retryPullVer = result.PendingMessagePullVersion
		}
		tc.retryRateLimitedXChatGaps(ctx, log, rateLimitedGaps, retrySeq, retryPullVer, func() {
			setMaxSequenceID(retrySeq)
			setMessagePullVersion(retryPullVer)
		})
	}
	return nil, nil
}

// runXChatPriorityCatchup uses runXChatInboxCatchup to collect inbox pages, then
// processes conversations referenced by queued live messages before dispatching
// those messages. Remaining conversations are processed in batches between drains.
// If the snapshot exceeds the buffer limits or cannot be safely reordered,
// pages are processed in fetch order before draining live messages.
func runXChatPriorityCatchup(ctx context.Context, state xchatInboxCatchupState, ops xchatInboxCatchupOps, prepare func(context.Context, []response.XChatInboxPage) error, recoveryPending func(string) bool, drain twittermeow.XChatLiveDrain) (xchatInboxCatchupResult, error) {
	var pages []response.XChatInboxPage
	bufferedBytes, bufferedItems := 0, 0
	fallback := drain == nil
	collect := ops
	collect.Checkpoint = nil
	seen := map[payload.XChatCursor]bool{}
	collect.FetchNext = func(ctx context.Context, vars *payload.GetInboxPageRequestQueryVariables) (response.XChatInboxPage, error) {
		if !fallback {
			key := *vars.ContinueCursor
			if seen[key] {
				return response.XChatInboxPage{}, fmt.Errorf("XChat inbox cursor cycle")
			}
			seen[key] = true
		}
		return ops.FetchNext(ctx, vars)
	}
	collect.ProcessPage = func(ctx context.Context, page response.XChatInboxPage) (xchatInboxPageProcessResult, error) {
		if !fallback {
			encoded, err := json.Marshal(page)
			if err != nil {
				return xchatInboxPageProcessResult{}, err
			}
			bufferedBytes += len(encoded)
			bufferedItems += len(page.Items)
			fallback = len(pages) >= 128 || bufferedBytes > 16<<20 || bufferedItems > 4096 || page.MessageEventsCursor != nil
			for i := range page.Items {
				fallback = fallback || !twittermeow.XChatInboxItemIsConversationScoped(&page.Items[i])
			}
		}
		if fallback {
			seen = nil
			for _, buffered := range pages {
				if _, err := ops.ProcessPage(ctx, buffered); err != nil {
					return xchatInboxPageProcessResult{}, err
				}
			}
			pages = nil
			processed, err := ops.ProcessPage(ctx, page)
			// Ignore sequence progress from on-demand history.
			processed.MaxSequenceID = ""
			if page.MessageEventsCursor != nil {
				processed.MaxSequenceID = page.MessageEventsCursor.MaxLocalSequenceID
				for _, encoded := range page.EncodedMessageEvents {
					if event, decodeErr := twittermeow.DecodeMessageEvent(encoded); decodeErr == nil && event.SequenceId != nil {
						processed.MaxSequenceID = maxXChatSequenceID(processed.MaxSequenceID, *event.SequenceId)
					}
				}
			}
			return processed, err
		}
		pages = append(pages, page)
		return xchatInboxPageProcessResult{}, nil
	}
	result, err := runXChatInboxCatchup(ctx, state, collect)
	if errors.Is(err, twittermeow.ErrRatelimitExceeded) {
		for _, page := range pages {
			if _, processErr := ops.ProcessPage(ctx, page); processErr != nil {
				return result, processErr
			}
		}
	}
	if err != nil {
		return result, err
	}
	if !fallback {
		if err = prepare(ctx, pages); err != nil {
			return result, err
		}
		pending := map[string][]response.XChatInboxItem{}
		order := []string{}
		for _, page := range pages {
			for _, item := range page.Items {
				id := item.ConversationDetail.ConversationID
				if _, ok := pending[id]; !ok {
					order = append(order, id)
				}
				pending[id] = append(pending[id], item)
			}
		}
		apply := func(ctx context.Context, items []response.XChatInboxItem) error {
			for _, item := range items {
				if _, err := ops.ProcessPage(ctx, response.XChatInboxPage{Items: []response.XChatInboxItem{item}}); err != nil {
					return err
				}
			}
			return nil
		}
		applyIDs := func(ids []string) error {
			for _, id := range ids {
				if err := apply(ctx, pending[id]); err != nil {
					return err
				}
				delete(pending, id)
			}
			return nil
		}
		before := func(message *payload.Message) error {
			ids := twittermeow.XChatMessageConversations(message, "")
			if ids == nil {
				return applyIDs(order)
			}
			if err := applyIDs(ids); err != nil {
				return err
			}
			for _, id := range ids {
				if recoveryPending(id) {
					return applyIDs(order)
				}
			}
			return nil
		}
		for offset := 0; offset < len(order); offset += 10 {
			if err = drain(before); err != nil {
				return result, err
			}
			group, groupCtx := errgroup.WithContext(ctx)
			for _, id := range order[offset:min(offset+10, len(order))] {
				items := pending[id]
				delete(pending, id)
				group.Go(func() error { return apply(groupCtx, items) })
			}
			if err = group.Wait(); err != nil {
				return result, err
			}
		}
	}
	if drain != nil {
		err = drain(nil)
	}
	return result, err
}

// Deferred rooms must use the newest profiles from the snapshot.
func (tc *TwitterClient) prepareXChatSnapshotProfiles(ctx context.Context, pages []response.XChatInboxPage) error {
	var missing []string
	strip := func(input []response.XChatUserResult) []response.XChatUserResult {
		users := append([]response.XChatUserResult(nil), input...)
		for i := range users {
			if id, _ := xchatUserFromResult(users[i]); id != "" {
				users[i].RestID = id
				users[i].Result = nil
			}
		}
		return users
	}
	for p := range pages {
		if err := ctx.Err(); err != nil {
			return err
		}
		pages[p].Items = append([]response.XChatInboxItem(nil), pages[p].Items...)
		for i := range pages[p].Items {
			missing = append(missing, tc.cacheUsersFromItem(&pages[p].Items[i])...)
			detail := &pages[p].Items[i].ConversationDetail
			detail.ParticipantsResults = strip(detail.ParticipantsResults)
			detail.GroupMembersResults = strip(detail.GroupMembersResults)
			detail.GroupAdminsResults = strip(detail.GroupAdminsResults)
		}
	}
	if err := tc.ensureUsersInCacheByID(ctx, missing); err != nil {
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Failed to prefetch snapshot users")
	}
	return ctx.Err()
}
