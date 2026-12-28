package twittermeow

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exsync"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

const (
	minPollingInterval         = 60 * time.Second
	pollingIntervalJitter      = 60 * time.Second
	pollingRestrictedThreshold = 3
)

func nextPollingInterval() time.Duration {
	return minPollingInterval + rand.N(pollingIntervalJitter)
}

// PollingClient handles REST API polling for DM updates.
// Used primarily for untrusted (message request) conversations
// which don't receive real-time updates via XChat WebSocket.
type PollingClient struct {
	client                *Client
	stop                  atomic.Pointer[context.CancelFunc]
	activeConversationID  string
	includeConversationID bool
	shortCircuit          chan struct{}
	pollingStopped        *exsync.Event
}

// newPollingClient creates a new polling client.
func (c *Client) newPollingClient() *PollingClient {
	pc := &PollingClient{
		client:         c,
		shortCircuit:   make(chan struct{}, 1),
		pollingStopped: exsync.NewEvent(),
	}
	pc.pollingStopped.Set()
	return pc
}

func (pc *PollingClient) startPolling(ctx context.Context, gen uint64) {
	ctx, cancel := context.WithCancel(ctx)
	if oldCancel := pc.stop.Swap(&cancel); oldCancel != nil {
		(*oldCancel)()
	}
	pc.pollingStopped.Clear()
	go func() {
		defer func() {
			if pc.stop.Load() == &cancel {
				pc.pollingStopped.Set()
			}
		}()
		pc.doPoll(ctx, gen)
	}()
}

func (pc *PollingClient) doPoll(ctx context.Context, gen uint64) {
	tick := time.NewTimer(nextPollingInterval())
	defer tick.Stop()
	log := zerolog.Ctx(ctx)
	var failing bool
	var reportedFailure bool
	var restrictedStreak int
	backoffInterval := minPollingInterval / 2
	for {
		select {
		case <-tick.C:
		case <-pc.shortCircuit:
			if failing {
				continue
			}
		case <-ctx.Done():
			log.Debug().Err(ctx.Err()).Msg("Polling context canceled")
			return
		}
		err := pc.poll(ctx)
		if ctx.Err() != nil {
			log.Debug().Err(err).Msg("Polling context canceled during event handling")
			return
		} else if err != nil {
			log.Err(err).Msg("Failed to poll for updates")
			authError := IsAuthError(err)
			permanent := errors.Is(err, ErrCouldNotAuthenticate) || errors.Is(err, ErrNotActive)
			if authError {
				restrictedStreak++
			} else if restrictedStreak < pollingRestrictedThreshold || errors.Is(err, errEventHandlerFailed) {
				restrictedStreak = 0
			}
			restrictedActive := restrictedStreak >= pollingRestrictedThreshold
			if permanent || (authError && restrictedActive) || (!authError && (!restrictedActive || errors.Is(err, ErrOverCapacity))) {
				reportedFailure = true
				pc.client.eventHandler(&types.PollingError{Error: err, IsAuth: authError, Gen: gen}, nil)
			}
			// Code 32 is permanent, and code 141 disables legacy DM polling for X Chat-only accounts.
			// Restricted accounts keep backing off until a poll succeeds.
			if permanent {
				return
			}
			failing = true
			backoffInterval = min(backoffInterval*2, 180*time.Second)
			if errors.Is(err, ErrRatelimitExceeded) {
				backoffInterval *= 2
			}
			tick.Reset(backoffInterval)
			continue
		} else if failing {
			failing = false
			restrictedStreak = 0
			backoffInterval = minPollingInterval / 2
			if reportedFailure {
				reportedFailure = false
				pc.client.eventHandler(&types.PollingError{Gen: gen}, nil)
			}
		}
		tick.Reset(nextPollingInterval())
	}
}

var errEventHandlerFailed = errors.New("event handler failed")

func (pc *PollingClient) poll(ctx context.Context) error {
	userUpdatesQuery := (&payload.DMRequestQuery{}).Default()
	// Include low quality / untrusted conversations (message requests)
	userUpdatesQuery.FilterLowQuality = false
	if pc.includeConversationID {
		userUpdatesQuery.ActiveConversationID = pc.activeConversationID
	} else {
		userUpdatesQuery.ActiveConversationID = ""
	}
	pc.includeConversationID = !pc.includeConversationID
	userUpdatesQuery.Cursor = pc.client.session.PollingCursor

	userUpdatesResponse, err := pc.client.GetDMUserUpdates(ctx, &userUpdatesQuery)
	if err != nil {
		return err
	}

	// UserEvents can be nil if there are no updates
	if userUpdatesResponse.UserEvents == nil {
		return nil
	}

	if !pc.client.eventHandler(nil, userUpdatesResponse.UserEvents) {
		return errEventHandlerFailed
	}
	for _, entry := range userUpdatesResponse.UserEvents.Entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		parsed := entry.ParseWithErrorLog(&pc.client.Logger)
		if parsed != nil {
			if !pc.client.eventHandler(parsed, userUpdatesResponse.UserEvents) {
				return errEventHandlerFailed
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if userUpdatesResponse.UserEvents.Cursor != pc.client.session.PollingCursor {
		pc.client.session.PollingCursor = userUpdatesResponse.UserEvents.Cursor
		pc.client.onCursorChanged(ctx)
	}
	return nil
}

func (pc *PollingClient) stopPolling() {
	if cancel := pc.stop.Load(); cancel != nil {
		(*cancel)()
	}
	pc.activeConversationID = ""
}

// SetActiveConversation sets the active conversation and triggers a short-circuit poll.
func (pc *PollingClient) SetActiveConversation(conversationID string) {
	pc.activeConversationID = conversationID
	pc.pollConversation(conversationID)
}

func (pc *PollingClient) doShortCircuit() {
	select {
	case pc.shortCircuit <- struct{}{}:
	default:
	}
}

func (pc *PollingClient) pollConversation(conversationID string) {
	if pc.activeConversationID == conversationID {
		pc.includeConversationID = true
		pc.doShortCircuit()
	}
}
