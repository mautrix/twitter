package twittermeow

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/crypto"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/methods"
)

// XChatEventHandler processes XChat events.
// Returns true if the event was successfully handled.
type XChatEventHandler func(ctx context.Context, evt types.TwitterEvent) bool

// SequenceIDCallback is called with the sequence ID of each processed event.
type SequenceIDCallback func(seqID string)

// XChatGapHandler backfills a conversation before the current live event is
// emitted when the processor detects a reconnect or a sequence discontinuity.
type XChatGapHandler func(ctx context.Context, conversationID, previousSequenceID, currentSequenceID string) error

// XChatEventProcessor processes XChat websocket events and converts them
// to TwitterEvent types for the bridge.
type XChatEventProcessor struct {
	client             *Client
	eventHandler       XChatEventHandler
	sequenceIDCallback SequenceIDCallback
	gapHandler         XChatGapHandler
	log                zerolog.Logger
	failedEventLock    sync.Mutex
	failedEvents       map[string]string
	persistFailure     func(context.Context, map[string]string) error
	persistenceErr     error

	sequenceStateLock          sync.Mutex
	lastConversationSequence   map[string]string
	reconnectGeneration        uint64
	catchupGeneration          map[string]uint64
	unresolvedConversationGaps map[string]struct{}
	maxHandledSequenceID       string
	checkpointPublicationHolds int
	recentHandledSequences     map[string]struct{}
	recentHandledSequenceOrder []string

	unsupportedEncryptionLogged sync.Map

	keyRefreshLock sync.Mutex
	keyRefreshes   map[string]*keyRefresh
}

// keyRefresh shares one conversation data fetch per missing key version across concurrent and replayed messages.
type keyRefresh struct {
	done       chan struct{}
	notForUs   bool
	refreshErr error
	err        error
	at         time.Time
}

const (
	failedKeyRefreshTTL  = 30 * time.Second
	keyRefreshCacheLimit = 1024
)

func newXChatEventProcessor(client *Client) *XChatEventProcessor {
	return &XChatEventProcessor{
		client:                     client,
		log:                        client.Logger.With().Str("component", "xchat_processor").Logger(),
		lastConversationSequence:   make(map[string]string),
		catchupGeneration:          make(map[string]uint64),
		unresolvedConversationGaps: make(map[string]struct{}),
		failedEvents:               make(map[string]string),
		recentHandledSequences:     make(map[string]struct{}),
		keyRefreshes:               make(map[string]*keyRefresh),
	}
}

func (p *XChatEventProcessor) emitKeyNotForUsNotice(ctx context.Context, evt *payload.MessageEvent, isUserMetadata bool) error {
	if isUserMetadata || p.isBeforeSnapshotBoundary(ctx, evt) {
		return nil
	}
	return p.emitEvent(ctx, ConvertXChatUndecryptableNotice(evt))
}

func (p *XChatEventProcessor) refreshKey(
	ctx context.Context,
	cacheKey string,
	keepOnSuccess bool,
	fetch func(context.Context) (notForUs bool, refreshErr, err error),
) (notForUs bool, refreshErr, err error) {
	p.keyRefreshLock.Lock()
	refresh := p.keyRefreshes[cacheKey]
	for refresh != nil && (refresh.notForUs || refresh.at.IsZero() || time.Since(refresh.at) <= failedKeyRefreshTTL) {
		p.keyRefreshLock.Unlock()
		select {
		case <-refresh.done:
		case <-ctx.Done():
			return false, ctx.Err(), ctx.Err()
		}
		p.keyRefreshLock.Lock()
		isCanceled := errors.Is(refresh.err, context.Canceled) || errors.Is(refresh.err, context.DeadlineExceeded) ||
			errors.Is(refresh.refreshErr, context.Canceled) || errors.Is(refresh.refreshErr, context.DeadlineExceeded)
		if p.keyRefreshes[cacheKey] == refresh || !isCanceled {
			p.keyRefreshLock.Unlock()
			return refresh.notForUs, refresh.refreshErr, refresh.err
		}
		refresh = p.keyRefreshes[cacheKey]
	}
	if len(p.keyRefreshes) >= keyRefreshCacheLimit {
		p.evictKeyRefreshesLocked()
	}
	refresh = &keyRefresh{done: make(chan struct{})}
	p.keyRefreshes[cacheKey] = refresh
	p.keyRefreshLock.Unlock()

	defer func() {
		p.keyRefreshLock.Lock()
		refresh.notForUs, refresh.refreshErr, refresh.err, refresh.at = notForUs, refreshErr, err, time.Now()
		if (!keepOnSuccess && !notForUs && err == nil) || ctx.Err() != nil {
			if p.keyRefreshes[cacheKey] == refresh {
				delete(p.keyRefreshes, cacheKey)
			}
		}
		close(refresh.done)
		p.keyRefreshLock.Unlock()
	}()
	return fetch(ctx)
}

func (p *XChatEventProcessor) refreshMissingKey(ctx context.Context, conversationID, keyVersion string) (notForUs bool, refreshErr, err error) {
	return p.refreshKey(ctx, conversationID+"|"+keyVersion, false, func(ctx context.Context) (bool, error, error) {
		return p.fetchMissingKey(ctx, conversationID, keyVersion)
	})
}

func (p *XChatEventProcessor) evictKeyRefreshesLocked() {
	maps.DeleteFunc(p.keyRefreshes, func(_ string, refresh *keyRefresh) bool {
		return !refresh.at.IsZero() && !refresh.notForUs && time.Since(refresh.at) > failedKeyRefreshTTL
	})
	for cacheKey, refresh := range p.keyRefreshes {
		if len(p.keyRefreshes) < keyRefreshCacheLimit {
			break
		} else if !refresh.at.IsZero() {
			delete(p.keyRefreshes, cacheKey)
		}
	}
}

func (p *XChatEventProcessor) fetchMissingKey(ctx context.Context, conversationID, keyVersion string) (notForUs bool, refreshErr, err error) {
	refreshErr = p.client.RefreshConversationKeys(ctx, conversationID)
	if refreshErr != nil {
		p.log.Warn().Err(refreshErr).
			Str("conversation_id", conversationID).
			Msg("Failed to refresh conversation keys")
	}
	// A refresh can store the requested key even if another key-change event
	// on the same response was malformed, so always retry the local lookup.
	convKey, err := p.client.keyManager.GetConversationKey(ctx, conversationID, keyVersion)
	if err == nil && (convKey == nil || len(convKey.Key) == 0) {
		err = crypto.ErrKeyNotFound
	}
	if err == nil {
		return false, refreshErr, nil
	} else if errors.Is(err, crypto.ErrKeyNotForUs) {
		return true, refreshErr, crypto.ErrKeyNotForUs
	} else if refreshErr != nil {
		err = errors.Join(err, refreshErr)
	}
	return false, refreshErr, err
}

func (p *XChatEventProcessor) refreshDecryptFailedKey(ctx context.Context, conversationID, keyVersion string) (refreshErr, retryableErr error) {
	_, refreshErr, retryableErr = p.refreshKey(ctx, "decrypt|"+conversationID+"|"+keyVersion, true, func(ctx context.Context) (bool, error, error) {
		fetchErr, storeErr, eventErr := p.client.refreshConversationKeys(ctx, conversationID)
		combined := errors.Join(fetchErr, storeErr, eventErr)
		if combined != nil {
			p.log.Warn().Err(combined).
				Str("conversation_id", conversationID).
				Str("key_version", keyVersion).
				Msg("Failed to refresh conversation keys after decrypt failure")
		}
		return false, combined, errors.Join(fetchErr, storeErr)
	})
	return refreshErr, retryableErr
}

// SetFailedEventPersistence restores durable failures before the first connection.
// They survive ordering-state resets and only clear when that exact event succeeds.
func (p *XChatEventProcessor) SetFailedEventPersistence(failed map[string]string, persist func(context.Context, map[string]string) error) error {
	for sequence, conversation := range failed {
		if _, valid := normalizeXChatSequenceID(sequence); !valid || sequence == "" || conversation == "" {
			return errors.New("invalid persisted XChat event identity")
		}
	}
	p.failedEventLock.Lock()
	defer p.failedEventLock.Unlock()
	p.sequenceStateLock.Lock()
	defer p.sequenceStateLock.Unlock()
	p.failedEvents = maps.Clone(failed)
	p.persistFailure = persist
	p.persistenceErr = nil
	return nil
}

var ErrXChatFailurePersistence = errors.New("failed to persist XChat event failure state")

const recentHandledSequenceLimit = 256

func (p *XChatEventProcessor) FailedEventPersistenceError() error {
	p.sequenceStateLock.Lock()
	defer p.sequenceStateLock.Unlock()
	return p.persistenceErr
}

func (p *XChatEventProcessor) RetryFailedEventPersistence(ctx context.Context) error {
	p.failedEventLock.Lock()
	defer p.failedEventLock.Unlock()
	p.sequenceStateLock.Lock()
	if p.persistenceErr == nil || p.persistFailure == nil {
		p.sequenceStateLock.Unlock()
		return nil
	}
	pending := maps.Clone(p.failedEvents)
	persist := p.persistFailure
	p.sequenceStateLock.Unlock()
	err := persist(context.WithoutCancel(ctx), pending)
	p.sequenceStateLock.Lock()
	defer p.sequenceStateLock.Unlock()
	if err != nil {
		p.persistenceErr = fmt.Errorf("%w: %w", ErrXChatFailurePersistence, err)
		return p.persistenceErr
	}
	p.persistenceErr = nil
	p.log.Info().
		Int("pending_failed_events", len(pending)).
		Msg("Saved XChat event failure state after an earlier save failed")
	return nil
}

func (p *XChatEventProcessor) updateFailedEvent(ctx context.Context, conversationID, sequenceID string, failed bool) error {
	p.failedEventLock.Lock()
	defer p.failedEventLock.Unlock()
	p.sequenceStateLock.Lock()
	if p.persistFailure == nil {
		p.sequenceStateLock.Unlock()
		return nil
	}
	previous, pending := p.failedEvents[sequenceID]
	if !failed && !pending {
		p.sequenceStateLock.Unlock()
		return nil
	}
	_, validSequence := normalizeXChatSequenceID(sequenceID)
	if !validSequence || conversationID == "" || sequenceID == "" || pending && previous != conversationID {
		p.sequenceStateLock.Unlock()
		return fmt.Errorf("%w: invalid event identity", ErrXChatFailurePersistence)
	}
	next := maps.Clone(p.failedEvents)
	if failed {
		if next == nil {
			next = make(map[string]string)
		}
		next[sequenceID] = conversationID
		p.failedEvents = next
	} else {
		delete(next, sequenceID)
	}
	persist := p.persistFailure
	p.sequenceStateLock.Unlock()
	err := persist(context.WithoutCancel(ctx), next)
	p.sequenceStateLock.Lock()
	defer p.sequenceStateLock.Unlock()
	if err != nil {
		p.persistenceErr = fmt.Errorf("%w: %w", ErrXChatFailurePersistence, err)
		return p.persistenceErr
	}
	p.persistenceErr = nil
	if !failed {
		p.failedEvents = next
	}
	return nil
}

func (p *XChatEventProcessor) ResolveInboxItemFailures(ctx context.Context, item *response.XChatInboxItem) error {
	conversationID := item.ConversationDetail.ConversationID
	maxSequenceID := ""
	for _, encoded := range slices.Concat(item.LatestMessageEvents, item.EncodedMessageEvents) {
		evt, err := DecodeMessageEvent(encoded)
		if err == nil && evt.SequenceId != nil && compareXChatSequenceIDs(*evt.SequenceId, maxSequenceID) > 0 {
			maxSequenceID = *evt.SequenceId
		}
	}
	if maxSequenceID == "" {
		return nil
	}
	resolved, pending, err := p.dropFailedEvents(ctx, conversationID, func(sequenceID string) bool {
		return compareXChatSequenceIDs(sequenceID, maxSequenceID) <= 0
	})
	if err != nil || resolved == 0 {
		return err
	}
	p.log.Info().
		Str("conversation_id", conversationID).
		Int("resolved_failed_events", resolved).
		Int("pending_failed_events", pending).
		Msg("Dropped pending XChat event failures covered by inbox sync")
	return nil
}

func (p *XChatEventProcessor) dropDeletedFailedEvents(ctx context.Context, conversationID string, deleted func(sequenceID string) bool) error {
	resolved, pending, err := p.dropFailedEvents(ctx, conversationID, deleted)
	if err != nil || resolved == 0 {
		return err
	}
	p.log.Info().
		Str("conversation_id", conversationID).
		Int("resolved_failed_events", resolved).
		Int("pending_failed_events", pending).
		Msg("Dropped pending XChat event failures for deleted messages")
	return nil
}

func (p *XChatEventProcessor) dropFailedEvents(ctx context.Context, conversationID string, drop func(sequenceID string) bool) (resolved, pending int, err error) {
	p.failedEventLock.Lock()
	defer p.failedEventLock.Unlock()
	p.sequenceStateLock.Lock()
	if p.persistFailure == nil || conversationID == "" {
		p.sequenceStateLock.Unlock()
		return 0, 0, nil
	}
	var next map[string]string
	for sequenceID, failedConversationID := range p.failedEvents {
		if failedConversationID == conversationID && drop(sequenceID) {
			if next == nil {
				next = maps.Clone(p.failedEvents)
			}
			delete(next, sequenceID)
		}
	}
	if next == nil {
		p.sequenceStateLock.Unlock()
		return 0, 0, nil
	}
	resolved = len(p.failedEvents) - len(next)
	persist := p.persistFailure
	p.sequenceStateLock.Unlock()
	err = persist(context.WithoutCancel(ctx), next)
	p.sequenceStateLock.Lock()
	defer p.sequenceStateLock.Unlock()
	if err != nil {
		p.persistenceErr = fmt.Errorf("%w: %w", ErrXChatFailurePersistence, err)
		return 0, 0, p.persistenceErr
	}
	p.persistenceErr = nil
	p.failedEvents = next
	return resolved, len(next), nil
}

// SetEventHandler sets the handler for processed XChat events.
func (p *XChatEventProcessor) SetEventHandler(handler XChatEventHandler) {
	p.eventHandler = handler
}

// SetSequenceIDCallback sets a callback that will be called with each processed event's sequence ID.
// This can be used to track the max sequence ID for incremental inbox fetching.
func (p *XChatEventProcessor) SetSequenceIDCallback(callback SequenceIDCallback) {
	p.sequenceStateLock.Lock()
	p.sequenceIDCallback = callback
	p.sequenceStateLock.Unlock()
}

// MaxHandledSequenceID returns the highest event sequence that completed
// handling, capped at the handoff cut while queued live frames remain.
func (p *XChatEventProcessor) MaxHandledSequenceID() string {
	p.sequenceStateLock.Lock()
	defer p.sequenceStateLock.Unlock()
	return p.maxHandledSequenceID
}

func (p *XChatEventProcessor) SetGapHandler(handler XChatGapHandler) {
	p.gapHandler = handler
}

// MarkReconnected makes the next live event in each active conversation verify
// that conversation's forward history before emitting the event.
func (p *XChatEventProcessor) MarkReconnected() {
	p.sequenceStateLock.Lock()
	p.reconnectGeneration++
	p.sequenceStateLock.Unlock()
	p.keyRefreshLock.Lock()
	maps.DeleteFunc(p.keyRefreshes, func(_ string, refresh *keyRefresh) bool { return !refresh.at.IsZero() && !refresh.notForUs })
	p.keyRefreshLock.Unlock()
}

func (p *XChatEventProcessor) needsConversationCatchup(conversationID, previousSequenceID string) (needed, previousUnhandled bool) {
	if conversationID == "" {
		return false, false
	}
	p.sequenceStateLock.Lock()
	defer p.sequenceStateLock.Unlock()
	lastSequenceID := p.lastConversationSequence[conversationID]
	_, handled := p.recentHandledSequences[previousSequenceID]
	previousUnhandled = previousSequenceID != "" && !handled &&
		(lastSequenceID == "" || compareXChatSequenceIDs(previousSequenceID, lastSequenceID) > 0)
	_, unresolved := p.unresolvedConversationGaps[conversationID]
	return unresolved || p.catchupGeneration[conversationID] < p.reconnectGeneration || previousUnhandled, previousUnhandled
}

func (p *XChatEventProcessor) markConversationCaughtUp(conversationID string) {
	if conversationID == "" {
		return
	}
	p.sequenceStateLock.Lock()
	p.catchupGeneration[conversationID] = p.reconnectGeneration
	delete(p.unresolvedConversationGaps, conversationID)
	p.sequenceStateLock.Unlock()
}

func (p *XChatEventProcessor) MarkConversationCaughtUp(conversationID string) {
	p.markConversationCaughtUp(conversationID)
}

func (p *XChatEventProcessor) markConversationGapUnresolved(conversationID string) {
	if conversationID == "" || p.gapHandler == nil {
		return
	}
	p.sequenceStateLock.Lock()
	p.unresolvedConversationGaps[conversationID] = struct{}{}
	p.sequenceStateLock.Unlock()
}

// MarkConversationGapUnresolved keeps the global inbox checkpoint behind a
// conversation that could not be imported from an inbox page.
func (p *XChatEventProcessor) MarkConversationGapUnresolved(conversationID string) {
	p.markConversationGapUnresolved(conversationID)
}

// SequenceCheckpointBlocked reports whether at least one conversation still
// has history that must be repaired before the global inbox checkpoint moves.
func (p *XChatEventProcessor) SequenceCheckpointBlocked() bool {
	p.sequenceStateLock.Lock()
	defer p.sequenceStateLock.Unlock()
	return len(p.unresolvedConversationGaps) > 0 || len(p.failedEvents) > 0
}

func (p *XChatEventProcessor) CheckpointBlockers() (failedEvents, failedConversations, unresolvedGaps int, oldestFailedSequenceID string) {
	p.sequenceStateLock.Lock()
	defer p.sequenceStateLock.Unlock()
	conversations := make(map[string]struct{}, len(p.failedEvents))
	for sequenceID, conversationID := range p.failedEvents {
		conversations[conversationID] = struct{}{}
		if oldestFailedSequenceID == "" || compareXChatSequenceIDs(sequenceID, oldestFailedSequenceID) < 0 {
			oldestFailedSequenceID = sequenceID
		}
	}
	return len(p.failedEvents), len(conversations), len(p.unresolvedConversationGaps), oldestFailedSequenceID
}

func (p *XChatEventProcessor) ConversationSequenceID(conversationID string) string {
	p.sequenceStateLock.Lock()
	defer p.sequenceStateLock.Unlock()
	return p.lastConversationSequence[conversationID]
}

// ConversationGapUnresolved reports whether this conversation is preventing
// publication of the global inbox checkpoint.
func (p *XChatEventProcessor) ConversationGapUnresolved(conversationID string) bool {
	p.sequenceStateLock.Lock()
	defer p.sequenceStateLock.Unlock()
	_, unresolved := p.unresolvedConversationGaps[conversationID]
	return unresolved
}

func (p *XChatEventProcessor) CapHandledSequenceID(limit string) {
	p.sequenceStateLock.Lock()
	defer p.sequenceStateLock.Unlock()
	if compareXChatSequenceIDs(p.maxHandledSequenceID, limit) > 0 {
		p.maxHandledSequenceID = limit
	}
}

func (p *XChatEventProcessor) ConversationRecoveryPending(conversationID string) bool {
	p.sequenceStateLock.Lock()
	defer p.sequenceStateLock.Unlock()
	if _, pending := p.unresolvedConversationGaps[conversationID]; pending {
		return true
	}
	for _, id := range p.failedEvents {
		if id == conversationID {
			return true
		}
	}
	return false
}

// ResetSequenceState clears connection-local ordering state before a full
// reconnect. The persisted inbox checkpoint remains the source of truth.
func (p *XChatEventProcessor) ResetSequenceState() {
	p.sequenceStateLock.Lock()
	p.lastConversationSequence = make(map[string]string)
	p.catchupGeneration = make(map[string]uint64)
	p.unresolvedConversationGaps = make(map[string]struct{})
	p.reconnectGeneration = 0
	p.maxHandledSequenceID = ""
	p.checkpointPublicationHolds = 0
	p.recentHandledSequences = make(map[string]struct{})
	p.recentHandledSequenceOrder = nil
	p.sequenceStateLock.Unlock()
}

func (p *XChatEventProcessor) beginCheckpointBatch() {
	p.sequenceStateLock.Lock()
	p.checkpointPublicationHolds++
	p.sequenceStateLock.Unlock()
}

func (p *XChatEventProcessor) finishCheckpointBatch(success bool) {
	p.sequenceStateLock.Lock()
	if p.checkpointPublicationHolds > 0 {
		p.checkpointPublicationHolds--
	}
	checkpointSequenceID := ""
	callback := p.sequenceIDCallback
	if success && p.checkpointPublicationHolds == 0 && len(p.unresolvedConversationGaps) == 0 && len(p.failedEvents) == 0 && callback != nil {
		checkpointSequenceID = p.maxHandledSequenceID
	}
	p.sequenceStateLock.Unlock()
	if checkpointSequenceID != "" {
		callback(checkpointSequenceID)
	}
}

// recordHandledSequence records successful per-conversation progress, but only
// publishes the global maximum after all known conversation gaps are repaired.
func (p *XChatEventProcessor) recordHandledSequence(conversationID, sequenceID string) {
	p.sequenceStateLock.Lock()
	if conversationID != "" && sequenceID != "" &&
		compareXChatSequenceIDs(sequenceID, p.lastConversationSequence[conversationID]) > 0 {
		p.lastConversationSequence[conversationID] = sequenceID
	}
	if sequenceID != "" && compareXChatSequenceIDs(sequenceID, p.maxHandledSequenceID) > 0 {
		p.maxHandledSequenceID = sequenceID
	}
	if _, seen := p.recentHandledSequences[sequenceID]; sequenceID != "" && !seen {
		p.recentHandledSequences[sequenceID] = struct{}{}
		p.recentHandledSequenceOrder = append(p.recentHandledSequenceOrder, sequenceID)
		if len(p.recentHandledSequenceOrder) > recentHandledSequenceLimit {
			delete(p.recentHandledSequences, p.recentHandledSequenceOrder[0])
			p.recentHandledSequenceOrder = p.recentHandledSequenceOrder[1:]
		}
	}
	checkpointSequenceID := ""
	callback := p.sequenceIDCallback
	if p.checkpointPublicationHolds == 0 && len(p.unresolvedConversationGaps) == 0 && len(p.failedEvents) == 0 && callback != nil {
		checkpointSequenceID = p.maxHandledSequenceID
	}
	p.sequenceStateLock.Unlock()
	if checkpointSequenceID != "" {
		callback(checkpointSequenceID)
	}
}

func compareXChatSequenceIDs(a, b string) int {
	a, aValid := normalizeXChatSequenceID(a)
	b, bValid := normalizeXChatSequenceID(b)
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

func normalizeXChatSequenceID(sequenceID string) (string, bool) {
	if sequenceID == "" {
		return "0", true
	}
	for _, char := range sequenceID {
		if char < '0' || char > '9' {
			return "", false
		}
	}
	sequenceID = strings.TrimLeft(sequenceID, "0")
	if sequenceID == "" {
		return "0", true
	}
	return sequenceID, true
}

// ProcessMessage handles a decoded payload.Message from the websocket.
// It may emit zero or more TwitterEvent objects via the event handler.
func (p *XChatEventProcessor) ProcessMessage(ctx context.Context, msg *payload.Message) (err error) {
	if msg == nil {
		return nil
	}
	p.beginCheckpointBatch()
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("panic processing XChat message (%T)", recovered)
		}
		p.finishCheckpointBatch(err == nil)
	}()
	// Handle single MessageEvent
	if msg.MessageEvent != nil {
		if err := p.processMessageEvent(ctx, msg.MessageEvent); err != nil {
			p.log.Err(err).Msg("Failed to process MessageEvent")
			return err
		}
	}

	// Handle MessageInstruction
	if msg.MessageInstruction != nil {
		if err := p.processInstruction(ctx, msg.MessageInstruction); err != nil {
			p.log.Err(err).Msg("Failed to process MessageInstruction")
			return err
		}
	}

	// Handle batched events
	if msg.BatchedMessageEvents != nil {
		for _, evt := range msg.BatchedMessageEvents.MessageEvents {
			if err := p.processMessageEvent(ctx, evt); err != nil {
				p.log.Err(err).Msg("Failed to process batched MessageEvent")
				return err
			}
		}
	}

	return nil
}

// processMessageEvent processes an individual MessageEvent and dispatches the appropriate TwitterEvent.
func (p *XChatEventProcessor) processMessageEvent(ctx context.Context, evt *payload.MessageEvent) error {
	return p.processMessageEventWithGapCatchup(ctx, evt, true)
}

func (p *XChatEventProcessor) processMessageEventWithGapCatchup(
	ctx context.Context,
	evt *payload.MessageEvent,
	allowGapCatchup bool,
) (err error) {
	if evt == nil {
		return nil
	}

	// Advance the incremental catch-up checkpoint only after the event has been
	// processed successfully. Advancing before decryption/queueing can make a
	// failed event permanently invisible to the next reconnect catch-up.
	sequenceID := ptr.Val(evt.SequenceId)
	conversationID := ptr.Val(evt.ConversationId)
	previousSequenceID := ptr.Val(evt.PreviousSequenceId)
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("panic processing XChat message event (%T)", recovered)
		}
		if ctx.Err() != nil {
			err = errors.Join(err, ctx.Err())
		} else {
			err = errors.Join(err, p.updateFailedEvent(ctx, conversationID, sequenceID, err != nil))
		}
		if err == nil {
			p.recordHandledSequence(conversationID, sequenceID)
		} else {
			p.markConversationGapUnresolved(conversationID)
		}
	}()
	needsCatchup, previousUnhandled := false, false
	if allowGapCatchup && p.gapHandler != nil {
		needsCatchup, previousUnhandled = p.needsConversationCatchup(conversationID, previousSequenceID)
	}
	if previousUnhandled {
		// The missed event may belong to any conversation, so every conversation re-verifies like after a reconnect.
		p.sequenceStateLock.Lock()
		p.reconnectGeneration++
		p.sequenceStateLock.Unlock()
	}
	if needsCatchup && p.messageKeyMissing(ctx, evt) {
		p.markConversationGapUnresolved(conversationID)
		p.log.Debug().
			Str("conversation_id", conversationID).
			Str("current_sequence_id", sequenceID).
			Msg("Skipping XChat conversation catch-up because the live event's conversation key is missing")
	} else if needsCatchup {
		p.log.Info().
			Str("conversation_id", conversationID).
			Str("previous_sequence_id", previousSequenceID).
			Str("current_sequence_id", sequenceID).
			Msg("Detected XChat conversation gap, running forward catch-up")
		if catchupErr := p.gapHandler(ctx, conversationID, previousSequenceID, sequenceID); catchupErr != nil {
			// A historical gap must remain retryable, but it must not block the
			// current websocket event. Otherwise a transient Matrix/backfill
			// failure turns into a continuous live-message outage.
			p.markConversationGapUnresolved(conversationID)
			p.log.Warn().Err(catchupErr).
				Msg("XChat conversation catch-up failed; continuing with live event")
		} else {
			p.markConversationCaughtUp(conversationID)
		}
	}
	// Store conversation token if present
	if err := p.storeConversationToken(ctx, evt); err != nil {
		p.log.Warn().Err(err).Msg("Failed to store conversation token")
		return fmt.Errorf("store XChat conversation token: %w", err)
	}

	detail := evt.Detail
	if detail == nil {
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Str("conversation_id", ptr.Val(evt.ConversationId)).
			Msg("MessageEvent has no detail")
		return nil
	}

	// Process based on event type
	switch {
	case detail.MessageCreateEvent != nil:
		return p.processMessageCreateEvent(ctx, evt, detail.MessageCreateEvent)

	case detail.MessageDeleteEvent != nil:
		if err := p.emitEvent(ctx, convertXChatMessageDelete(evt, detail.MessageDeleteEvent)); err != nil {
			return err
		}
		return p.dropDeletedFailedEvents(ctx, conversationID, func(sequenceID string) bool {
			return slices.Contains(detail.MessageDeleteEvent.SequenceIds, sequenceID)
		})

	case detail.MessageTypingEvent != nil:
		convID, senderID := convertXChatTypingEvent(evt, detail.MessageTypingEvent)
		return p.emitEvent(ctx, &types.XChatTyping{
			ConversationID: convID,
			SenderID:       senderID,
			Timestamp:      time.Now(),
			ActivityType:   payload.MessageActivityType(ptr.Val(detail.MessageTypingEvent.ActivityType)),
		})

	case detail.GroupChangeEvent != nil:
		return p.processGroupChangeEvent(ctx, evt, detail.GroupChangeEvent)

	case detail.ConversationKeyChangeEvent != nil:
		return p.processConversationKeyChange(ctx, evt, detail.ConversationKeyChangeEvent)

	case detail.ConversationDeleteEvent != nil:
		if err := p.emitEvent(ctx, convertXChatConversationDelete(evt, detail.ConversationDeleteEvent)); err != nil {
			return err
		}
		return p.dropDeletedFailedEvents(ctx, ptr.Val(detail.ConversationDeleteEvent.ConversationId), func(failedSequenceID string) bool {
			return compareXChatSequenceIDs(failedSequenceID, sequenceID) <= 0
		})

	case detail.MarkConversationReadEvent != nil:
		return p.emitEvent(ctx, convertXChatMarkReadEvent(evt, detail.MarkConversationReadEvent))

	case detail.MessageFailureEvent != nil:
		return p.processMessageFailure(ctx, evt, detail.MessageFailureEvent)

	case detail.ConversationMetadataChangeEvent != nil:
		if ttlChange := XChatConversationTTLChangeFromEvent(evt); ttlChange != nil {
			return p.emitEvent(ctx, ttlChange)
		}
		change := detail.ConversationMetadataChangeEvent.ConversationMetadataChange
		ts := methods.ParseMsecTimestamp(ptr.Val(evt.CreatedAtMsec))
		switch {
		case change == nil:
		case change.MuteConversation != nil:
			return p.emitEvent(ctx, &types.XChatConversationMuteChange{
				ConversationIDs: change.MuteConversation.MutedConversationIds,
				Muted:           true,
				Timestamp:       ts,
			})
		case change.UnmuteConversation != nil:
			return p.emitEvent(ctx, &types.XChatConversationMuteChange{
				ConversationIDs: change.UnmuteConversation.UnmutedConversationIds,
				Timestamp:       ts,
			})
		case change.ArchiveConversation != nil, change.UnarchiveConversation != nil:
			if ptr.Val(evt.SenderId) != p.client.GetCurrentUserID() {
				p.log.Debug().
					Str("sequence_id", ptr.Val(evt.SequenceId)).
					Str("sender_id", ptr.Val(evt.SenderId)).
					Msg("Ignoring archive change from another user")
				return nil
			}
			var convIDs []string
			if change.ArchiveConversation != nil {
				convIDs = change.ArchiveConversation.ConversationIds
			} else {
				convIDs = change.UnarchiveConversation.ConversationIds
			}
			if len(convIDs) == 0 && ptr.Val(evt.ConversationId) != "" {
				convIDs = []string{ptr.Val(evt.ConversationId)}
			}
			return p.emitEvent(ctx, &types.XChatConversationArchiveChange{
				ConversationIDs: convIDs,
				Archived:        change.ArchiveConversation != nil,
				Timestamp:       ts,
			})
		}
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Msg("Ignoring ConversationMetadataChangeEvent")
		return nil

	case detail.RequestForEncryptedResendEvent != nil:
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Str("min_seq", ptr.Val(detail.RequestForEncryptedResendEvent.MinSequenceId)).
			Str("max_seq", ptr.Val(detail.RequestForEncryptedResendEvent.MaxSequenceId)).
			Msg("Received RequestForEncryptedResendEvent")
		return nil

	case detail.GrokSearchResponseEvent != nil:
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Msg("Ignoring GrokSearchResponseEvent")
		return nil

	case detail.MemberAccountDeleteEvent != nil:
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Str("member_id", ptr.Val(detail.MemberAccountDeleteEvent.MemberId)).
			Msg("Received MemberAccountDeleteEvent")
		return nil

	case detail.MarkConversationUnreadEvent != nil:
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Msg("Ignoring MarkConversationUnreadEvent")
		return nil

	case detail.GrokMessageEvent != nil, detail.GrokResponseEvent != nil,
		detail.PinMessageEvent != nil, detail.UnpinMessageEvent != nil, detail.PmkBundleUpdateEvent != nil:
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Str("conversation_id", ptr.Val(evt.ConversationId)).
			Str("detail_type", xchatEventDetailType(detail)).
			Msg("Ignoring unsupported MessageEventDetail")
		return nil

	default:
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Str("conversation_id", ptr.Val(evt.ConversationId)).
			Msg("Unknown MessageEventDetail type")
		return nil
	}
}

func xchatEventDetailType(detail *payload.MessageEventDetail) string {
	switch {
	case detail.GrokMessageEvent != nil:
		return "grok_message"
	case detail.GrokResponseEvent != nil:
		return "grok_response"
	case detail.PinMessageEvent != nil:
		return "pin_message"
	case detail.UnpinMessageEvent != nil:
		return "unpin_message"
	case detail.PmkBundleUpdateEvent != nil:
		return "pmk_bundle_update"
	default:
		return "unknown"
	}
}

// handleUnsupportedContentsEncryption skips a message the bridge can't read without failing
// the event, so it neither blocks the inbox checkpoint nor drops the websocket.
func (p *XChatEventProcessor) handleUnsupportedContentsEncryption(ctx context.Context, evt *payload.MessageEvent, version int16, isUserMetadata bool) error {
	conversationID := ptr.Val(evt.ConversationId)
	logEvt := p.log.Debug()
	if _, alreadyLogged := p.unsupportedEncryptionLogged.LoadOrStore(conversationID, struct{}{}); !alreadyLogged {
		logEvt = p.log.Error()
	}
	logEvt.
		Str("sequence_id", ptr.Val(evt.SequenceId)).
		Str("conversation_id", conversationID).
		Int16("contents_encryption_version", version).
		Msg("MessageCreateEvent uses an unsupported contents encryption version")
	if isUserMetadata {
		return nil
	}
	if after, ok := ctx.Value(xchatSnapshotMessageBoundaryKey{}).(xchatSnapshotMessageBoundary); ok {
		ts := methods.ParseMsecTimestamp(ptr.Val(evt.CreatedAtMsec))
		if after.timestamp.IsZero() || ts.Before(after.timestamp) ||
			ts.Equal(after.timestamp) && ptr.Val(evt.SequenceId) == after.sequenceID {
			return nil
		}
	}
	return p.emitEvent(ctx, &types.XChatUnsupportedMessage{
		SequenceID:     ptr.Val(evt.SequenceId),
		ConversationID: conversationID,
		SenderID:       ptr.Val(evt.SenderId),
		Time:           ptr.Val(evt.CreatedAtMsec),
		Version:        version,
	})
}

func isEncryptedMessageCreateEvent(mce *payload.MessageCreateEvent) bool {
	return mce != nil && ptr.Val(mce.ConversationKeyVersion) != ""
}

func (p *XChatEventProcessor) messageKeyMissing(ctx context.Context, evt *payload.MessageEvent) bool {
	if evt.Detail == nil {
		return false
	}
	mce := evt.Detail.MessageCreateEvent
	if !isEncryptedMessageCreateEvent(mce) || !crypto.SupportsContentsEncryption(mce) || len(mce.Contents) == 0 {
		return false
	}
	conversationID := ptr.Val(evt.ConversationId)
	keyVersion := ptr.Val(mce.ConversationKeyVersion)
	convKey, err := p.client.keyManager.GetConversationKey(ctx, conversationID, keyVersion)
	if !errors.Is(err, crypto.ErrKeyNotFound) && (err != nil || convKey != nil && len(convKey.Key) > 0) {
		return false
	}
	notForUs, refreshErr, err := p.refreshMissingKey(ctx, conversationID, keyVersion)
	return !notForUs && err != nil && (refreshErr == nil || errors.Is(refreshErr, response.ErrConversationDataMissing))
}

// processMessageCreateEvent handles a MessageCreateEvent, decrypting or parsing contents.
// Encrypted events declare a conversation key version. Signed plaintext XChat
// events omit it and contain directly encoded Thrift.
func (p *XChatEventProcessor) processMessageCreateEvent(ctx context.Context, evt *payload.MessageEvent, mce *payload.MessageCreateEvent) error {
	conversationID := ptr.Val(evt.ConversationId)
	contentsBytes := mce.Contents
	keyVersion := ptr.Val(mce.ConversationKeyVersion)
	isUserMetadata := isEncryptedMessageCreateEvent(mce) && mce.IsUserMetadata()

	if !crypto.SupportsContentsEncryption(mce) {
		return p.handleUnsupportedContentsEncryption(ctx, evt, ptr.Val(mce.ContentsEncryptionVersion), isUserMetadata)
	}

	if len(contentsBytes) == 0 {
		if isUserMetadata {
			return errors.New("XChat user metadata event has no contents")
		}
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Str("conversation_id", conversationID).
			Msg("MessageCreateEvent has no contents, emitting ConversationCreate")
		return p.emitConversationCreate(ctx, evt)
	}

	var contents *payload.MessageEntryContents
	var err error

	if isEncryptedMessageCreateEvent(mce) {
		// Encrypted message - decrypt using conversation key
		convKey, err := p.client.keyManager.GetConversationKey(ctx, conversationID, keyVersion)
		if err == nil && (convKey == nil || len(convKey.Key) == 0) {
			err = crypto.ErrKeyNotFound
		}
		if errors.Is(err, crypto.ErrKeyNotFound) {
			notForUs, refreshErr, fetchErr := p.refreshMissingKey(ctx, conversationID, keyVersion)
			if notForUs {
				p.log.Debug().
					Err(refreshErr).
					Str("sequence_id", ptr.Val(evt.SequenceId)).
					Str("conversation_id", conversationID).
					Str("key_version", keyVersion).
					Msg("Conversation key for message is not encrypted for our key pair, skipping message")
				return p.emitKeyNotForUsNotice(ctx, evt, isUserMetadata)
			} else if err = fetchErr; err == nil {
				convKey, err = p.client.keyManager.GetConversationKey(ctx, conversationID, keyVersion)
				if err == nil && (convKey == nil || len(convKey.Key) == 0) {
					err = crypto.ErrKeyNotFound
				}
			}
		}
		if errors.Is(err, crypto.ErrKeyNotForUs) {
			p.log.Debug().
				Str("sequence_id", ptr.Val(evt.SequenceId)).
				Str("conversation_id", conversationID).
				Str("key_version", keyVersion).
				Msg("Conversation key for message is not encrypted for our key pair, skipping message")
			return p.emitKeyNotForUsNotice(ctx, evt, isUserMetadata)
		}
		if err != nil {
			p.log.Warn().
				Err(err).
				Str("sequence_id", ptr.Val(evt.SequenceId)).
				Str("conversation_id", conversationID).
				Str("key_version", keyVersion).
				Int("contents_len", len(contentsBytes)).
				Msg("Failed to get conversation key, skipping message")
			return fmt.Errorf("get XChat conversation key %s: %w", keyVersion, err)
		}

		debugLog := p.log.With().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Str("conversation_id", conversationID).
			Str("key_version", keyVersion).
			Logger()
		var userMeta *payload.UserMetadata
		decryptWithKey := func(key []byte) error {
			contentsKey, err := crypto.MessageContentsKey(key, evt, mce)
			if err != nil {
				p.log.Warn().
					Err(err).
					Str("sequence_id", ptr.Val(evt.SequenceId)).
					Str("conversation_id", conversationID).
					Int16("contents_encryption_version", ptr.Val(mce.ContentsEncryptionVersion)).
					Msg("Failed to derive message key, skipping message")
				return fmt.Errorf("derive XChat message key: %w", err)
			}
			if isUserMetadata {
				userMeta, err = crypto.DecryptUserMetadataBytes(contentsBytes, contentsKey)
				if err != nil {
					return fmt.Errorf("decrypt XChat user metadata: %w", err)
				}
				return nil
			}
			contents, err = crypto.DecryptMessageEntryContentsBytesDebug(contentsBytes, contentsKey, &debugLog)
			if err != nil {
				return fmt.Errorf("decrypt XChat message contents: %w", err)
			}
			return nil
		}
		err = decryptWithKey(convKey.Key)
		if errors.Is(err, crypto.ErrDecryptFailed) {
			refreshErr, retryableErr := p.refreshDecryptFailedKey(ctx, conversationID, keyVersion)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			refreshedKey, lookupErr := p.client.keyManager.GetConversationKey(ctx, conversationID, keyVersion)
			if lookupErr != nil && !errors.Is(lookupErr, crypto.ErrKeyNotFound) && !errors.Is(lookupErr, crypto.ErrKeyNotForUs) {
				return fmt.Errorf("reload XChat conversation key %s after decrypt failure: %w", keyVersion, lookupErr)
			}
			if lookupErr == nil && refreshedKey != nil && len(refreshedKey.Key) > 0 && !bytes.Equal(refreshedKey.Key, convKey.Key) {
				err = decryptWithKey(refreshedKey.Key)
			}
			if errors.Is(err, crypto.ErrDecryptFailed) {
				if retryableErr != nil &&
					!errors.Is(retryableErr, response.ErrConversationDataMissing) &&
					!errors.Is(retryableErr, ErrClientNotPermitted) &&
					!errors.Is(retryableErr, ErrConversationDoesntExist) {
					return fmt.Errorf("refresh XChat conversation key %s after decrypt failure: %w", keyVersion, retryableErr)
				}
				p.log.Warn().
					Err(err).
					AnErr("refresh_error", refreshErr).
					Str("sequence_id", ptr.Val(evt.SequenceId)).
					Str("conversation_id", conversationID).
					Str("key_version", keyVersion).
					Int("contents_len", len(contentsBytes)).
					Int16("contents_encryption_version", ptr.Val(mce.ContentsEncryptionVersion)).
					Msg("Failed to decrypt XChat message contents after key refresh, skipping")
				return p.emitKeyNotForUsNotice(ctx, evt, isUserMetadata)
			}
		}
		if err != nil {
			if !isUserMetadata {
				p.log.Warn().
					Err(err).
					Str("sequence_id", ptr.Val(evt.SequenceId)).
					Str("conversation_id", conversationID).
					Int("contents_len", len(contentsBytes)).
					Int16("contents_encryption_version", ptr.Val(mce.ContentsEncryptionVersion)).
					Msg("Failed to decrypt message contents, skipping")
			}
			return err
		}
		if isUserMetadata {
			if !mce.HasPinnedConversationsSideEffect() {
				return nil
			}
			return p.emitEvent(ctx, &types.XChatPinnedConversations{
				SequenceID:      ptr.Val(evt.SequenceId),
				ConversationIDs: userMeta.PinnedConversationIds,
				Timestamp:       methods.ParseMsecTimestamp(ptr.Val(evt.CreatedAtMsec)),
			})
		}
	} else {
		// No conversation key version - parse as plaintext Thrift.
		contents, err = crypto.ParseMessageEntryContentsBytes(contentsBytes)
		if err != nil {
			p.log.Warn().
				Err(err).
				Str("sequence_id", ptr.Val(evt.SequenceId)).
				Str("conversation_id", conversationID).
				Int("contents_len", len(contentsBytes)).
				Msg("Failed to parse message contents, skipping")
			return fmt.Errorf("parse plaintext XChat message contents: %w", err)
		}
	}

	// MessageContents directly contains message data (MessageText, Attachments, etc.)
	// Check if it has actual message content
	if contents.Message != nil && (contents.Message.MessageText != nil || len(contents.Message.Attachments) > 0 || HasForwardedText(contents.Message.ForwardedMessage)) {
		if p.isBeforeSnapshotBoundary(ctx, evt) {
			return nil
		}
		msg := convertXChatMessageToTwitterMessage(evt, contents.Message, keyVersion)
		return p.emitEvent(ctx, msg)
	}

	if contents.ReactionAdd != nil {
		return p.emitEvent(ctx, convertXChatReactionAdd(evt, contents.ReactionAdd))
	}

	if contents.ReactionRemove != nil {
		return p.emitEvent(ctx, convertXChatReactionRemove(evt, contents.ReactionRemove))
	}

	if contents.MessageEdit != nil {
		return p.emitEvent(ctx, convertXChatMessageEdit(evt, contents.MessageEdit, keyVersion))
	}

	if notice := ConvertXChatNoticeEntry(evt, contents, keyVersion); notice != nil {
		if p.isBeforeSnapshotBoundary(ctx, evt) {
			return nil
		}
		return p.emitEvent(ctx, notice)
	}

	if contents.AcceptMessageRequest != nil || contents.XNumberUsed != nil {
		// Emit a ConversationCreate event so the connector can create the room, sync trust and backfill.
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Str("conversation_id", conversationID).
			Str("entry_type", xchatEntryType(contents)).
			Msg("Conversation trusted, emitting ConversationCreate")
		return p.emitConversationCreate(ctx, evt)
	}
	p.log.Debug().
		Str("sequence_id", ptr.Val(evt.SequenceId)).
		Str("conversation_id", conversationID).
		Str("entry_type", xchatEntryType(contents)).
		Msg("Ignoring MessageCreateEvent entry without bridgeable content")
	return nil
}

func (p *XChatEventProcessor) isBeforeSnapshotBoundary(ctx context.Context, evt *payload.MessageEvent) bool {
	after, ok := ctx.Value(xchatSnapshotMessageBoundaryKey{}).(xchatSnapshotMessageBoundary)
	if !ok {
		return false
	}
	ts := methods.ParseMsecTimestamp(ptr.Val(evt.CreatedAtMsec))
	// REST and XChat IDs cannot be ordered against each other on timestamp ties.
	return after.timestamp.IsZero() || ts.Before(after.timestamp) ||
		ts.Equal(after.timestamp) && ptr.Val(evt.SequenceId) == after.sequenceID
}

func xchatEntryType(contents *payload.MessageEntryContents) string {
	switch {
	case contents.Message != nil:
		return "message"
	case contents.MarkConversationRead != nil:
		return "mark_conversation_read"
	case contents.MarkConversationUnread != nil:
		return "mark_conversation_unread"
	case contents.PinConversation != nil:
		return "pin_conversation"
	case contents.UnpinConversation != nil:
		return "unpin_conversation"
	case contents.DraftMessage != nil:
		return "draft_message"
	case contents.NicknameMessage != nil:
		return "nickname_message"
	case contents.SetVerifiedStatus != nil:
		return "set_verified_status"
	case contents.ScreenCaptureDetected != nil:
		return "screen_capture_detected"
	case contents.AcceptMessageRequest != nil:
		return "accept_message_request"
	case contents.XNumberUsed != nil:
		return "x_number_used"
	default:
		return "unknown"
	}
}

func (p *XChatEventProcessor) emitConversationCreate(ctx context.Context, evt *payload.MessageEvent) error {
	return p.emitEvent(ctx, &types.ConversationCreate{
		ID:             ptr.Val(evt.SequenceId),
		Time:           ptr.Val(evt.CreatedAtMsec),
		ConversationID: ptr.Val(evt.ConversationId),
		RequestID:      ptr.Val(evt.MessageId),
		Trusted:        evt.IsTrusted,
	})
}

// processGroupChangeEvent handles group-related changes.
func (p *XChatEventProcessor) processGroupChangeEvent(ctx context.Context, evt *payload.MessageEvent, gce *payload.GroupChangeEvent) error {
	gc := gce.GroupChange
	if gc == nil {
		return nil
	}

	switch {
	case gc.GroupMemberAdd != nil:
		if err := p.emitEvent(ctx, convertXChatGroupMemberAdd(evt, gc.GroupMemberAdd)); err != nil {
			return err
		}
		if gc.GroupMemberAdd.CurrentTtlMsec == nil {
			return nil
		}
		return p.emitEvent(ctx, &types.XChatConversationTTLChange{
			ID:             ptr.Val(evt.SequenceId),
			ConversationID: ptr.Val(evt.ConversationId),
			SenderID:       ptr.Val(evt.SenderId),
			TTL:            time.Duration(*gc.GroupMemberAdd.CurrentTtlMsec) * time.Millisecond,
			Timestamp:      methods.ParseMsecTimestamp(ptr.Val(evt.CreatedAtMsec)),
		})
	case gc.GroupMemberRemove != nil:
		return p.emitEvent(ctx, convertXChatGroupMemberRemove(evt, gc.GroupMemberRemove))
	case gc.GroupTitleChange != nil:
		return p.emitEvent(ctx, convertXChatGroupTitleChange(evt, gc.GroupTitleChange))
	case gc.GroupAvatarChange != nil:
		if after, ok := ctx.Value(xchatSnapshotMessageBoundaryKey{}).(xchatSnapshotMessageBoundary); ok {
			ts := methods.ParseMsecTimestamp(ptr.Val(evt.CreatedAtMsec))
			if after.timestamp.IsZero() || !ts.After(after.timestamp) {
				return nil
			}
		}
		return p.emitEvent(ctx, convertXChatGroupAvatarChange(evt, gc.GroupAvatarChange))
	case gc.GroupCreate != nil:
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Int("member_count", len(gc.GroupCreate.MemberIds)).
			Msg("Received GroupCreate event")
		return nil
	case gc.GroupAdminAdd != nil:
		return p.emitEvent(ctx, convertXChatGroupAdminChange(evt, gc.GroupAdminAdd.AdminIds, true))
	case gc.GroupAdminRemove != nil:
		return p.emitEvent(ctx, convertXChatGroupAdminChange(evt, gc.GroupAdminRemove.AdminIds, false))
	case gc.GroupInviteEnable != nil:
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Str("invite_url", ptr.Val(gc.GroupInviteEnable.InviteUrl)).
			Msg("Received GroupInviteEnable event")
		return nil
	case gc.GroupInviteDisable != nil:
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Msg("Received GroupInviteDisable event")
		return nil
	case gc.GroupJoinRequest != nil:
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Str("requesting_user", ptr.Val(gc.GroupJoinRequest.RequestingUserId)).
			Msg("Received GroupJoinRequest event")
		return nil
	case gc.GroupJoinReject != nil:
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Strs("rejected_users", gc.GroupJoinReject.RejectedUserIds).
			Msg("Received GroupJoinReject event")
		return nil
	default:
		p.log.Debug().
			Str("sequence_id", ptr.Val(evt.SequenceId)).
			Msg("Unknown GroupChange type")
		return nil
	}
}

// processConversationKeyChange handles key rotation events.
func (p *XChatEventProcessor) processConversationKeyChange(ctx context.Context, evt *payload.MessageEvent, ckce *payload.ConversationKeyChangeEvent) error {
	conversationID := ptr.Val(evt.ConversationId)
	newKeyVersion := ptr.Val(ckce.ConversationKeyVersion)
	if newKeyVersion == "" {
		return errors.New("XChat conversation key change has no key version")
	}

	p.log.Info().
		Str("sequence_id", ptr.Val(evt.SequenceId)).
		Str("conversation_id", conversationID).
		Str("new_key_version", newKeyVersion).
		Int("participant_keys", len(ckce.ConversationParticipantKeys)).
		Msg("Processing ConversationKeyChangeEvent")

	signingKey, err := p.client.keyManager.GetOwnSigningKey(ctx)
	if err != nil {
		p.log.Err(err).
			Str("conversation_id", conversationID).
			Msg("Failed to get own signing key for key unwrap")
		return err
	}
	if signingKey == nil || signingKey.DecryptKeyB64 == "" {
		return errors.New("own XChat decryption key is missing")
	}

	ownUserID := p.client.GetCurrentUserID()
	if ownUserID == "" {
		p.log.Warn().
			Str("conversation_id", conversationID).
			Msg("Current user ID is empty while handling key change; cannot unwrap key")
		return errors.New("current user ID is empty while handling XChat key change")
	}

	convKeyBytes, ourPublicKeyVersion, ownKeyCount, err := UnwrapOwnConversationKey(ckce.ConversationParticipantKeys, ownUserID, signingKey)
	if err == nil && len(convKeyBytes) == 0 {
		p.log.Warn().
			Str("conversation_id", conversationID).
			Str("own_user_id", ownUserID).
			Msg("No encrypted key for own user in key change event")
		return nil
	}
	if errors.Is(err, crypto.ErrKeyNotForUs) {
		p.log.Warn().Err(err).
			Str("conversation_id", conversationID).
			Str("key_version", newKeyVersion).
			Str("public_key_version", ourPublicKeyVersion).
			Str("own_public_key_version", signingKey.KeyVersion).
			Int("own_participant_keys", ownKeyCount).
			Msg("Conversation key in key change event is not encrypted for our key pair")
		return p.client.keyManager.PutConversationKeyNotForUs(ctx, conversationID, newKeyVersion)
	} else if err != nil {
		p.log.Err(err).
			Str("conversation_id", conversationID).
			Str("key_version", newKeyVersion).
			Msg("Failed to unwrap conversation key")
		return err
	}

	keyCreatedAt := methods.ParseMsecTimestamp(ptr.Val(evt.CreatedAtMsec))
	if keyCreatedAt.IsZero() {
		return fmt.Errorf("missing valid XChat key timestamp for conversation %s key %s", conversationID, newKeyVersion)
	}

	// Store the new key
	if err := p.client.keyManager.PutConversationKey(ctx, &crypto.ConversationKey{
		ConversationID: conversationID,
		KeyVersion:     newKeyVersion,
		Key:            convKeyBytes,
		CreatedAt:      keyCreatedAt,
	}); err != nil {
		p.log.Err(err).
			Str("conversation_id", conversationID).
			Str("key_version", newKeyVersion).
			Msg("Failed to store new conversation key")
		return err
	}

	p.log.Info().
		Str("conversation_id", conversationID).
		Str("key_version", newKeyVersion).
		Msg("Successfully stored new conversation key")

	// Emit informational event
	return p.emitEvent(ctx, &types.XChatKeyChange{
		ID:             ptr.Val(evt.SequenceId),
		ConversationID: conversationID,
		SenderID:       ptr.Val(evt.SenderId),
		NewKeyVersion:  newKeyVersion,
		Timestamp:      time.Now(),
	})
}

// processMessageFailure handles message send failure events.
func (p *XChatEventProcessor) processMessageFailure(ctx context.Context, evt *payload.MessageEvent, failure *payload.MessageFailureEvent) error {
	failureType := payload.FailureType(ptr.Val(failure.FailureType))

	p.log.Warn().
		Str("sequence_id", ptr.Val(evt.SequenceId)).
		Str("conversation_id", ptr.Val(evt.ConversationId)).
		Int32("failure_type", ptr.Val(failure.FailureType)).
		Msg("Received MessageFailureEvent")

	return p.emitEvent(ctx, &types.XChatMessageFailure{
		ConversationID: ptr.Val(evt.ConversationId),
		MessageID:      ptr.Val(evt.MessageId),
		FailureType:    failureType,
		Timestamp:      time.Now(),
	})
}

// processInstruction handles MessageInstruction types.
func (p *XChatEventProcessor) processInstruction(ctx context.Context, inst *payload.MessageInstruction) error {
	if inst == nil {
		return nil
	}

	switch {
	case inst.PullMessagesInstruction != nil:
		p.log.Debug().
			Str("sequence_start", ptr.Val(inst.PullMessagesInstruction.SequenceStart)).
			Str("sender_id", ptr.Val(inst.PullMessagesInstruction.SenderId)).
			Bool("is_batched", ptr.Val(inst.PullMessagesInstruction.IsBatchedPull)).
			Msg("Received PullMessagesInstruction")
		return nil

	case inst.PullMessagesFinishedInstruction != nil:
		p.log.Debug().
			Bool("finished", ptr.Val(inst.PullMessagesFinishedInstruction.FinishedPull)).
			Str("sequence_continue", ptr.Val(inst.PullMessagesFinishedInstruction.SequenceContinue)).
			Msg("Received PullMessagesFinishedInstruction")
		return nil

	case inst.KeepAliveInstruction != nil:
		p.log.Trace().Msg("Received KeepAliveInstruction")
		return nil

	case inst.PinReminderInstruction != nil:
		p.log.Debug().
			Bool("should_register", ptr.Val(inst.PinReminderInstruction.ShouldRegister)).
			Bool("should_generate", ptr.Val(inst.PinReminderInstruction.ShouldGenerate)).
			Msg("Received PinReminderInstruction")
		return nil

	case inst.SwitchToHybridPullInstruction != nil:
		p.log.Debug().
			Str("user_agent", ptr.Val(inst.SwitchToHybridPullInstruction.RequestingUserAgent)).
			Msg("Received SwitchToHybridPullInstruction")
		return nil

	case inst.DisplayTemporaryPasscodeInstruction != nil:
		p.log.Debug().
			Bool("has_token", ptr.Val(inst.DisplayTemporaryPasscodeInstruction.Token) != "").
			Str("public_key_version", ptr.Val(inst.DisplayTemporaryPasscodeInstruction.LatestPublicKeyVersion)).
			Msg("Received DisplayTemporaryPasscodeInstruction")
		return nil

	case inst.DeviceEnrollmentInstruction != nil:
		p.log.Debug().
			Int32("status", ptr.Val(inst.DeviceEnrollmentInstruction.Status)).
			Msg("Ignoring DeviceEnrollmentInstruction")
		return nil

	case inst.MigrateUserMetadataInstruction != nil:
		p.log.Debug().
			Bool("should_migrate", ptr.Val(inst.MigrateUserMetadataInstruction.ShouldMigrate)).
			Msg("Ignoring MigrateUserMetadataInstruction")
		return nil

	case inst.MessageRequestInfoInstruction != nil:
		p.log.Debug().Msg("Message request info changed, polling REST updates now")
		p.client.polling.doShortCircuit()
		return nil

	case inst.XNumberPromptInstruction != nil, inst.OpenInboxInstruction != nil:
		p.log.Trace().Msg("Ignoring UI MessageInstruction")
		return nil

	default:
		p.log.Debug().Msg("Unknown MessageInstruction type")
		return nil
	}
}

// storeConversationToken stores the conversation token from a MessageEvent if present.
func (p *XChatEventProcessor) storeConversationToken(ctx context.Context, evt *payload.MessageEvent) error {
	token := ptr.Val(evt.ConversationToken)
	conversationID := ptr.Val(evt.ConversationId)

	if token == "" || conversationID == "" {
		return nil
	}

	return p.client.keyManager.PutConversationToken(ctx, conversationID, token)
}

// emitEvent dispatches a TwitterEvent to the handler.
func (p *XChatEventProcessor) emitEvent(ctx context.Context, evt types.TwitterEvent) error {
	if p.eventHandler == nil {
		p.log.Warn().Type("event_type", evt).Msg("No event handler set, dropping event")
		return errors.New("xchat event handler is not configured")
	}

	if !p.eventHandler(ctx, evt) {
		return fmt.Errorf("xchat event handler rejected %T", evt)
	}
	return nil
}

// DecodeMessageEvent decodes a base64-encoded thrift MessageEvent string.
func DecodeMessageEvent(encoded string) (*payload.MessageEvent, error) {
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("base64 decode: %w", err)
	}

	var evt payload.MessageEvent
	if err := payload.Decode(data, &evt); err != nil {
		return nil, fmt.Errorf("thrift decode: %w", err)
	}
	return &evt, nil
}

// DecodeSendMessageEventResponse decodes the base64-encoded thrift response from SendMessageMutation.
func DecodeSendMessageEventResponse(encoded string) (*payload.SendMessageEventResponse, error) {
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("base64 decode: %w", err)
	}

	var resp payload.SendMessageEventResponse
	if err := payload.Decode(data, &resp); err != nil {
		return nil, fmt.Errorf("thrift decode: %w", err)
	}
	return &resp, nil
}

// DecodeSendMessageMutationMessageEvent decodes SendMessageMutation responses.
// The endpoint has returned both direct MessageEvent payloads and wrapper payloads.
func DecodeSendMessageMutationMessageEvent(encoded string) (*payload.MessageEvent, error) {
	evt, err := DecodeMessageEvent(encoded)
	if err == nil && evt != nil && evt.Detail != nil {
		return evt, nil
	}

	resp, wrapperErr := DecodeSendMessageEventResponse(encoded)
	if wrapperErr != nil {
		if err != nil {
			return nil, err
		}
		return nil, wrapperErr
	}
	if resp == nil || resp.MessageEvent == nil || *resp.MessageEvent == "" {
		return nil, fmt.Errorf("send message response did not contain a message event")
	}
	return DecodeMessageEvent(*resp.MessageEvent)
}

type decodedInboxMessageEvent struct {
	sequenceID string
	evt        *payload.MessageEvent
}

func (p *XChatEventProcessor) decodeAndSortInboxEvents(conversationID string, encodedEvents []string) ([]decodedInboxMessageEvent, error) {
	if len(encodedEvents) == 0 {
		return nil, nil
	}

	seen := make(map[string]struct{}, len(encodedEvents))
	out := make([]decodedInboxMessageEvent, 0, len(encodedEvents))
	var decodeErrs []error

	for index, encodedEvt := range encodedEvents {
		if encodedEvt == "" {
			continue
		}

		evt, err := DecodeMessageEvent(encodedEvt)
		if err != nil {
			p.log.Warn().
				Err(err).
				Str("conversation_id", conversationID).
				Msg("Failed to decode inbox message event")
			decodeErrs = append(decodeErrs, fmt.Errorf("decode inbox message event %d: %w", index, err))
			continue
		}
		eventConversationID := ptr.Val(evt.ConversationId)
		if eventConversationID == "" && conversationID != "" {
			evt.ConversationId = ptr.Ptr(conversationID)
		} else if conversationID != "" && eventConversationID != conversationID {
			decodeErrs = append(decodeErrs, fmt.Errorf("inbox message event %d belongs to a different conversation", index))
			continue
		}

		seqID := ptr.Val(evt.SequenceId)
		seenKey := seqID
		if seenKey == "" {
			seenKey = encodedEvt
		}
		if _, ok := seen[seenKey]; ok {
			continue
		}
		seen[seenKey] = struct{}{}

		out = append(out, decodedInboxMessageEvent{sequenceID: seqID, evt: evt})
	}

	slices.SortStableFunc(out, func(a, b decodedInboxMessageEvent) int {
		switch {
		case a.sequenceID == "" && b.sequenceID != "":
			return 1
		case a.sequenceID != "" && b.sequenceID == "":
			return -1
		default:
			return compareXChatSequenceIDs(a.sequenceID, b.sequenceID)
		}
	})

	return out, errors.Join(decodeErrs...)
}

// ProcessEncodedMessageEvents handles an incremental inbox page as one checkpoint batch.
func (p *XChatEventProcessor) ProcessEncodedMessageEvents(ctx context.Context, encodedEvents []string) (err error) {
	decoded, err := p.decodeAndSortInboxEvents("", encodedEvents)
	if err != nil {
		return err
	}
	for _, item := range decoded {
		sequence := ptr.Val(item.evt.SequenceId)
		if _, valid := normalizeXChatSequenceID(sequence); !valid || sequence == "" || ptr.Val(item.evt.ConversationId) == "" {
			return errors.New("incremental inbox event has an invalid identity")
		}
	}
	p.beginCheckpointBatch()
	defer func() { p.finishCheckpointBatch(err == nil) }()
	p.sequenceStateLock.Lock()
	canIsolateFailure := p.persistFailure != nil
	p.sequenceStateLock.Unlock()
	failed := 0
	for _, item := range decoded {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if eventErr := p.ProcessMessage(ctx, &payload.Message{MessageEvent: item.evt}); eventErr != nil {
			if !canIsolateFailure || ctx.Err() != nil || errors.Is(eventErr, ErrXChatFailurePersistence) {
				return eventErr
			}
			failed++
		}
	}
	if failed > 0 {
		p.log.Warn().Int("failed_event_count", failed).Msg("XChat inbox event failures remain pending; continuing other events")
	}
	return errors.Join(ctx.Err(), p.FailedEventPersistenceError())
}

// ProcessKeyChangeEvents processes key change events from an XChatInboxItem.
// This should be called BEFORE syncing the channel, as keys are needed for decryption.
func (p *XChatEventProcessor) ProcessKeyChangeEvents(ctx context.Context, item *response.XChatInboxItem) (err error) {
	conversationID := item.ConversationDetail.ConversationID
	p.beginCheckpointBatch()
	defer func() {
		if err != nil {
			p.markConversationGapUnresolved(conversationID)
		}
		p.finishCheckpointBatch(err == nil)
	}()

	encodedEvents := make([]string, 0, len(item.LatestConversationKeyChangeEvents)+len(item.EncodedMessageEvents))
	encodedEvents = append(encodedEvents, item.LatestConversationKeyChangeEvents...)
	encodedEvents = append(encodedEvents, item.EncodedMessageEvents...)

	decodedEvents, decodeErr := p.decodeAndSortInboxEvents(conversationID, encodedEvents)
	for _, decoded := range decodedEvents {
		detail := decoded.evt.Detail
		if detail == nil || detail.ConversationKeyChangeEvent == nil {
			continue
		}
		if err := p.processMessageEventWithGapCatchup(ctx, decoded.evt, false); err != nil {
			p.log.Warn().
				Err(err).
				Str("conversation_id", conversationID).
				Msg("Failed to process key change event from inbox")
			return errors.Join(decodeErr, err)
		}
	}

	return decodeErr
}

// ProcessMessageAndReadEvents processes message and read events from an XChatInboxItem.
// This should be called AFTER syncing the channel, as portals must exist for message handling.
// A zero message boundary leaves initial imports to bridgev2's bounded backfill.
func (p *XChatEventProcessor) ProcessMessageAndReadEvents(ctx context.Context, item *response.XChatInboxItem, afterMessageTS time.Time, afterSequenceID string) (err error) {
	ctx = context.WithValue(ctx, xchatSnapshotMessageBoundaryKey{}, xchatSnapshotMessageBoundary{afterMessageTS, afterSequenceID})
	conversationID := item.ConversationDetail.ConversationID
	p.beginCheckpointBatch()
	defer func() {
		if err != nil {
			p.markConversationGapUnresolved(conversationID)
		}
		p.finishCheckpointBatch(err == nil)
	}()

	processedSeqIDs := make(map[string]struct{})

	encodedEvents := make([]string, 0, len(item.LatestMessageEvents)+len(item.EncodedMessageEvents)+1)
	encodedEvents = append(encodedEvents, item.LatestMessageEvents...)
	encodedEvents = append(encodedEvents, item.EncodedMessageEvents...)
	if item.LatestNotifiableMessageCreateEvent != "" {
		encodedEvents = append(encodedEvents, item.LatestNotifiableMessageCreateEvent)
	}

	decodedEvents, decodeErr := p.decodeAndSortInboxEvents(conversationID, encodedEvents)
	for _, decoded := range decodedEvents {
		seqID := ptr.Val(decoded.evt.SequenceId)
		if seqID != "" {
			if _, ok := processedSeqIDs[seqID]; ok {
				continue
			}
			processedSeqIDs[seqID] = struct{}{}
		}

		detail := decoded.evt.Detail
		if detail != nil && detail.ConversationKeyChangeEvent != nil {
			continue
		}

		if err := p.processMessageEventWithGapCatchup(ctx, decoded.evt, false); err != nil {
			p.log.Warn().
				Err(err).
				Str("conversation_id", conversationID).
				Msg("Failed to process message event from inbox")
			return errors.Join(decodeErr, err)
		}
	}

	// Process read events per participant
	for _, readEvt := range item.LatestReadEventsPerParticipant {
		if readEvt.LatestMarkConversationReadEvent == "" {
			continue
		}
		evt, err := DecodeMessageEvent(readEvt.LatestMarkConversationReadEvent)
		if err != nil {
			p.log.Warn().
				Err(err).
				Str("conversation_id", conversationID).
				Str("participant_id", readEvt.ParticipantID.RestID).
				Msg("Failed to decode read event from initial inbox")
			continue
		}
		if ptr.Val(evt.SenderId) == "" && readEvt.ParticipantID.RestID != "" {
			evt.SenderId = ptr.Ptr(readEvt.ParticipantID.RestID)
		}
		if ptr.Val(evt.ConversationId) == "" {
			evt.ConversationId = ptr.Ptr(conversationID)
		} else if ptr.Val(evt.ConversationId) != conversationID {
			p.log.Warn().
				Str("conversation_id", conversationID).
				Str("participant_id", readEvt.ParticipantID.RestID).
				Msg("Ignoring inbox read event for a different conversation")
			continue
		}
		if seqID := ptr.Val(evt.SequenceId); seqID != "" {
			if _, ok := processedSeqIDs[seqID]; ok {
				continue
			}
			processedSeqIDs[seqID] = struct{}{}
		}
		if err := p.processMessageEventWithGapCatchup(ctx, evt, false); err != nil {
			p.log.Warn().
				Err(err).
				Str("conversation_id", conversationID).
				Msg("Failed to process read event from initial inbox")
			return errors.Join(decodeErr, err)
		}
	}

	return decodeErr
}

type xchatSnapshotMessageBoundaryKey struct{}

type xchatSnapshotMessageBoundary struct {
	timestamp  time.Time
	sequenceID string
}
