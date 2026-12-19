package connector

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
)

const (
	initialBackfillRetryMaxAttempts  = 3
	initialBackfillRetryDefaultDelay = time.Minute
	initialBackfillRetryMaxDelay     = 15 * time.Minute
	initialBackfillRetrySlack        = 2 * time.Second
)

type initialBackfillRetryState struct {
	attempts int
	pending  bool
}

func (tc *TwitterClient) queueInitialBackfillRetry(ctx context.Context, portalKey networkid.PortalKey, err error) {
	retryAt := time.Now().Add(initialBackfillRetryDefaultDelay)
	var rle twittermeow.RateLimitError
	if errors.As(err, &rle) && rle.Reset.After(time.Now()) {
		retryAt = rle.Reset
	}
	if maxRetryAt := time.Now().Add(initialBackfillRetryMaxDelay); retryAt.After(maxRetryAt) {
		retryAt = maxRetryAt
	}
	retryAt = retryAt.Add(initialBackfillRetrySlack)

	tc.initialBackfillRetryLock.Lock()
	defer tc.initialBackfillRetryLock.Unlock()
	if tc.initialBackfillRetries == nil {
		tc.initialBackfillRetries = make(map[networkid.PortalKey]*initialBackfillRetryState)
	}
	state, ok := tc.initialBackfillRetries[portalKey]
	if !ok {
		state = &initialBackfillRetryState{}
		tc.initialBackfillRetries[portalKey] = state
	}
	if state.attempts >= initialBackfillRetryMaxAttempts {
		delete(tc.initialBackfillRetries, portalKey)
		zerolog.Ctx(ctx).Warn().
			Int("attempts", state.attempts).
			Msg("Giving up on retrying rate limited initial forward backfill")
		return
	}
	state.pending = true
	if retryAt.After(tc.initialBackfillRetryAt) {
		tc.initialBackfillRetryAt = retryAt
	}
	if !tc.initialBackfillRetryRunning {
		tc.initialBackfillRetryRunning = true
		go tc.runInitialBackfillRetries(tc.getConnectCtx())
	}
}

func (tc *TwitterClient) takeInitialBackfillRetries(ctx context.Context) (time.Time, []networkid.PortalKey) {
	tc.initialBackfillRetryLock.Lock()
	defer tc.initialBackfillRetryLock.Unlock()
	if ctx.Err() != nil {
		tc.initialBackfillRetryRunning = false
		return time.Time{}, nil
	} else if time.Now().Before(tc.initialBackfillRetryAt) {
		return tc.initialBackfillRetryAt, nil
	}
	var keys []networkid.PortalKey
	for key, state := range tc.initialBackfillRetries {
		if state.pending {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		tc.initialBackfillRetryRunning = false
	}
	return time.Time{}, keys
}

func (tc *TwitterClient) initialBackfillRetryBlocked() bool {
	tc.initialBackfillRetryLock.Lock()
	defer tc.initialBackfillRetryLock.Unlock()
	return time.Now().Before(tc.initialBackfillRetryAt)
}

func (tc *TwitterClient) runInitialBackfillRetries(ctx context.Context) {
	log := tc.userLogin.Log.With().Str("action", "retry initial forward backfill").Logger()
	for {
		retryAt, keys := tc.takeInitialBackfillRetries(ctx)
		if !retryAt.IsZero() {
			select {
			case <-ctx.Done():
			case <-time.After(time.Until(retryAt)):
			}
			continue
		} else if len(keys) == 0 {
			return
		}
		log.Info().Int("portal_count", len(keys)).Msg("Retrying rate limited initial forward backfills")
		retried := 0
		for _, key := range keys {
			if ctx.Err() != nil || tc.initialBackfillRetryBlocked() {
				break
			}
			tc.retryInitialBackfill(key)
			retried++
		}
		log.Debug().Int("retried", retried).Int("portal_count", len(keys)).Msg("Finished initial forward backfill retry round")
	}
}

func (tc *TwitterClient) retryInitialBackfill(key networkid.PortalKey) {
	tc.initialBackfillRetryLock.Lock()
	state, ok := tc.initialBackfillRetries[key]
	if !ok || !state.pending {
		tc.initialBackfillRetryLock.Unlock()
		return
	}
	state.pending = false
	state.attempts++
	tc.initialBackfillRetryLock.Unlock()

	tc.userLogin.QueueRemoteEvent(&simplevent.ChatResync{
		EventMeta: simplevent.EventMeta{
			Type:      bridgev2.RemoteEventChatResync,
			PortalKey: key,
			Timestamp: time.Now(),
		},
		CheckNeedsBackfillFunc: func(_ context.Context, latestMessage *database.Message) (bool, error) {
			return latestMessage == nil, nil
		},
	})
}

func (tc *TwitterClient) clearInitialBackfillRetry(key networkid.PortalKey) {
	tc.initialBackfillRetryLock.Lock()
	delete(tc.initialBackfillRetries, key)
	tc.initialBackfillRetryLock.Unlock()
}
