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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/exmaps"
	"go.mau.fi/util/jsontime"
	"go.mau.fi/util/ptr"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/crypto"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

const (
	minGhostSyncInterval        = 1 * time.Hour
	namelessGhostSyncInterval   = 5 * time.Minute
	ghostLastSyncSaveInterval   = 30 * time.Minute
	ghostRefreshBatchWait       = 5 * time.Second
	ghostRefreshInterBatchDelay = 500 * time.Millisecond
	ghostRefreshBatchSize       = 100
	ghostRefreshErrorBackoff    = 1 * time.Minute
	ghostRefreshRateLimitWait   = 5 * time.Minute
)

// getLatestConversationKey retrieves the latest conversation key for a conversation.
func (tc *TwitterClient) getLatestConversationKey(ctx context.Context, conversationID string) *crypto.ConversationKey {
	km := tc.client.GetKeyManager()
	if km == nil {
		return nil
	}
	key, err := km.GetLatestConversationKey(ctx, conversationID)
	if err != nil || key == nil {
		return nil
	}
	return key
}

func (tc *TwitterClient) GetChatInfo(ctx context.Context, portal *bridgev2.Portal) (*bridgev2.ChatInfo, error) {
	if portal == nil {
		return nil, fmt.Errorf("portal is nil")
	}

	conversationID := ParsePortalID(portal.PortalKey.ID)
	item, users, err := tc.fetchConversationData(ctx, conversationID)
	if err != nil {
		return nil, err
	}

	conv := tc.xchatItemToConversation(ctx, item, users)
	if conv == nil {
		return nil, fmt.Errorf("failed to build conversation from fetched data")
	}

	tc.expectMuteEcho(ctx, portal, conv.Muted)
	return tc.xchatItemToChatInfo(ctx, item, users, conv), nil
}

func (tc *TwitterClient) GetUserInfo(ctx context.Context, ghost *bridgev2.Ghost) (*bridgev2.UserInfo, error) {
	userID := ParseUserID(ghost.ID)
	if userID == "" {
		return nil, nil
	}
	if ghost.Name != "" {
		if tc.isGhostProfileStale(ghost) {
			tc.enqueueGhostRefresh(userID)
		}
		if ghost.NameSet && ghost.AvatarSet {
			return nil, nil
		}
		userInfo, _ := tc.getCachedUserInfoIfNewer(ghost, userID)
		return userInfo, nil
	}
	if !tc.isGhostProfileStaleAfter(ghost, namelessGhostSyncInterval) {
		userInfo, _ := tc.getCachedUserInfoIfNewer(ghost, userID)
		return userInfo, nil
	}
	fetchErr := tc.ensureUsersInCacheByID(ctx, []string{userID})
	userInfo, fetchedAt := tc.getCachedUserInfoIfNewer(ghost, userID)
	if userInfo == nil && fetchErr == nil {
		fetchErr = tc.forceRefreshUserInCacheByID(ctx, userID)
		userInfo, fetchedAt = tc.getCachedUserInfoIfNewer(ghost, userID)
		if userInfo == nil && fetchErr == nil {
			return &bridgev2.UserInfo{ExtraUpdates: tc.connector.makeGhostLastSyncUpdater(time.Now())}, nil
		}
	}
	var unresolvedErr unresolvedUsersError
	if fetchErr != nil && errors.As(fetchErr, &unresolvedErr) {
		if userInfo == nil {
			return &bridgev2.UserInfo{ExtraUpdates: tc.connector.makeGhostLastSyncUpdater(time.Now())}, nil
		}
		if userInfo.ExtraUpdates == nil {
			userInfo.ExtraUpdates = tc.connector.makeGhostLastSyncUpdater(time.Now())
		}
		return userInfo, nil
	}
	if userInfo == nil {
		if fetchErr != nil {
			return nil, fetchErr
		}
		return nil, nil
	}
	if !fetchedAt.IsZero() && time.Since(fetchedAt) >= minGhostSyncInterval {
		tc.enqueueGhostRefresh(userID)
	}
	return userInfo, nil
}

func (tc *TwitterClient) getCachedUserInfoIfNewer(ghost *bridgev2.Ghost, userID string) (*bridgev2.UserInfo, time.Time) {
	lastSync := tc.ghostLastSync(ghost)
	tc.userCacheLock.RLock()
	user, ok := tc.userCache[userID]
	fetchedAt := tc.userCacheFetchedAt[userID]
	tc.userCacheLock.RUnlock()
	if !ok || !hasXChatUserDisplayInfo(user) {
		return nil, time.Time{}
	}
	if !lastSync.IsZero() && (fetchedAt.IsZero() || fetchedAt.Before(lastSync)) {
		return nil, time.Time{}
	}
	return tc.connector.wrapUserInfoWithSyncTime(tc.client, user, fetchedAt), fetchedAt
}

func (tc *TwitterClient) getDMChatInfoCompleteness(ctx context.Context, info *bridgev2.ChatInfo) (isDM bool, complete bool, memberCount int, missingUserInfo int) {
	if info == nil {
		return false, false, 0, 0
	}
	if info.Type == nil || *info.Type != database.RoomTypeDM {
		// Non-DM conversations don't use member-derived room naming.
		return false, true, 0, 0
	}
	if info.Members == nil || !info.Members.IsFull {
		return true, false, 0, 0
	}

	memberCount = info.Members.TotalMemberCount
	if memberCount == 0 && len(info.Members.MemberMap) > 0 {
		memberCount = len(info.Members.MemberMap)
	}
	for _, member := range info.Members.MemberMap {
		if member.UserInfo == nil {
			if tc.connector != nil && tc.connector.br != nil && member.Sender != "" {
				if ghost, err := tc.connector.br.GetExistingGhostByID(ctx, member.Sender); err == nil && ghost != nil && strings.TrimSpace(ghost.Name) != "" && !tc.ghostLastSync(ghost).IsZero() {
					continue
				}
			}
			missingUserInfo++
			continue
		}
		if member.UserInfo.Name == nil || strings.TrimSpace(*member.UserInfo.Name) == "" {
			missingUserInfo++
		}
	}

	complete = memberCount >= 2 && missingUserInfo == 0
	return true, complete, memberCount, missingUserInfo
}

func (tc *TwitterClient) isDMChatInfoComplete(ctx context.Context, info *bridgev2.ChatInfo) bool {
	_, complete, _, _ := tc.getDMChatInfoCompleteness(ctx, info)
	return complete
}

func (tc *TwitterClient) currentUserID() string {
	currentUserID := strings.TrimSpace(tc.client.GetCurrentUserID())
	if currentUserID == "" {
		currentUserID = ParseUserLoginID(tc.userLogin.ID)
	}
	return currentUserID
}

func xchatUserFromResult(result response.XChatUserResult) (string, *types.User) {
	userID := strings.TrimSpace(result.RestID)
	if result.Result == nil {
		return userID, nil
	}
	user := twittermeow.ConvertXChatUserToUser(result.Result)
	if user == nil {
		return userID, nil
	}
	if userID == "" {
		userID = strings.TrimSpace(user.IDStr)
	}
	if userID != "" {
		user.IDStr = userID
	}
	return userID, user
}

func hasXChatUserDisplayInfo(user *types.User) bool {
	return user != nil && (strings.TrimSpace(user.ScreenName) != "" || strings.TrimSpace(user.Name) != "")
}

func hasCompleteXChatUserProfile(user *types.User) bool {
	return user != nil && strings.TrimSpace(user.ScreenName) != "" && strings.TrimSpace(user.Name) != ""
}

func xchatUserProfileQuality(user *types.User) int {
	if user == nil {
		return 0
	}
	quality := 0
	if strings.TrimSpace(user.ScreenName) != "" {
		quality += 2
	}
	if strings.TrimSpace(user.Name) != "" {
		quality++
	}
	return quality
}

func xchatMemberUser(r response.XChatMemberResult) (string, *types.User) {
	if r.MemberResults == nil {
		return "", nil
	}
	userID, user := xchatUserFromResult(*r.MemberResults)
	if userID == "" {
		userID = strings.TrimSpace(r.ID)
		if user != nil {
			user.IDStr = userID
		}
	}
	return userID, user
}

func userAvatarURL(user *types.User) string {
	if user == nil {
		return ""
	}
	if user.ProfileImageURLHTTPS != "" {
		return user.ProfileImageURLHTTPS
	}
	return user.ProfileImageURL
}

func isRateLimitError(err error) bool {
	if errors.Is(err, twittermeow.ErrRatelimitExceeded) {
		return true
	}
	var twitterErrs *twittermeow.TwitterErrors
	return errors.As(err, &twitterErrs) && twitterErrs.StatusCode == http.StatusTooManyRequests
}

func userProfileChanged(cached, merged *types.User) bool {
	if !hasXChatUserDisplayInfo(merged) {
		return false
	}
	return cached == nil ||
		cached.Name != merged.Name ||
		cached.ScreenName != merged.ScreenName ||
		userAvatarURL(cached) != userAvatarURL(merged)
}

func preferBetterUser(best *types.User, fetchedAt time.Time, candidate *types.User, candidateAt time.Time) (*types.User, time.Time) {
	bestQ := xchatUserProfileQuality(best)
	candQ := xchatUserProfileQuality(candidate)
	if candQ > bestQ ||
		(candQ == bestQ && candQ > 0 && ((userAvatarURL(best) == "" && userAvatarURL(candidate) != "") || (fetchedAt.IsZero() && !candidateAt.IsZero()))) {
		return candidate, candidateAt
	}
	return best, fetchedAt
}

func ghostMetadata(ghost *bridgev2.Ghost) *GhostMetadata {
	if ghost == nil {
		return nil
	}
	meta, _ := ghost.Metadata.(*GhostMetadata)
	return meta
}

type unresolvedUsersError struct {
	unresolved int
	total      int
}

func (e unresolvedUsersError) Error() string {
	return fmt.Sprintf("GetUsersByIdsForXChat did not return complete profiles for %d of %d users", e.unresolved, e.total)
}

func (tc *TwitterConnector) makeGhostLastSyncUpdater(syncedAt time.Time) func(context.Context, *bridgev2.Ghost) bool {
	if syncedAt.IsZero() {
		return nil
	}
	return func(_ context.Context, ghost *bridgev2.Ghost) bool {
		meta := ghostMetadata(ghost)
		if meta == nil {
			return false
		}
		tc.ghostMetaLock.Lock()
		prev := meta.LastSync.Time
		if !syncedAt.After(prev) {
			tc.ghostMetaLock.Unlock()
			return false
		}
		meta.LastSync = jsontime.Unix{Time: syncedAt}
		tc.ghostMetaLock.Unlock()
		return prev.IsZero() || !syncedAt.Truncate(ghostLastSyncSaveInterval).Equal(prev.Truncate(ghostLastSyncSaveInterval))
	}
}

func (tc *TwitterClient) ghostLastSync(ghost *bridgev2.Ghost) time.Time {
	meta := ghostMetadata(ghost)
	if tc.connector == nil || meta == nil {
		return time.Time{}
	}
	tc.connector.ghostMetaLock.RLock()
	lastSync := meta.LastSync.Time
	tc.connector.ghostMetaLock.RUnlock()
	return lastSync
}

func (tc *TwitterClient) isGhostProfileStale(ghost *bridgev2.Ghost) bool {
	return tc.isGhostProfileStaleAfter(ghost, minGhostSyncInterval)
}

func (tc *TwitterClient) isGhostProfileStaleAfter(ghost *bridgev2.Ghost, interval time.Duration) bool {
	if tc.connector == nil || ghostMetadata(ghost) == nil {
		return false
	}
	lastSync := tc.ghostLastSync(ghost)
	return lastSync.IsZero() || time.Since(lastSync) >= interval
}

func (tc *TwitterClient) updateGhostUserInfo(ctx context.Context, userID string, user *types.User, syncedAt time.Time) {
	if userID == "" || !hasXChatUserDisplayInfo(user) || tc.connector == nil || tc.connector.br == nil {
		return
	}
	userInfo := tc.wrapUserInfoIfNewer(ctx, userID, user, syncedAt)
	if userInfo == nil {
		return
	}
	ghost, err := tc.connector.br.GetGhostByID(ctx, MakeUserID(userID))
	if err != nil {
		zerolog.Ctx(ctx).Debug().Err(err).Str("user_id", userID).Msg("Failed to get ghost by ID for user info update")
		return
	}
	ghost.UpdateInfo(ctx, userInfo)
}

func (tc *TwitterClient) markGhostSynced(ctx context.Context, userID string, syncedAt time.Time) {
	if userID == "" || syncedAt.IsZero() || tc.connector == nil || tc.connector.br == nil {
		return
	}
	ghost, err := tc.connector.br.GetExistingGhostByID(ctx, MakeUserID(userID))
	if err != nil || ghost == nil {
		return
	}
	ghost.UpdateInfo(ctx, &bridgev2.UserInfo{ExtraUpdates: tc.connector.makeGhostLastSyncUpdater(syncedAt)})
}

func (tc *TwitterClient) clearGhostRefreshQueue() {
	tc.ghostRefreshLock.Lock()
	clear(tc.ghostRefreshQueue)
	tc.ghostRefreshLock.Unlock()
}

func (tc *TwitterClient) ghostRefreshQueueLen() int {
	tc.ghostRefreshLock.Lock()
	n := len(tc.ghostRefreshQueue)
	tc.ghostRefreshLock.Unlock()
	return n
}

func (tc *TwitterClient) enqueueGhostRefresh(userID string) {
	if userID == "" || tc.client == nil || !tc.client.IsLoggedIn() {
		return
	}
	tc.ghostRefreshLock.Lock()
	if tc.ghostRefreshQueue == nil {
		tc.ghostRefreshQueue = exmaps.Set[string]{}
	}
	added := tc.ghostRefreshQueue.Add(userID)
	wake := tc.ghostRefreshWake
	tc.ghostRefreshLock.Unlock()
	if added && wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

func (tc *TwitterClient) takeGhostRefreshBatch() []string {
	tc.ghostRefreshLock.Lock()
	defer tc.ghostRefreshLock.Unlock()
	if len(tc.ghostRefreshQueue) == 0 {
		return nil
	}
	batch := make([]string, 0, min(len(tc.ghostRefreshQueue), ghostRefreshBatchSize))
	for id := range tc.ghostRefreshQueue {
		batch = append(batch, id)
		tc.ghostRefreshQueue.Remove(id)
		if len(batch) == ghostRefreshBatchSize {
			break
		}
	}
	return batch
}

func (tc *TwitterClient) ghostRefreshLoop(ctx context.Context) {
	log := tc.userLogin.Log.With().Str("action", "ghost profile refresh").Logger()
	ctx = log.WithContext(ctx)

	for {
		if ctx.Err() != nil {
			return
		}
		if tc.ghostRefreshQueueLen() == 0 {
			select {
			case <-ctx.Done():
				return
			case <-tc.ghostRefreshWake:
			}
			if ctx.Err() != nil {
				return
			}
			if tc.ghostRefreshQueueLen() == 0 {
				continue
			}
		}

		if tc.ghostRefreshQueueLen() < ghostRefreshBatchSize {
			if !waitForXChatInboxRetry(ctx, ghostRefreshBatchWait) {
				return
			}
		}

		if ctx.Err() != nil {
			return
		}
		batch := tc.takeGhostRefreshBatch()
		if len(batch) == 0 {
			continue
		}

		if tc.client == nil || !tc.client.IsLoggedIn() {
			tc.clearGhostRefreshQueue()
			continue
		}

		if err := tc.refreshGhostsByID(ctx, batch); err != nil {
			if ctx.Err() != nil {
				return
			}
			if twittermeow.IsAuthError(err) {
				tc.clearGhostRefreshQueue()
				log.Warn().Err(err).Int("batch_size", len(batch)).Dur("backoff", ghostRefreshErrorBackoff).Msg("Cleared ghost profile refresh queue due to auth error")
				if !waitForXChatInboxRetry(ctx, ghostRefreshErrorBackoff) {
					return
				}
				continue
			}
			backoff := ghostRefreshErrorBackoff
			if isRateLimitError(err) {
				backoff = ghostRefreshRateLimitWait
				var rateLimitErr twittermeow.RateLimitError
				if errors.As(err, &rateLimitErr) {
					if wait := time.Until(rateLimitErr.Reset); wait > backoff {
						backoff = wait
					}
				}
			}
			log.Warn().Err(err).Int("batch_size", len(batch)).Dur("backoff", backoff).Msg("Failed to refresh ghost profiles")
			if !waitForXChatInboxRetry(ctx, backoff) {
				return
			}
			continue
		}

		if tc.ghostRefreshQueueLen() > 0 {
			if !waitForXChatInboxRetry(ctx, ghostRefreshInterBatchDelay) {
				return
			}
		}
	}
}

func (tc *TwitterClient) refreshGhostsByID(ctx context.Context, ids []string) error {
	if len(ids) == 0 || tc.connector == nil || tc.connector.br == nil {
		return nil
	}
	staleIDs := make([]string, 0, len(ids))
	for _, userID := range ids {
		ghost, err := tc.connector.br.GetExistingGhostByID(ctx, MakeUserID(userID))
		if err != nil || ghost == nil || !tc.isGhostProfileStale(ghost) {
			continue
		}
		staleIDs = append(staleIDs, userID)
	}
	if len(staleIDs) == 0 {
		return nil
	}

	resp, err := tc.client.GetUsersByIdsForXChat(ctx, payload.NewGetUsersByIdsForXChatVariables(staleIDs))
	if err != nil {
		return err
	}
	syncedAt := time.Now()
	fetched := make(map[string]*types.User, len(staleIDs))
	for _, r := range resp.Data.GetMemberResults.Results {
		userID, user := xchatMemberUser(r)
		if userID == "" || user == nil {
			continue
		}
		mergeXChatUser(fetched, userID, user)
	}
	resolved := make(map[string]*types.User, len(fetched))
	tc.userCacheLock.Lock()
	for userID, user := range fetched {
		if !hasXChatUserDisplayInfo(user) {
			continue
		}
		tc.mergeUserCacheLocked(userID, user, syncedAt, true)
		resolved[userID] = user
	}
	tc.userCacheLock.Unlock()

	for _, userID := range staleIDs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if user, ok := resolved[userID]; ok {
			tc.updateGhostUserInfo(ctx, userID, user, syncedAt)
		} else {
			tc.markGhostSynced(ctx, userID, syncedAt)
		}
	}
	return nil
}

func (tc *TwitterClient) mergeUserCacheLocked(userID string, user *types.User, fetchedAt time.Time, authoritative bool) *types.User {
	merged := mergeXChatUser(tc.userCache, userID, user)
	fresh := hasCompleteXChatUserProfile(user) || (authoritative && hasXChatUserDisplayInfo(user))
	if userID != "" && !fetchedAt.IsZero() && fresh {
		if tc.userCacheFetchedAt == nil {
			tc.userCacheFetchedAt = make(map[string]time.Time)
		}
		tc.userCacheFetchedAt[userID] = fetchedAt
	}
	return merged
}

func mergeXChatUser(users map[string]*types.User, userID string, user *types.User) *types.User {
	existing := users[userID]
	if userID == "" || user == nil {
		return existing
	}
	if existing == nil {
		users[userID] = user
		return user
	}
	// XChat can split a member's core data across duplicate result sets. Fill
	// missing fields without allowing a partial result to erase known metadata.
	merged := *existing
	if merged.IDStr == "" {
		merged.IDStr = userID
	}
	if strings.TrimSpace(user.ScreenName) != "" {
		merged.ScreenName = user.ScreenName
	}
	if strings.TrimSpace(user.Name) != "" {
		merged.Name = user.Name
	}
	if userAvatarURL(user) != "" {
		merged.ProfileImageURL = user.ProfileImageURL
		merged.ProfileImageURLHTTPS = user.ProfileImageURLHTTPS
	}
	users[userID] = &merged
	return &merged
}

func preferXChatUserResult(existing, candidate response.XChatUserResult) response.XChatUserResult {
	_, existingUser := xchatUserFromResult(existing)
	_, candidateUser := xchatUserFromResult(candidate)
	if (existing.Result == nil && candidate.Result != nil) ||
		(!hasCompleteXChatUserProfile(existingUser) && hasCompleteXChatUserProfile(candidateUser)) ||
		xchatUserProfileQuality(candidateUser) > xchatUserProfileQuality(existingUser) {
		return candidate
	}
	return existing
}

func (tc *TwitterClient) ensureUsersInCacheByID(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}

	uniq := make(map[string]struct{}, len(ids))
	missing := make([]string, 0, len(ids))

	tc.userCacheLock.RLock()
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, seen := uniq[id]; seen {
			continue
		}
		uniq[id] = struct{}{}
		if cached, ok := tc.userCache[id]; !ok || !hasCompleteXChatUserProfile(cached) {
			missing = append(missing, id)
		}
	}
	tc.userCacheLock.RUnlock()

	if len(missing) == 0 {
		return nil
	}

	return tc.fetchUsersByIDAndCache(ctx, missing)
}

func (tc *TwitterClient) forceRefreshUserInCacheByID(ctx context.Context, userID string) error {
	if userID == "" {
		return nil
	}
	return tc.fetchUsersByIDAndCache(ctx, []string{userID})
}

func (tc *TwitterClient) fetchUsersByIDAndCache(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}

	var profileErrs []error
	for i := 0; i < len(ids); i += ghostRefreshBatchSize {
		batch := ids[i:min(i+ghostRefreshBatchSize, len(ids))]
		resp, err := tc.client.GetUsersByIdsForXChat(ctx, payload.NewGetUsersByIdsForXChatVariables(batch))
		if err != nil {
			return err
		}

		fetchedAt := time.Now()
		fetched := make(map[string]*types.User, len(batch))
		for _, r := range resp.Data.GetMemberResults.Results {
			userID, user := xchatMemberUser(r)
			if userID == "" || user == nil {
				continue
			}
			mergeXChatUser(fetched, userID, user)
		}
		tc.userCacheLock.Lock()
		for userID, user := range fetched {
			tc.mergeUserCacheLocked(userID, user, fetchedAt, true)
		}
		unresolved := 0
		for _, userID := range batch {
			if !hasCompleteXChatUserProfile(tc.userCache[userID]) {
				unresolved++
			}
		}
		tc.userCacheLock.Unlock()
		if unresolved > 0 {
			profileErrs = append(profileErrs, unresolvedUsersError{unresolved: unresolved, total: len(batch)})
		}
	}

	return errors.Join(profileErrs...)
}

func parseDMParticipantIDs(conversationID string) (string, []string, bool) {
	normalizedConversationID := NormalizeConversationID(conversationID)
	if strings.HasPrefix(normalizedConversationID, "g") {
		return normalizedConversationID, nil, false
	}

	parts := strings.Split(normalizedConversationID, ":")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return normalizedConversationID, nil, false
	}
	return normalizedConversationID, parts, true
}

func dmOtherUserID(portalID networkid.PortalID, selfUserID string) string {
	_, parts, ok := parseDMParticipantIDs(ParsePortalID(portalID))
	if !ok || parts[0] == parts[1] {
		return ""
	} else if parts[0] == selfUserID {
		return parts[1]
	} else if parts[1] == selfUserID {
		return parts[0]
	}
	return ""
}

func isSelfConversationID(conversationID, selfUserID string) bool {
	if selfUserID == "" {
		return false
	}
	_, parts, ok := parseDMParticipantIDs(conversationID)
	return ok && parts[0] == selfUserID && parts[1] == selfUserID
}

func (tc *TwitterClient) cacheUserForID(userID string, user *types.User, fetchedAt time.Time, authoritative bool) *types.User {
	if userID == "" || user == nil {
		return nil
	}
	tc.userCacheLock.Lock()
	user = tc.mergeUserCacheLocked(userID, user, fetchedAt, authoritative)
	tc.userCacheLock.Unlock()
	return user
}

func (tc *TwitterClient) resolveSelfDMUser(ctx context.Context, selfUserID string, users map[string]*types.User, inbox *response.TwitterInboxData) *types.User {
	if selfUserID == "" {
		return nil
	}

	if users != nil {
		if user := tc.cacheUserForID(selfUserID, users[selfUserID], time.Time{}, false); user != nil {
			return user
		}
	}

	if inbox != nil && inbox.Users != nil {
		if user := tc.cacheUserForID(selfUserID, inbox.Users[selfUserID], time.Time{}, false); user != nil {
			return user
		}
	}

	tc.userCacheLock.RLock()
	cached := tc.userCache[selfUserID]
	cachedAt := tc.userCacheFetchedAt[selfUserID]
	tc.userCacheLock.RUnlock()
	if hasXChatUserDisplayInfo(cached) && !cachedAt.IsZero() && time.Since(cachedAt) < minGhostSyncInterval {
		return cached
	}

	if err := tc.forceRefreshUserInCacheByID(ctx, selfUserID); err != nil {
		zerolog.Ctx(ctx).Warn().
			Err(err).
			Str("user_id", selfUserID).
			Msg("Failed to refresh current user profile for self DM metadata")
	}

	tc.userCacheLock.RLock()
	user := tc.userCache[selfUserID]
	tc.userCacheLock.RUnlock()
	return user
}

func (tc *TwitterClient) applySelfDMNameAndAvatar(ctx context.Context, conversationID string, info *bridgev2.ChatInfo, users map[string]*types.User, inbox *response.TwitterInboxData) {
	if info == nil {
		return
	}

	selfUserID := tc.currentUserID()
	if !isSelfConversationID(conversationID, selfUserID) {
		return
	}

	user := tc.resolveSelfDMUser(ctx, selfUserID, users, inbox)
	if user == nil {
		zerolog.Ctx(ctx).Warn().
			Str("conversation_id", conversationID).
			Str("user_id", selfUserID).
			Msg("Could not resolve current user profile for self DM metadata")
		return
	}

	userInfo := tc.connector.wrapUserInfo(tc.client, user)
	info.Name = userInfo.Name
	info.Avatar = userInfo.Avatar
}

func (tc *TwitterClient) buildChatMembersFromUserIDs(ctx context.Context, conversationID string, userIDs []string, inbox *response.TwitterInboxData) *bridgev2.ChatMemberList {
	log := zerolog.Ctx(ctx).With().
		Str("conversation_id", conversationID).
		Logger()

	uniq := make(map[string]struct{}, len(userIDs))
	ids := make([]string, 0, len(userIDs))
	for _, id := range userIDs {
		if id == "" {
			continue
		}
		if _, seen := uniq[id]; seen {
			continue
		}
		uniq[id] = struct{}{}
		ids = append(ids, id)
	}

	memberMap := make(bridgev2.ChatMemberMap, len(ids))
	if len(ids) == 0 {
		return &bridgev2.ChatMemberList{
			IsFull:           true,
			TotalMemberCount: 0,
			MemberMap:        memberMap,
		}
	}

	// Find which participant user IDs we can't resolve from the inbox or cache, then fetch those.
	missing := make([]string, 0, len(ids))
	tc.userCacheLock.RLock()
	for _, id := range ids {
		if inbox != nil && inbox.Users != nil {
			if u := inbox.Users[id]; hasCompleteXChatUserProfile(u) {
				continue
			}
		}
		if hasCompleteXChatUserProfile(tc.userCache[id]) {
			continue
		}
		missing = append(missing, id)
	}
	tc.userCacheLock.RUnlock()

	if len(missing) > 0 {
		if err := tc.ensureUsersInCacheByID(ctx, missing); err != nil {
			log.Warn().
				Err(err).
				Int("missing_users", len(missing)).
				Msg("Failed to fetch missing users for chat member list")
		}
	}

	missingAfter := 0
	now := time.Now()
	for _, id := range ids {
		var bestUser *types.User
		var fetchedAt time.Time
		if inbox != nil && inbox.Users != nil {
			if u := inbox.Users[id]; u != nil {
				bestUser = u
				if hasCompleteXChatUserProfile(u) {
					fetchedAt = now
				}
			}
		}
		tc.userCacheLock.RLock()
		cached, cachedAt := tc.userCache[id], tc.userCacheFetchedAt[id]
		tc.userCacheLock.RUnlock()
		bestUser, fetchedAt = preferBetterUser(bestUser, fetchedAt, cached, cachedAt)
		if hasCompleteXChatUserProfile(cached) && !cachedAt.IsZero() {
			bestUser, fetchedAt = cached, cachedAt
		}
		userInfo := tc.wrapUserInfoIfNewer(ctx, id, bestUser, fetchedAt)
		if !hasXChatUserDisplayInfo(bestUser) {
			missingAfter++
		}
		memberMap.Set(bridgev2.ChatMember{
			EventSender: tc.MakeEventSender(id),
			UserInfo:    userInfo,
		})
	}

	log.Debug().
		Int("participants", len(ids)).
		Int("missing_before", len(missing)).
		Int("missing_after", missingAfter).
		Msg("Built chat member list")

	return &bridgev2.ChatMemberList{
		IsFull:           true,
		TotalMemberCount: len(ids),
		MemberMap:        memberMap,
	}
}

func (tc *TwitterConnector) formatUserDisplayName(user *types.User) *string {
	name := strings.TrimSpace(user.Name)
	username := strings.TrimSpace(user.ScreenName)
	if (name == "" && username == "") || tc.Config.displaynameTemplate == nil {
		return nil
	}
	formatted := strings.TrimSpace(tc.Config.FormatDisplayname(username, name))
	if name == "" || username == "" {
		if formatted == strings.TrimSpace(tc.Config.FormatDisplayname("", "")) {
			if name == "" {
				formatted = strings.TrimSpace(tc.Config.FormatDisplayname(username, username))
			} else {
				return nil
			}
		}
	}
	if formatted == "" {
		return nil
	}
	return ptr.Ptr(formatted)
}

func (tc *TwitterConnector) wrapUserInfo(cli *twittermeow.Client, user *types.User) *bridgev2.UserInfo {
	if user == nil {
		return nil
	}
	info := &bridgev2.UserInfo{
		Name: tc.formatUserDisplayName(user),
	}
	if avatarURL := userAvatarURL(user); avatarURL != "" {
		info.Avatar = makeAvatar(cli, avatarURL)
	}
	if username := strings.TrimSpace(user.ScreenName); username != "" {
		info.Identifiers = []string{fmt.Sprintf("twitter:%s", username)}
	}
	return info
}

func (tc *TwitterConnector) wrapUserInfoWithSyncTime(cli *twittermeow.Client, user *types.User, syncedAt time.Time) *bridgev2.UserInfo {
	info := tc.wrapUserInfo(cli, user)
	if info != nil && !syncedAt.IsZero() && hasXChatUserDisplayInfo(user) {
		info.ExtraUpdates = tc.makeGhostLastSyncUpdater(syncedAt)
	}
	return info
}

func (tc *TwitterClient) wrapUserInfoIfNewer(ctx context.Context, userID string, user *types.User, fetchedAt time.Time) *bridgev2.UserInfo {
	if !hasXChatUserDisplayInfo(user) {
		return nil
	}
	if tc.connector != nil && tc.connector.br != nil {
		if ghost, err := tc.connector.br.GetExistingGhostByID(ctx, MakeUserID(userID)); err == nil && ghost != nil {
			if lastSync := tc.ghostLastSync(ghost); !lastSync.IsZero() && (fetchedAt.IsZero() || fetchedAt.Before(lastSync)) {
				return nil
			}
		}
	}
	return tc.connector.wrapUserInfoWithSyncTime(tc.client, user, fetchedAt)
}

func makeAvatar(cli *twittermeow.Client, avatarURL string) *bridgev2.Avatar {
	if strings.HasPrefix(avatarURL, "http://") && twittermeow.IsPublicCDNURL(avatarURL) {
		avatarURL = "https://" + strings.TrimPrefix(avatarURL, "http://")
	}
	return &bridgev2.Avatar{
		ID: networkid.AvatarID(avatarURL),
		Get: func(ctx context.Context) ([]byte, error) {
			resp, err := downloadFile(ctx, cli, avatarURL)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			return readAvatar(resp.Body)
		},
		Remove: avatarURL == "",
	}
}

const maxAvatarSize = 10 * 1024 * 1024

var errAvatarTooLarge = errors.New("avatar is larger than 10 MiB")

func readAvatar(body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxAvatarSize+1))
	if err != nil {
		return nil, err
	} else if len(data) > maxAvatarSize {
		return nil, errAvatarTooLarge
	}
	return data, nil
}

// getTrustedChatInfo returns a ChatInfo with MessageRequest: false for a conversation that became trusted.
func (tc *TwitterClient) getTrustedChatInfo(ctx context.Context, conversationID string) *bridgev2.ChatInfo {
	log := zerolog.Ctx(ctx)

	// Try to fetch conversation data via XChat API first
	item, users, err := tc.fetchConversationData(ctx, conversationID)
	if err == nil && item != nil {
		log.Debug().
			Str("conversation_id", conversationID).
			Int("participants_count", len(item.ConversationDetail.ParticipantsResults)).
			Int("users_count", len(users)).
			Msg("getTrustedChatInfo fetched conversation data via XChat API")

		// If XChat API returns empty participants, fall back to building from conversation ID
		if len(item.ConversationDetail.ParticipantsResults) == 0 {
			log.Warn().
				Str("conversation_id", conversationID).
				Msg("XChat API returned empty participants, falling back to conversation ID parsing")
		} else {
			conv := tc.xchatItemToConversation(ctx, item, users)
			if conv != nil {
				// Override Trusted to true since this conversation was just accepted
				conv.Trusted = true
				return tc.xchatItemToChatInfo(ctx, item, users, conv)
			}
			log.Warn().
				Str("conversation_id", conversationID).
				Msg("xchatItemToConversation returned nil")
		}
	}

	log.Debug().
		Str("conversation_id", conversationID).
		Err(err).
		Bool("item_nil", item == nil).
		Msg("Could not fetch conversation data via XChat API for trust event, building from conversation ID")

	// XChat API failed or returned empty participants - build ChatInfo from conversation ID and user cache
	// This ensures we still have member info even if the conversation hasn't fully migrated to XChat
	return tc.buildChatInfoFromConversationID(ctx, conversationID)
}

// buildChatInfoFromConversationID builds a ChatInfo from a conversation ID by parsing user IDs
// and fetching user info from the cache. This is used as a fallback when XChat API fails.
func (tc *TwitterClient) buildChatInfoFromConversationID(ctx context.Context, conversationID string) *bridgev2.ChatInfo {
	log := zerolog.Ctx(ctx)

	normalizedConversationID, parts, ok := parseDMParticipantIDs(conversationID)
	if !ok {
		// Group chats use format "g[snowflake]".
		if strings.HasPrefix(normalizedConversationID, "g") {
			// Group chat - we can't easily determine members from the conversation ID.
			log.Debug().
				Str("conversation_id", normalizedConversationID).
				Msg("Group chat trust event - returning minimal ChatInfo")
		} else {
			log.Warn().
				Str("conversation_id", normalizedConversationID).
				Msg("Could not parse 1:1 conversation ID - returning minimal ChatInfo")
		}
		return &bridgev2.ChatInfo{}
	}

	log.Debug().
		Str("conversation_id", normalizedConversationID).
		Int("member_count", len(parts)).
		Msg("Built ChatInfo from conversation ID for trust event")

	info := &bridgev2.ChatInfo{
		Members: tc.buildChatMembersFromUserIDs(ctx, normalizedConversationID, parts, nil),
		Type:    ptr.Ptr(database.RoomTypeDM),
	}
	tc.applySelfDMNameAndAvatar(ctx, normalizedConversationID, info, nil, nil)
	return info
}

// makeGroupAvatar downloads and attempts to decrypt a group avatar using the conversation key.
// If decryption fails or no key is found, it falls back to returning the raw bytes.
func (tc *TwitterClient) makeGroupAvatar(conversationID, avatarURL, keyVersion string) *bridgev2.Avatar {
	if avatarURL == "" {
		return &bridgev2.Avatar{Remove: true}
	}

	return &bridgev2.Avatar{
		ID: networkid.AvatarID(avatarURL),
		Get: func(ctx context.Context) ([]byte, error) {
			log := zerolog.Ctx(ctx).With().Str("conversation_id", conversationID).Str("url", avatarURL).Logger()

			if twittermeow.IsPublicCDNURL(avatarURL) {
				resp, err := downloadFile(ctx, tc.client, avatarURL)
				if err != nil {
					log.Warn().Err(err).Msg("Failed to download group avatar")
					return nil, err
				}
				defer resp.Body.Close()
				return readAvatar(resp.Body)
			}

			resp, err := tc.client.FetchRaw(ctx, avatarURL)
			if err != nil {
				log.Warn().Err(err).Msg("Failed to download group avatar")
				return nil, err
			}
			defer func() {
				_ = resp.Body.Close()
			}()

			var convKey *crypto.ConversationKey
			if km := tc.client.GetKeyManager(); keyVersion != "" && km != nil {
				convKey, _ = km.GetConversationKey(ctx, conversationID, keyVersion)
			}
			if convKey == nil || len(convKey.Key) == 0 {
				convKey = tc.getLatestConversationKey(ctx, conversationID)
			}
			if convKey == nil || len(convKey.Key) == 0 {
				log.Warn().Msg("No conversation key available for group avatar; returning raw bytes")
				return readAvatar(resp.Body)
			}

			var buf bytes.Buffer
			_, err = crypto.SecretstreamDecrypt(io.LimitReader(resp.Body, maxAvatarSize), convKey.Key, &buf)
			if err != nil {
				log.Warn().Err(err).
					Str("key_version", convKey.KeyVersion).
					Str("event_key_version", keyVersion).
					Msg("Failed to decrypt group avatar")
				return nil, fmt.Errorf("failed to decrypt group avatar: %w", err)
			}
			log.Debug().Msg("Successfully decrypted group avatar")
			return buf.Bytes(), nil
		},
		Remove: false,
	}
}

// getOrFetchChatInfoForPolling gets ChatInfo for a conversation, trying multiple sources:
// 1. From the polling inbox data (if conversation is present)
// 2. By fetching via REST API FetchConversationContext
// 3. By building minimal info from conversation ID (for 1:1 DMs)
func (tc *TwitterClient) getOrFetchChatInfoForPolling(ctx context.Context, conversationID string, inbox *response.TwitterInboxData) *bridgev2.ChatInfo {
	log := zerolog.Ctx(ctx).With().
		Str("conversation_id", conversationID).
		Str("handler", "polling").
		Logger()

	// Try 1: Get from inbox if present
	if inbox != nil {
		if conv := inbox.GetConversationByID(conversationID); conv != nil {
			log.Debug().Msg("Found conversation in polling inbox")
			chatInfo := tc.conversationToChatInfo(ctx, conv, inbox)
			isDM, complete, memberCount, missingUserInfo := tc.getDMChatInfoCompleteness(ctx, chatInfo)
			if complete {
				return chatInfo
			}
			log.Info().
				Bool("is_dm", isDM).
				Int("member_count", memberCount).
				Int("missing_userinfo", missingUserInfo).
				Msg("Polling inbox chat info incomplete, falling back to REST fetch")
		}
	}

	// Try 2: Fetch via REST API
	log.Debug().Msg("Fetching conversation via REST API")
	restConvID := ConvertConversationIDToRESTAPI(conversationID)
	reqQuery := payload.DMRequestQuery{}.Default()
	resp, err := tc.client.FetchConversationContext(ctx, restConvID, &reqQuery, payload.CONTEXT_FETCH_DM_CONVERSATION)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to fetch conversation via REST API")
	} else if resp.ConversationTimeline != nil {
		// Cache users from the fetched data
		if resp.ConversationTimeline.Users != nil {
			fetchedAt := time.Now()
			tc.userCacheLock.Lock()
			for userID, user := range resp.ConversationTimeline.Users {
				tc.mergeUserCacheLocked(userID, user, fetchedAt, true)
			}
			tc.userCacheLock.Unlock()
		}

		// Try to get conversation from fetched data
		if conv := resp.ConversationTimeline.GetConversationByID(restConvID); conv != nil {
			log.Debug().Msg("Got conversation from REST API fetch")
			chatInfo := tc.conversationToChatInfo(ctx, conv, resp.ConversationTimeline)
			isDM, complete, memberCount, missingUserInfo := tc.getDMChatInfoCompleteness(ctx, chatInfo)
			if complete {
				return chatInfo
			}
			log.Warn().
				Bool("is_dm", isDM).
				Int("member_count", memberCount).
				Int("missing_userinfo", missingUserInfo).
				Msg("REST chat info incomplete, falling back to minimal conversation-ID chat info")
		}
		log.Warn().Msg("REST API returned data but conversation not found in response")
	}

	// Try 3: Build minimal ChatInfo from conversation ID (works for 1:1 DMs)
	// For group chats, we can't determine members from the ID alone, so return nil
	if strings.HasPrefix(conversationID, "g") {
		log.Warn().Msg("Cannot build ChatInfo for group chat without conversation data")
		return nil
	}
	log.Debug().Msg("Building minimal ChatInfo from conversation ID")
	return tc.buildChatInfoFromConversationID(ctx, conversationID)
}
