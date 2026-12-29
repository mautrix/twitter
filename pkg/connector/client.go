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
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exmaps"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/cookies"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

type TwitterClient struct {
	connector *TwitterConnector
	client    *twittermeow.Client

	userLogin *bridgev2.UserLogin

	userCache          map[string]*types.User
	userCacheFetchedAt map[string]time.Time
	userCacheLock      sync.RWMutex

	participantCache map[string][]types.Participant

	matrixParser *format.HTMLParser

	ensurePortalLocks sync.Map

	pollingChatResyncLast  sync.Map
	pollingCursorResetGen  atomic.Uint64
	dmBlockResyncLast      sync.Map
	groupProfileResyncLast sync.Map
	dmKeyCreateFailed      sync.Map

	ghostRefreshLock  sync.Mutex
	ghostRefreshQueue exmaps.Set[string]
	ghostRefreshWake  chan struct{}

	userLocalLock     sync.Mutex
	pendingMuteEchoes map[networkid.PortalID][]bool

	saveLock    sync.Mutex
	loggedOut   bool
	cookiesMeta *UserLoginMetadata

	connectLock    sync.Mutex
	connectCtx     context.Context
	connectCancel  context.CancelFunc
	connectRunLock sync.Mutex

	xchatInboxSyncLock      sync.Mutex
	xchatGapCatchupStates   sync.Map
	xchatUncheckedInboxGaps sync.Map
	xchatFailuresLoaded     bool

	runtimeMu      sync.Mutex
	runtimeGen     uint64
	runtimeStarted bool
	pollingLink    runtimeLink
	xchatLink      runtimeLink
}

var _ bridgev2.NetworkAPI = (*TwitterClient)(nil)

func NewTwitterClient(login *bridgev2.UserLogin, connector *TwitterConnector, client *twittermeow.Client) *TwitterClient {
	tc := &TwitterClient{
		connector:          connector,
		client:             client,
		userLogin:          login,
		cookiesMeta:        login.Metadata.(*UserLoginMetadata),
		userCache:          make(map[string]*types.User),
		userCacheFetchedAt: make(map[string]time.Time),
		participantCache:   make(map[string][]types.Participant),
		ghostRefreshQueue:  exmaps.Set[string]{},
		ghostRefreshWake:   make(chan struct{}, 1),
	}
	client.SetXChatEventHandler(tc.HandleXChatEvent)
	client.SetEventHandler(tc.HandlePollingEvent, tc.HandleStreamEvent, tc.HandleCursorChange)
	client.SetConversationDataCallback(tc.HandleConversationDataRefresh)
	client.SetXChatGapHandler(tc.catchupXChatConversationGap)
	client.SetXChatStateHandler(tc.noteXChatRuntime)
	client.SetCookiesUpdatedCallback(tc.saveCookies)
	// Ensure current user ID is available even if cookies omit twid
	client.SetCurrentUserID(ParseUserLoginID(login.ID))
	tc.matrixParser = &format.HTMLParser{
		TabsToSpaces:   4,
		Newline:        "\n",
		HorizontalLine: "\n---\n",
		PillConverter: func(displayname, mxid, eventID string, ctx format.Context) string {
			userID, ok := tc.connector.br.Matrix.ParseGhostMXID(id.UserID(mxid))
			if !ok {
				return displayname
			}
			ghost, err := tc.connector.br.GetGhostByID(context.TODO(), userID)
			if err != nil || len(ghost.Identifiers) < 1 {
				return displayname
			}
			id := ghost.Identifiers[0]
			return "@" + strings.TrimPrefix(id, "twitter:")
		},
	}
	return tc
}

func (tc *TwitterConnector) LoadUserLogin(ctx context.Context, login *bridgev2.UserLogin) error {
	meta := login.Metadata.(*UserLoginMetadata)
	c := cookies.NewCookiesFromString(meta.Cookies)
	log := login.Log.With().Str("component", "twitter_client").Logger()
	client := twittermeow.NewClient(c, newUserLoginKeyStore(login, tc), log)
	if meta.BrowserHeaders != nil {
		client.SetBrowserHeaders(*meta.BrowserHeaders)
	}
	client.SetCurrentUserID(ParseUserLoginID(login.ID))
	if err := tc.initProxy(client); err != nil {
		log.Err(err).Msg("Failed to set proxy")
	}
	login.Client = NewTwitterClient(login, tc, client)
	return nil
}

const (
	sessionMaxTimeSinceSave = 24 * time.Hour
	sessionMaxTimeSinceInit = 48 * time.Hour
)

func (tc *TwitterClient) Connect(ctx context.Context) {
	// Bridge startup waits for every NetworkAPI.Connect call, while inbox import may take minutes.
	tc.startConnect(ctx, tc.connect)
}

func (tc *TwitterClient) startConnect(ctx context.Context, connect func(context.Context)) {
	connectCtx, cancel := context.WithCancel(ctx)
	tc.connectLock.Lock()
	previousCancel := tc.connectCancel
	tc.connectCtx = connectCtx
	tc.connectCancel = cancel
	tc.connectLock.Unlock()
	if previousCancel != nil {
		previousCancel()
	}
	go func() {
		tc.connectRunLock.Lock()
		defer tc.connectRunLock.Unlock()
		if connectCtx.Err() == nil {
			connect(connectCtx)
		}
	}()
}

func (tc *TwitterClient) getConnectCtx() context.Context {
	tc.connectLock.Lock()
	ctx := tc.connectCtx
	tc.connectLock.Unlock()
	if ctx != nil {
		return ctx
	}
	if tc.connector != nil && tc.connector.br != nil && tc.connector.br.BackgroundCtx != nil {
		return tc.connector.br.BackgroundCtx
	}
	return context.Background()
}

func (tc *TwitterClient) cancelConnect() {
	tc.connectLock.Lock()
	cancel := tc.connectCancel
	tc.connectCancel = nil
	tc.connectLock.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (tc *TwitterClient) connect(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	// A replacement Connect call cancels the previous socket context. Wait for
	// any in-flight socket handoff to release shared inbox checkpoint state.
	tc.xchatInboxSyncLock.Lock()
	if ctx.Err() != nil {
		tc.xchatInboxSyncLock.Unlock()
		return
	}
	tc.xchatInboxSyncLock.Unlock()
	runtimeGen := tc.resetRuntimeSession()
	log := zerolog.Ctx(ctx)

	if tc.client == nil {
		tc.userLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      "twitter-not-logged-in",
		})
		return
	}
	tc.client.SetXChatRuntimeGen(runtimeGen)

	tc.userLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateConnecting})
	for retryDelay := 5 * time.Second; ; retryDelay = min(retryDelay*2, 5*time.Minute) {
		err := tc.connector.applyProxy(ctx, tc.client, "connect")
		if err == nil {
			break
		}
		log.Err(err).Dur("retry_in", retryDelay).Msg("Failed to set proxy, retrying")
		tc.userLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateTransientDisconnect, Error: "twitter-proxy-error"})
		if !waitForXChatInboxRetry(ctx, retryDelay) {
			return
		}
	}
	if err := tc.restoreXChatFailedEvents(); err != nil {
		log.Err(err).Msg("Failed to load pending XChat event failures")
		tc.userLogin.BridgeState.Send(status.BridgeState{StateEvent: status.StateUnknownError, Error: "twitter-failed-events-load-failed"})
		return
	}
	meta := tc.userLogin.Metadata.(*UserLoginMetadata)

	// If pending encrypted sync after migration, force full resync. Once a
	// resumable inbox cursor exists, keep it so reconnects can continue where
	// the previous import stopped.
	if meta.PendingEncryptedSync && meta.XChatInboxCursor == nil {
		log.Info().Msg("Post-migration: forcing full resync for encrypted rooms")
		tc.saveLock.Lock()
		meta.Session = nil          // Clear cached session
		meta.MaxUserSequenceID = "" // Reset sequence to fetch all messages
		tc.saveLock.Unlock()
	}
	fullInboxSyncInProgress := meta.PendingEncryptedSync || meta.MaxUserSequenceID == "" || meta.XChatInboxCursor != nil

	// Check for cached session
	useCachedSession := tc.connector.Config.CacheSession &&
		meta.Session != nil &&
		meta.Session.LastSaved.Add(sessionMaxTimeSinceSave).After(time.Now()) &&
		meta.Session.InitializedAt.Add(48*time.Hour).After(time.Now()) &&
		meta.Session.CacheVersion == twittermeow.CurrentCacheVersion

	if useCachedSession {
		log.Debug().
			Time("session_ts", meta.Session.LastSaved).
			Time("session_init_ts", meta.Session.InitializedAt).
			Msg("Connecting with cached session")
		tc.client.SetSession(meta.Session)
	} else {
		// Load messages page to initialize session (populates cookies, tokens, etc.).
		retryDelay := time.Second
		restricted := false
		for {
			_, err := tc.client.LoadMessagesPage(ctx)
			if err == nil {
				tc.saveCookies(ctx)
				if meta.Session != nil && meta.Session.PollingCursor != "" {
					tc.client.GetSession().PollingCursor = meta.Session.PollingCursor
				}
				if restricted {
					tc.clearRestrictedState(runtimeGen)
				}
				break
			}
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, twittermeow.ErrCloudflareChallenge) && meta.Session != nil && meta.Session.CacheVersion == twittermeow.CurrentCacheVersion {
				log.Warn().Err(err).
					Time("session_ts", meta.Session.LastSaved).
					Time("session_init_ts", meta.Session.InitializedAt).
					Msg("Messages page returned a Cloudflare challenge, connecting with expired cached session")
				tc.client.SetSession(meta.Session)
				if restricted {
					tc.clearRestrictedState(runtimeGen)
				}
				break
			}
			if errors.Is(err, twittermeow.ErrCouldNotAuthenticate) {
				log.Err(err).Msg("Failed to load messages page")
				tc.noteXChatRuntime(runtimeGen, twittermeow.XChatSocketBadCredentials, err)
				return
			}
			if twittermeow.IsAuthError(err) {
				restricted = true
				log.Err(err).
					Dur("retry_in", retryDelay).
					Msg("Account restricted while loading messages page, retrying")
				tc.noteXChatRuntime(runtimeGen, twittermeow.XChatSocketBadCredentials, err)
			} else {
				retryLog := log.Error().Err(err).
					Dur("retry_in", retryDelay).
					Bool("cloudflare_challenge", errors.Is(err, twittermeow.ErrCloudflareChallenge)).
					Strs("cookie_names", tc.client.GetCookieNames()).
					Bool("has_cached_session", meta.Session != nil)
				if meta.Session != nil {
					retryLog.
						Time("session_ts", meta.Session.LastSaved).
						Time("session_init_ts", meta.Session.InitializedAt).
						Int("session_cache_version", meta.Session.CacheVersion)
				}
				retryLog.Msg("Failed to load messages page, retrying")
				tc.userLogin.BridgeState.Send(status.BridgeState{
					StateEvent: status.StateTransientDisconnect,
					Error:      "twitter-load-error",
					Info: map[string]any{
						"go_error": err.Error(),
					},
				})
			}
			if !waitForXChatInboxRetry(ctx, retryDelay) {
				return
			}
			retryDelay = min(retryDelay*2, time.Minute)
		}
	}

	// Migration detection: user has valid cookies but is missing encryption keys.
	// This happens when upgrading from the main branch (non-encrypted) to xchat/juicebox branch.
	if meta.Cookies != "" && meta.SecretKey == "" && meta.SigningKey == "" {
		log.Info().
			Str("user_id", ParseUserLoginID(tc.userLogin.ID)).
			Msg("Migration detected: user has cookies but missing encryption keys, triggering passcode-only reauth")
		tc.userLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateBadCredentials,
			Error:      "twitter-migration-reauth",
			Message:    "Please re-authenticate to enable X Chat. You only need to enter your passcode.",
		})
		return
	}

	// Full XChat inbox sync (migration / fresh login) can take a while. Mark as connected once we
	// know credentials are valid, and let the initial sync finish in the background.
	if fullInboxSyncInProgress {
		tc.publishSyncInProgress(runtimeGen)
	}

	if err := tc.reconcileExistingGroupPortalAliases(ctx); err != nil {
		log.Warn().Err(err).Msg("Failed to reconcile existing REST/XChat group portal aliases")
	}

	// Set up XChat processor and sequence ID tracking
	processor := tc.client.GetXChatProcessor()
	var maxSeqID string
	var maxSeqIDLock sync.Mutex

	setMaxSeqID := func(seqID string) {
		if seqID == "" {
			return
		}
		maxSeqIDLock.Lock()
		defer maxSeqIDLock.Unlock()
		if compareIntStrings(seqID, maxSeqID) > 0 {
			maxSeqID = seqID
		}
	}

	getMaxSeqID := func() string {
		maxSeqIDLock.Lock()
		defer maxSeqIDLock.Unlock()
		return maxSeqID
	}

	processor.ResetSequenceState()
	// Inbox pages contain multiple conversations and aren't globally ordered by
	// sequence ID. Keep live callback publication disabled until the page-level
	// checkpoint logic confirms that no conversation on the import is blocked.
	processor.SetSequenceIDCallback(nil)

	// Fetch and checkpoint the XChat inbox one page at a time. Transient
	// failures retry from the last persisted cursor instead of starting the
	// websocket with a known hole in the initial import.
	fetchLog := log.With().Str("component", "xchat_fetch").Logger()
	var totalItems atomic.Int32
	missingUserIDs := make(map[string]struct{})
	// A non-empty checkpoint means this is an incremental import. In that mode,
	// an inbox item with has_more must be repaired before its latest events can
	// safely advance the global sequence. Fresh full imports use backfill tasks
	// for older history instead of eagerly walking every conversation here.
	repairTruncatedItems := meta.MaxUserSequenceID != ""
	var catchupResult xchatInboxCatchupResult
	var resumeCursor, requestedCursor *payload.XChatCursor
	retryDelay := time.Second
	inboxRestricted := false
	for {
		var err error
		cursor := xchatInboxCursorFromMetadata(meta.XChatInboxCursor)
		if resumeCursor != nil {
			cursor = resumeCursor
		}
		requestedCursor = nil
		catchupResult, err = runXChatInboxCatchup(ctx, xchatInboxCatchupState{
			MaxSequenceID:      meta.MaxUserSequenceID,
			MessagePullVersion: meta.MessagePullVersion,
			Cursor:             cursor,
		}, xchatInboxCatchupOps{
			FetchInitial: func(ctx context.Context, variables *payload.GetInitialXChatPageQueryVariables) (response.XChatInboxPage, error) {
				fetchLog.Info().
					Str("max_sequence_id", variables.MaxLocalSequenceId).
					Msg("Fetching initial XChat inbox page")
				resp, err := tc.client.GetInitialXChatPage(ctx, variables)
				if err != nil {
					return response.XChatInboxPage{}, err
				}
				return resp.Data.GetInboxPage, nil
			},
			FetchNext: func(ctx context.Context, variables *payload.GetInboxPageRequestQueryVariables) (response.XChatInboxPage, error) {
				fetchLog.Info().
					Str("cursor_id", variables.ContinueCursor.CursorId).
					Str("graph_snapshot_id", variables.ContinueCursor.GraphSnapshotId).
					Msg("Fetching XChat inbox page")
				requestedCursor = variables.ContinueCursor
				resp, err := tc.client.GetInboxPageRequest(ctx, variables)
				if err != nil {
					return response.XChatInboxPage{}, err
				}
				return resp.Data.GetInboxPage, nil
			},
			ProcessPage: func(ctx context.Context, page response.XChatInboxPage) (xchatInboxPageProcessResult, error) {
				pageMissing, err := tc.processXChatInboxPage(ctx, page, &totalItems, repairTruncatedItems, nil)
				for _, userID := range pageMissing {
					missingUserIDs[userID] = struct{}{}
				}
				return xchatInboxPageProcessResult{
					MaxSequenceID:     processor.MaxHandledSequenceID(),
					CheckpointBlocked: processor.SequenceCheckpointBlocked(),
				}, err
			},
			Checkpoint: tc.saveXChatInboxCheckpoint,
		})
		if err == nil {
			if inboxRestricted {
				tc.clearRestrictedState(runtimeGen)
			}
			break
		}
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, twittermeow.ErrCouldNotAuthenticate) {
			fetchLog.Err(err).Msg("XChat inbox sync authentication failed")
			tc.noteXChatRuntime(runtimeGen, twittermeow.XChatSocketBadCredentials, err)
			return
		}
		if twittermeow.IsAuthError(err) {
			inboxRestricted = true
			fetchLog.Err(err).
				Dur("retry_in", retryDelay).
				Msg("XChat inbox sync restricted, retrying from saved checkpoint")
			tc.noteXChatRuntime(runtimeGen, twittermeow.XChatSocketBadCredentials, err)
			if !waitForXChatInboxRetry(ctx, retryDelay) {
				return
			}
			retryDelay = min(retryDelay*2, 180*time.Second)
			continue
		}
		if errors.Is(err, errXChatInboxCursorStalled) && meta.XChatInboxCursor != nil {
			fetchLog.Warn().Msg("Discarding stalled XChat inbox cursor, next retry starts a new inbox snapshot")
			tc.saveLock.Lock()
			meta.XChatInboxCursor = nil
			saveErr := tc.unlockedSaveUserLoginState(ctx)
			tc.saveLock.Unlock()
			if saveErr != nil {
				fetchLog.Err(saveErr).Msg("Failed to save user login after discarding stalled XChat inbox cursor")
			}
		}
		resumeCursor = nil
		stateEvent, stateError := status.StateUnknownError, status.BridgeStateErrorCode("twitter-xchat-sync-error")
		if errors.Is(err, twittermeow.ErrRatelimitExceeded) {
			resumeCursor = requestedCursor
			stateEvent, stateError = status.StateTransientDisconnect, "twitter-xchat-rate-limited"
			retryDelay = max(retryDelay, xchatInboxRateLimitRetryDelay)
		}
		fetchLog.Err(err).
			Dur("retry_in", retryDelay).
			Msg("XChat inbox sync failed, retrying from saved checkpoint")
		tc.userLogin.BridgeState.Send(status.BridgeState{
			StateEvent: stateEvent,
			Error:      stateError,
			Info: map[string]any{
				"go_error": err.Error(),
			},
		})
		if !waitForXChatInboxRetry(ctx, retryDelay) {
			return
		}
		retryDelay = min(retryDelay*2, time.Minute)
	}

	setMaxSeqID(catchupResult.MaxSequenceID)
	processor.SetSequenceIDCallback(setMaxSeqID)
	msgPullVersion := cloneXChatInt(catchupResult.MessagePullVersion)
	if catchupResult.CheckpointBlocked {
		failed, failedConversations, unresolvedGaps, oldestFailed := processor.CheckpointBlockers()
		fetchLog.Warn().
			Int("pending_failed_events", failed).
			Int("pending_failed_conversations", failedConversations).
			Int("unresolved_conversation_gaps", unresolvedGaps).
			Str("oldest_pending_failed_sequence_id", oldestFailed).
			Str("max_sequence_id", catchupResult.MaxSequenceID).
			Msg("XChat inbox import finished with an unresolved conversation gap; checkpoint remains pending")
	}

	// Batch fetch any users that only had RestID without inline data
	if len(missingUserIDs) > 0 {
		missingUserIDList := make([]string, 0, len(missingUserIDs))
		for userID := range missingUserIDs {
			missingUserIDList = append(missingUserIDList, userID)
		}
		log.Info().
			Int("count", len(missingUserIDs)).
			Msg("Fetching missing user info")
		if err := tc.ensureUsersInCacheByID(ctx, missingUserIDList); err != nil {
			log.Warn().Err(err).Msg("Failed to fetch some missing users")
		}
	}
	if ctx.Err() != nil {
		return
	}

	getMessagePullVersion := func() *int {
		if msgPullVersion == nil {
			return nil
		}
		value := *msgPullVersion
		return &value
	}
	setMessagePullVersion := func(value *int) {
		if value == nil {
			return
		}
		copy := *value
		msgPullVersion = &copy
	}
	var handoffResume *xchatHandoffResume
	tc.client.SetXChatConnectHandler(func(connectCtx context.Context, drain twittermeow.XChatLiveDrain) error {
		var err error
		handoffResume, err = tc.syncXChatInboxAfterConnect(
			connectCtx,
			getMaxSeqID,
			setMaxSeqID,
			getMessagePullVersion,
			setMessagePullVersion,
			handoffResume,
			drain,
		)
		return err
	})

	// Start XChat websocket for real-time events after initial sync
	if err := tc.client.StartXChatWebsocket(ctx); err != nil {
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, twittermeow.ErrCouldNotAuthenticate) {
			log.Err(err).Msg("XChat websocket authentication failed")
			tc.noteXChatRuntime(runtimeGen, twittermeow.XChatSocketBadCredentials, err)
			return
		}
		log.Err(err).Msg("Failed to start XChat websocket")
		tc.userLogin.BridgeState.Send(status.BridgeState{
			StateEvent: status.StateUnknownError,
			Error:      "twitter-xchat-connect-error",
			Info: map[string]any{
				"go_error": err.Error(),
			},
		})
		return
	}
	log.Info().
		Int("conversations", int(totalItems.Load())).
		Int("items", catchupResult.Items).
		Msg("Finished fetching XChat inbox")

	go tc.ghostRefreshLoop(ctx)

	go func(gen uint64) {
		retryDelay := time.Minute
		pollingStarted := false
		for {
			inbox, syncedDMs, err := tc.syncInitialRESTInbox(ctx)
			if err == nil || twittermeow.IsAuthError(err) {
				if !pollingStarted && ctx.Err() == nil {
					tc.client.StartPolling(ctx, gen)
				}
				tc.syncOlderTrustedRESTChannels(ctx, inbox, syncedDMs)
				return
			}
			session := tc.client.GetSession()
			hasPollingCursor := session != nil && session.PollingCursor != ""
			log.Warn().
				Err(err).
				Dur("retry_in", retryDelay).
				Bool("has_polling_cursor", hasPollingCursor).
				Msg("Failed to fetch initial REST inbox state, retrying")
			if !pollingStarted && hasPollingCursor && ctx.Err() == nil {
				tc.client.StartPolling(ctx, gen)
				pollingStarted = true
			}
			if !waitForXChatInboxRetry(ctx, retryDelay) {
				return
			}
			retryDelay = min(retryDelay*2, 30*time.Minute)
		}
	}(runtimeGen)

	if ctx.Err() != nil {
		return
	}
	// Socket readiness can happen before startup finishes. Publish only from here.
	tc.publishRuntimeState()

	// Update remote profile from cached user data
	currentUserID := tc.currentUserID()
	if MakeUserLoginID(currentUserID) != tc.userLogin.ID {
		log.Warn().
			Str("user_login_id", ParseUserLoginID(tc.userLogin.ID)).
			Str("current_user_id", currentUserID).
			Msg("User login ID mismatch")
	}
	if err := tc.forceRefreshUserInCacheByID(ctx, currentUserID); err != nil {
		log.Warn().
			Err(err).
			Str("current_user_id", currentUserID).
			Msg("Failed to refresh current user profile")
	}

	tc.userCacheLock.RLock()
	selfUser := tc.userCache[currentUserID]
	selfFetchedAt := tc.userCacheFetchedAt[currentUserID]
	tc.userCacheLock.RUnlock()
	var remoteProfile *status.RemoteProfile
	if selfUser != nil {
		remoteProfile = tc.makeXChatRemoteProfile(ctx, selfUser, selfFetchedAt)
	}

	// Serialize final user-login changes with reconnect catch-up. Page
	// checkpoints have already persisted max sequence, cursor and pull version;
	// rewriting them here could clobber a newer reconnect checkpoint.
	tc.xchatInboxSyncLock.Lock()
	defer tc.xchatInboxSyncLock.Unlock()
	tc.saveLock.Lock()
	defer tc.saveLock.Unlock()
	if remoteProfile != nil {
		if tc.userLogin.RemoteName != remoteProfile.Username ||
			tc.userLogin.RemoteProfile != *remoteProfile {
			tc.userLogin.RemoteName = remoteProfile.Username
			tc.userLogin.RemoteProfile = *remoteProfile
		}
	}
	inboxSyncComplete := !processor.SequenceCheckpointBlocked()
	if meta.PendingEncryptedSync && inboxSyncComplete {
		meta.PendingEncryptedSync = false
		log.Info().Msg("Post-migration: encrypted room sync completed")
	} else if meta.PendingEncryptedSync {
		log.Warn().Msg("Post-migration encrypted room sync paused; will resume from saved inbox cursor")
	}

	if err := tc.unlockedSaveUserLoginState(ctx); err != nil {
		log.Err(err).Msg("Failed to save user login after XChat inbox sync")
	}
}

const xchatInboxRateLimitRetryDelay = 5 * time.Minute

func waitForXChatInboxRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// makeXChatRemoteProfile creates a RemoteProfile from XChat user data.
func (tc *TwitterClient) makeXChatRemoteProfile(ctx context.Context, user *types.User, fetchedAt time.Time) *status.RemoteProfile {
	avatarMXC := tc.syncOwnAvatarFromUser(ctx, user, fetchedAt)
	return &status.RemoteProfile{
		Username: user.ScreenName,
		Name:     user.Name,
		Avatar:   avatarMXC,
	}
}

func (tc *TwitterClient) syncOwnAvatarFromUser(ctx context.Context, user *types.User, fetchedAt time.Time) id.ContentURIString {
	if user == nil || user.IDStr == "" {
		return ""
	}
	if user.IDStr != tc.client.GetCurrentUserID() {
		return ""
	}
	ownGhost, err := tc.connector.br.GetGhostByID(ctx, MakeUserID(user.IDStr))
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to get own ghost by ID for avatar sync")
		return ""
	}
	if userInfo := tc.wrapUserInfoIfNewer(ctx, user.IDStr, user, fetchedAt); userInfo != nil {
		ownGhost.UpdateInfo(ctx, userInfo)
	}
	return ownGhost.AvatarMXC
}

func xchatInboxCursorFromMetadata(cursor *XChatInboxCursorData) *payload.XChatCursor {
	if cursor != nil && cursor.MaxLocalSequenceID != "" {
		return &payload.XChatCursor{MaxLocalSequenceID: cursor.MaxLocalSequenceID}
	}
	if cursor == nil || cursor.CursorID == "" || cursor.GraphSnapshotID == "" {
		return nil
	}
	return &payload.XChatCursor{
		CursorId:        cursor.CursorID,
		GraphSnapshotId: cursor.GraphSnapshotID,
	}
}

func nextXChatInboxCursor(page response.XChatInboxPage) *payload.XChatCursor {
	if page.InboxCursor.PullFinished || page.InboxCursor.CursorID == "" || page.InboxCursor.GraphSnapshotID == "" {
		return nil
	}
	return &payload.XChatCursor{
		CursorId:        page.InboxCursor.CursorID,
		GraphSnapshotId: page.InboxCursor.GraphSnapshotID,
	}
}

func validatedNextXChatInboxCursor(page response.XChatInboxPage) (*payload.XChatCursor, error) {
	if cursor := page.MessageEventsCursor; cursor != nil {
		if cursor.PullFinished {
			return nil, nil
		}
		if cursor.MaxLocalSequenceID == "" {
			return nil, errors.New("XChat message events page has an incomplete cursor")
		}
		return &payload.XChatCursor{MaxLocalSequenceID: cursor.MaxLocalSequenceID}, nil
	}
	// Terminal pages may omit the continuation cursor without setting pull_finished,
	// while still echoing the graph snapshot ID.
	if page.InboxCursor.PullFinished || page.InboxCursor.CursorID == "" {
		return nil, nil
	}
	cursor := nextXChatInboxCursor(page)
	if cursor == nil {
		return nil, errors.New("XChat inbox page is unfinished but has an incomplete cursor")
	}
	return cursor, nil
}

func (tc *TwitterClient) saveXChatInboxCheckpoint(ctx context.Context, cursor *payload.XChatCursor, maxSeqID string, msgPullVersion *int) error {
	tc.saveLock.Lock()
	defer tc.saveLock.Unlock()
	meta := tc.userLogin.Metadata.(*UserLoginMetadata)
	previousCursor := meta.XChatInboxCursor
	previousMaxSequenceID := meta.MaxUserSequenceID
	previousMessagePullVersion := meta.MessagePullVersion
	if cursor == nil {
		meta.XChatInboxCursor = nil
	} else {
		meta.XChatInboxCursor = &XChatInboxCursorData{
			MaxLocalSequenceID: cursor.MaxLocalSequenceID,

			CursorID:        cursor.CursorId,
			GraphSnapshotID: cursor.GraphSnapshotId,
		}
	}
	if maxSeqID != "" && compareIntStrings(maxSeqID, meta.MaxUserSequenceID) > 0 {
		meta.MaxUserSequenceID = maxSeqID
	}
	if msgPullVersion != nil {
		meta.MessagePullVersion = cloneXChatInt(msgPullVersion)
	}
	if err := tc.unlockedSaveUserLoginState(ctx); err != nil {
		meta.XChatInboxCursor = previousCursor
		meta.MaxUserSequenceID = previousMaxSequenceID
		meta.MessagePullVersion = previousMessagePullVersion
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save XChat inbox import checkpoint")
		return err
	}

	evt := zerolog.Ctx(ctx).Info().
		Bool("complete", cursor == nil).
		Str("max_user_sequence_id", meta.MaxUserSequenceID)
	if msgPullVersion != nil {
		evt.Int("message_pull_version", *msgPullVersion)
	}
	if cursor == nil {
		evt.Msg("Cleared XChat inbox import checkpoint")
	} else {
		evt.
			Str("cursor_id", cursor.CursorId).
			Str("graph_snapshot_id", cursor.GraphSnapshotId).
			Msg("Saved XChat inbox import checkpoint")
	}
	return nil
}

func (tc *TwitterClient) restoreXChatFailedEvents() error {
	if tc.xchatFailuresLoaded {
		return nil
	}
	meta := tc.userLogin.Metadata.(*UserLoginMetadata)
	err := tc.client.GetXChatProcessor().SetFailedEventPersistence(meta.XChatFailedEvents, func(ctx context.Context, pending map[string]string) error {
		return tc.saveUserLogin(ctx, func(meta *UserLoginMetadata) {
			meta.XChatFailedEvents = pending
		})
	})
	if err != nil {
		return err
	}
	tc.xchatFailuresLoaded = true
	if len(meta.XChatFailedEvents) > 0 {
		failed, failedConversations, _, oldestFailed := tc.client.GetXChatProcessor().CheckpointBlockers()
		tc.userLogin.Log.Warn().
			Int("pending_failed_events", failed).
			Int("pending_failed_conversations", failedConversations).
			Str("oldest_pending_failed_sequence_id", oldestFailed).
			Str("saved_sequence_id", meta.MaxUserSequenceID).
			Msg("Restored pending XChat event failures; inbox checkpoint remains blocked")
	}
	return nil
}

func (tc *TwitterClient) DoConnect(ctx context.Context) {
	tc.Connect(ctx)
}

func (tc *TwitterClient) HandleCursorChange(ctx context.Context) {
	err := tc.saveUserLoginState(ctx)
	if err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save user login after cursor change")
	}
}

func (tc *TwitterClient) saveUserLogin(ctx context.Context, update func(meta *UserLoginMetadata)) error {
	tc.saveLock.Lock()
	defer tc.saveLock.Unlock()
	update(tc.userLogin.Metadata.(*UserLoginMetadata))
	return tc.userLogin.Save(ctx)
}

func (tc *TwitterClient) saveUserLoginState(ctx context.Context) error {
	tc.saveLock.Lock()
	defer tc.saveLock.Unlock()
	return tc.unlockedSaveUserLoginState(ctx)
}

func (tc *TwitterClient) unlockedSaveUserLoginState(ctx context.Context) error {
	meta := tc.userLogin.Metadata.(*UserLoginMetadata)
	if tc.connector.Config.CacheSession {
		meta.Session = tc.client.GetSession()
		if meta.Session != nil {
			meta.Session.LastSaved = time.Now()
		}
	}
	return tc.userLogin.Save(ctx)
}

func (tc *TwitterClient) saveCookies(ctx context.Context) {
	tc.saveLock.Lock()
	defer tc.saveLock.Unlock()
	log := zerolog.Ctx(ctx)
	// A re-login replaces the metadata before it replaces the client.
	if tc.loggedOut || tc.userLogin.Client != tc || tc.userLogin.Metadata != tc.cookiesMeta {
		log.Debug().Msg("Not saving updated cookies of a client that is no longer active")
		return
	}
	if !tc.client.IsLoggedIn() || tc.client.GetCookies()[string(cookies.XCt0)] == "" {
		log.Debug().Msg("Not saving updated cookies without a session")
		return
	}
	tc.cookiesMeta.Cookies = tc.client.GetCookieString()
	if err := tc.userLogin.Save(context.WithoutCancel(ctx)); err != nil {
		log.Err(err).Msg("Failed to save updated cookies")
	} else {
		log.Debug().Msg("Saved updated cookies")
	}
}

func (tc *TwitterClient) Disconnect() {
	tc.clearGhostRefreshQueue()
	tc.cancelConnect()
	tc.client.Disconnect()
}

func (tc *TwitterClient) IsLoggedIn() bool {
	return tc.client.IsLoggedIn() && tc.userLogin.BridgeState.GetPrevUnsent().StateEvent != status.StateBadCredentials
}

func (tc *TwitterClient) LogoutRemote(ctx context.Context) {
	log := zerolog.Ctx(ctx)
	tc.saveLock.Lock()
	tc.loggedOut = true
	tc.saveLock.Unlock()
	err := tc.client.Logout(ctx)
	if err != nil {
		log.Err(err).Msg("Failed to log out")
	}
}

func (tc *TwitterClient) IsThisUser(_ context.Context, userID networkid.UserID) bool {
	return MakeUserID(ParseUserLoginID(tc.userLogin.ID)) == userID
}

func (tc *TwitterClient) FullReconnect() {
	tc.Disconnect()
	tc.xchatInboxSyncLock.Lock()
	tc.saveLock.Lock()
	tc.userLogin.Metadata.(*UserLoginMetadata).Session = nil
	tc.saveLock.Unlock()
	tc.xchatInboxSyncLock.Unlock()
	tc.Connect(tc.userLogin.Log.WithContext(tc.connector.br.BackgroundCtx))
}

// Must be called with userCacheLock held.
func (tc *TwitterClient) collectAndCacheUserResults(results []response.XChatUserResult) []string {
	fetchedAt := time.Now()
	fetched := make(map[string]*types.User, len(results))
	seen := make([]string, 0, len(results))
	seenSet := make(exmaps.Set[string], len(results))
	for _, p := range results {
		userID, user := xchatUserFromResult(p)
		if userID == "" {
			continue
		}
		if seenSet.Add(userID) {
			seen = append(seen, userID)
		}
		mergeXChatUser(fetched, userID, user)
	}
	var missingIDs []string
	for _, userID := range seen {
		cached := tc.mergeUserCacheLocked(userID, fetched[userID], fetchedAt, false)
		if !hasCompleteXChatUserProfile(cached) {
			missingIDs = append(missingIDs, userID)
		}
	}
	return missingIDs
}

// cacheUsersFromItem extracts user info from an XChatInboxItem and caches them.
// Returns a list of user IDs that only have RestID without inline Result data.
func (tc *TwitterClient) cacheUsersFromItem(item *response.XChatInboxItem) []string {
	tc.userCacheLock.Lock()
	defer tc.userCacheLock.Unlock()

	detail := item.ConversationDetail
	all := make([]response.XChatUserResult, 0, len(detail.ParticipantsResults)+len(detail.GroupMembersResults)+len(detail.GroupAdminsResults))
	all = append(all, detail.ParticipantsResults...)
	all = append(all, detail.GroupMembersResults...)
	all = append(all, detail.GroupAdminsResults...)
	return tc.collectAndCacheUserResults(all)
}

// HandleConversationDataRefresh is called when conversation data is fetched on-demand.
// It syncs the room data (members, name, avatar, etc.) from the fetched conversation data.
func (tc *TwitterClient) HandleConversationDataRefresh(ctx context.Context, conversationID string, item *response.XChatInboxItem) {
	tc.xchatInboxSyncLock.Lock()
	defer tc.xchatInboxSyncLock.Unlock()
	if item == nil {
		return
	}
	if tc.connector.br.BackgroundCtx != nil {
		ctx = tc.userLogin.Log.WithContext(tc.connector.br.BackgroundCtx)
	}
	if ctx.Err() != nil {
		return
	}

	log := zerolog.Ctx(ctx).With().
		Str("conversation_id", conversationID).
		Logger()
	returnedConversationID := item.ConversationDetail.ConversationID
	item.ConversationDetail.ConversationID = conversationDataResultID(
		conversationID,
		returnedConversationID,
	)
	if item.ConversationDetail.ConversationID != returnedConversationID {
		log.Debug().
			Str("returned_conversation_id", returnedConversationID).
			Str("resolved_conversation_id", item.ConversationDetail.ConversationID).
			Msg("Normalized conversation ID from conversation data refresh")
	}

	// Build users map from item and collect missing IDs
	users := make(map[string]*types.User)
	var missingIDs []string

	collect := func(results []response.XChatUserResult) {
		for _, r := range results {
			userID, user := xchatUserFromResult(r)
			if userID == "" {
				continue
			}
			mergeXChatUser(users, userID, user)
			if !hasCompleteXChatUserProfile(user) {
				missingIDs = append(missingIDs, userID)
			}
		}
	}
	collect(item.ConversationDetail.ParticipantsResults)
	collect(item.ConversationDetail.GroupMembersResults)
	collect(item.ConversationDetail.GroupAdminsResults)

	// Fallback for 1:1 DMs: if no participants in response, parse from conversation ID
	if len(item.ConversationDetail.ParticipantsResults) == 0 && !strings.HasPrefix(conversationID, "g") {
		parts := strings.Split(conversationID, ":")
		if len(parts) == 2 {
			for _, userID := range parts {
				if userID != "" && users[userID] == nil {
					missingIDs = append(missingIDs, userID)
				}
			}
			// Populate ParticipantsResults so syncXChatChannel can build member list
			for _, userID := range parts {
				if userID != "" {
					item.ConversationDetail.ParticipantsResults = append(
						item.ConversationDetail.ParticipantsResults,
						response.XChatUserResult{RestID: userID},
					)
				}
			}
			log.Debug().
				Strs("parsed_user_ids", parts).
				Msg("Parsed user IDs from conversation ID (no participants in response)")
		}
	}

	tc.cacheUsersFromItem(item)

	// Fetch missing users via API
	if err := tc.ensureUsersInCacheByID(ctx, missingIDs); err != nil {
		log.Warn().Err(err).Msg("Failed to fetch missing users for conversation data refresh")
	}

	log.Debug().
		Int("users_count", len(users)).
		Int("missing_fetched", len(missingIDs)).
		Msg("Syncing conversation data from refresh callback")

	if _, err := tc.syncXChatChannel(ctx, item, users); err != nil {
		log.Warn().Err(err).Msg("Failed to sync conversation data from refresh callback")
	}
}

func isAccountRestrictedError(err error) bool {
	return errors.Is(err, twittermeow.ErrUserSuspended) ||
		errors.Is(err, twittermeow.ErrNotActive) ||
		errors.Is(err, twittermeow.ErrAccountTemporarilyLocked) ||
		errors.Is(err, twittermeow.ErrAccountAccessRequired)
}

func authErrorCode(err error) status.BridgeStateErrorCode {
	if isAccountRestrictedError(err) {
		return "twitter-account-restricted"
	}
	return "twitter-invalid-credentials"
}

func authErrorUserAction(err error) status.BridgeStateUserAction {
	if isAccountRestrictedError(err) {
		return status.UserActionRestart
	}
	return ""
}
