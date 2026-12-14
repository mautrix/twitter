package twittermeow

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exsync"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/endpoints"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

type StreamClient struct {
	client *Client

	lock              sync.Mutex
	stop              *context.CancelFunc
	oldConversationID string
	conversationID    string
	sessionID         string
	heartbeatInterval time.Duration
	shortCircuit      chan struct{}
	streamStopped     *exsync.Event
}

func (c *Client) newStreamClient() *StreamClient {
	sc := &StreamClient{
		client:            c,
		heartbeatInterval: 25 * time.Second,
		streamStopped:     exsync.NewEvent(),
	}
	sc.streamStopped.Set()
	return sc
}

func (sc *StreamClient) startOrUpdateEventStream(conversationID string) {
	if conversationID == "" {
		sc.stopStream()
		return
	}
	sc.lock.Lock()
	defer sc.lock.Unlock()
	if sc.stop == nil || sc.conversationID == "" {
		if sc.stop != nil {
			(*sc.stop)()
		}
		sc.conversationID = conversationID
		sc.startLocked(0)
	} else {
		sc.oldConversationID = sc.conversationID
		sc.conversationID = conversationID
		select {
		case <-sc.shortCircuit:
		default:
		}
		sc.shortCircuit <- struct{}{}
	}
}

func (sc *StreamClient) startLocked(retryDelay time.Duration) {
	ctx := sc.client.Logger.With().Str("action", "event stream").Logger().WithContext(context.TODO())
	ctx, cancel := context.WithCancel(ctx)
	sc.stop = &cancel
	sc.shortCircuit = make(chan struct{}, 1)
	sc.oldConversationID = ""
	sc.sessionID = ""
	sc.streamStopped.Clear()
	go sc.start(ctx, &cancel, sc.shortCircuit, retryDelay)
}

func (sc *StreamClient) start(ctx context.Context, cancelPtr *context.CancelFunc, shortCircuit <-chan struct{}, retryDelay time.Duration) {
	cancel := *cancelPtr
	startedAt := time.Now()
	defer func() {
		cancel()
		sc.lock.Lock()
		defer sc.lock.Unlock()
		if sc.stop != cancelPtr {
			return
		} else if sc.conversationID != "" {
			if time.Since(startedAt) > 5*time.Minute {
				retryDelay = 0
			}
			retryDelay = min(max(retryDelay*2, 2*time.Second), 5*time.Minute)
			zerolog.Ctx(ctx).Debug().Stringer("retry_in", retryDelay).Msg("Event stream ended while chat is open, restarting")
			sc.startLocked(retryDelay)
			return
		}
		sc.stop = nil
		sc.sessionID = ""
		sc.streamStopped.Set()
	}()
	if retryDelay > 0 {
		select {
		case <-time.After(retryDelay):
			startedAt = time.Now()
		case <-ctx.Done():
			return
		}
	}
	eventsURL, err := url.Parse(endpoints.PIPELINE_EVENTS_URL)
	if err != nil {
		zerolog.Ctx(ctx).Err(err)
		return
	}

	sc.lock.Lock()
	q := url.Values{
		"topic": []string{getSubscriptionTopic(sc.conversationID)},
	}
	sc.lock.Unlock()
	eventsURL.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, eventsURL.String(), nil)
	if err != nil {
		zerolog.Ctx(ctx).Err(err)
		return
	}

	extraHeaders := map[string]string{
		"accept":        "text/event-stream",
		"cache-control": "no-cache",
	}
	headerOpts := HeaderOpts{
		WithCookies: true,
		Extra:       extraHeaders,
	}
	req.Header = sc.client.buildHeaders(headerOpts)

	streamHTTP := *sc.client.HTTP
	streamHTTP.Timeout = 0
	resp, err := streamHTTP.Do(req)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("failed to connect to event stream")
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		zerolog.Ctx(ctx).Debug().Int("code", resp.StatusCode).Str("status", resp.Status).Msg("failed to connect to event stream")
		return
	}
	heartbeatStarted := false
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if len(line) == 0 || line == ":" {
			continue
		}
		index := strings.Index(line, ":")
		if index < 0 {
			continue // Skip malformed lines without ':'
		}
		field := line[:index]
		value := line[index+1:]
		if field != "data" {
			zerolog.Ctx(ctx).Warn().Str("field", field).Str("value", value).Msg("unhandled stream event")
			continue
		}
		var evt response.StreamEvent
		err := json.Unmarshal([]byte(value), &evt)
		if err != nil {
			zerolog.Ctx(ctx).Err(err).Str("value", value).Msg("error decoding stream event")
			continue
		}
		zerolog.Ctx(ctx).Trace().Any("evt", evt).Msg("stream event")

		config := evt.Payload.Config
		if config != nil {
			sc.lock.Lock()
			if config.HeartbeatMillis > 0 {
				sc.heartbeatInterval = time.Duration(config.HeartbeatMillis) * time.Millisecond
			}
			if config.SessionID != "" && sc.stop == cancelPtr {
				sc.sessionID = config.SessionID
			}
			sc.lock.Unlock()
			if config.SessionID != "" && !heartbeatStarted {
				heartbeatStarted = true
				go sc.startHeartbeat(ctx, cancel, shortCircuit)
			}
		} else {
			sc.client.streamEventHandler(evt)
		}
	}
}

func getSubscriptionTopic(conversationID string) string {
	return "/dm_update/" + conversationID + ",/dm_typing/" + conversationID
}

func (sc *StreamClient) startHeartbeat(ctx context.Context, stopStream context.CancelFunc, shortCircuit <-chan struct{}) {
	sc.lock.Lock()
	tick := time.NewTicker(sc.heartbeatInterval)
	sc.lock.Unlock()
	defer tick.Stop()

	for {
		if err := sc.heartbeat(ctx); errors.Is(err, ErrStreamSessionNotFound) {
			zerolog.Ctx(ctx).Debug().Msg("Event stream session expired, stopping stream")
			stopStream()
			return
		}
		select {
		case <-tick.C:
		case <-shortCircuit:
			sc.lock.Lock()
			tick.Reset(sc.heartbeatInterval)
			sc.lock.Unlock()
		case <-ctx.Done():
			return
		}
	}
}

func (sc *StreamClient) heartbeat(ctx context.Context) error {
	sc.lock.Lock()
	if err := ctx.Err(); err != nil {
		sc.lock.Unlock()
		return err
	}
	payload := &payload.UpdateSubscriptionsPayload{
		SubTopics:   getSubscriptionTopic(sc.conversationID),
		UnsubTopics: getSubscriptionTopic(sc.oldConversationID),
	}
	if sc.oldConversationID != "" {
		sc.oldConversationID = ""
	}
	sessionID := sc.sessionID
	sc.lock.Unlock()
	encodedPayload, err := payload.Encode()
	if err != nil {
		zerolog.Ctx(ctx).Err(err)
		return err
	}

	_, _, err = sc.client.makeAPIRequest(ctx, apiRequestOpts{
		URL:         endpoints.PIPELINE_UPDATE_URL,
		Method:      http.MethodPost,
		Idempotent:  true,
		ContentType: types.ContentTypeForm,
		Body:        encodedPayload,
		Headers: map[string]string{
			"livepipeline-session": sessionID,
		},
	})
	if err != nil {
		zerolog.Ctx(ctx).Err(err)
	}
	return err
}

func (sc *StreamClient) stopStream() {
	sc.lock.Lock()
	defer sc.lock.Unlock()
	if sc.stop != nil {
		(*sc.stop)()
	}
	sc.conversationID = ""
	sc.sessionID = ""
}
