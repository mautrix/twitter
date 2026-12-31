package connector

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

var _ bridgev2.ProfileUpdatingNetworkAPI = (*TwitterClient)(nil)

// maxProfileImageSize is the largest image X's media upload takes.
const maxProfileImageSize = 5 * 1024 * 1024

var (
	ErrProfileAvatarRemoval = bridgev2.RespError(mautrix.MInvalidParam.WithMessage("X can't remove a profile picture, only replace it"))
	ErrProfileImageType     = bridgev2.RespError(mautrix.MInvalidParam.WithMessage("X profile pictures must be JPEG, PNG or GIF images"))
	ErrProfileImageTooLarge = bridgev2.RespError(mautrix.MInvalidParam.WithMessage("X profile pictures can be at most 5 MB"))
	ErrProfileNameEmpty     = bridgev2.RespError(mautrix.MInvalidParam.WithMessage("X display names can't be empty"))
	ErrProfileNameTooLong   = bridgev2.RespError(mautrix.MInvalidParam.WithMessage(fmt.Sprintf("X display names can be at most %d characters", twittermeow.MaxProfileNameLength)))
)

// downloadProfileAvatar fetches the Matrix media the user wants as their X
// profile picture. Replaced in tests.
var downloadProfileAvatar = func(ctx context.Context, tc *TwitterClient, uri id.ContentURIString) ([]byte, error) {
	return tc.connector.br.Bot.DownloadMedia(ctx, uri, nil)
}

// UpdateProfile changes the logged-in user's own X profile picture and/or
// display name. Everything is checked before anything is sent to X.
func (tc *TwitterClient) UpdateProfile(ctx context.Context, params *bridgev2.ProfileUpdateParams) error {
	var name string
	if params.Name != nil {
		var err error
		if name, err = normalizeProfileName(*params.Name); err != nil {
			return err
		}
	}
	var avatar []byte
	var mimeType string
	if params.Avatar != nil {
		if *params.Avatar == "" {
			return ErrProfileAvatarRemoval
		}
		var err error
		avatar, err = downloadProfileAvatar(ctx, tc, *params.Avatar)
		if err != nil {
			return bridgev2.RespError(mautrix.MUnknown.WithMessage("Failed to download the avatar from Matrix")).WithInternalError(err)
		}
		if mimeType, err = profileImageType(avatar); err != nil {
			return err
		}
	}

	var updated *types.User
	if avatar != nil {
		uploaded, err := tc.client.UploadMedia(ctx, &payload.UploadMediaQuery{MediaType: mimeType}, avatar)
		if err != nil {
			return profileUpdateError(err)
		}
		if updated, err = tc.client.UpdateProfileImage(ctx, uploaded.MediaIDString); err != nil {
			return profileUpdateError(err)
		}
	}
	if params.Name != nil {
		var err error
		if updated, err = tc.client.UpdateProfileName(ctx, name); err != nil {
			return profileUpdateError(err)
		}
	}
	tc.applyOwnProfileUpdate(ctx, updated)
	return nil
}

func normalizeProfileName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", ErrProfileNameEmpty
	} else if utf8.RuneCountInString(name) > twittermeow.MaxProfileNameLength {
		return "", ErrProfileNameTooLong
	}
	return name, nil
}

func profileImageType(data []byte) (string, error) {
	if len(data) > maxProfileImageSize {
		return "", ErrProfileImageTooLarge
	}
	switch mimeType := http.DetectContentType(data); mimeType {
	case "image/jpeg", "image/png", "image/gif":
		return mimeType, nil
	default:
		return "", ErrProfileImageType
	}
}

func profileUpdateError(err error) error {
	var twitterErrs *twittermeow.TwitterErrors
	switch {
	case errors.Is(err, twittermeow.ErrRatelimitExceeded),
		errors.As(err, &twitterErrs) && twitterErrs.StatusCode == http.StatusTooManyRequests:
		return bridgev2.RespError(mautrix.MLimitExceeded.WithMessage("X is rate limiting profile changes, try again later").WithStatus(http.StatusBadRequest)).WithInternalError(err)
	case twittermeow.IsAuthError(err):
		return bridgev2.RespError(mautrix.MForbidden.WithMessage("Your X session is no longer valid, or the account is locked")).WithInternalError(err)
	case twitterErrs != nil && twitterErrs.StatusCode >= 400 && twitterErrs.StatusCode < 500:
		return bridgev2.RespError(mautrix.MUnknown.WithMessage("X rejected the profile change: " + twitterErrs.Error()).WithStatus(http.StatusBadRequest)).WithInternalError(err)
	default:
		return bridgev2.RespError(mautrix.MUnknown.WithMessage("Failed to update the X profile").WithStatus(http.StatusInternalServerError)).WithInternalError(err)
	}
}

// applyOwnProfileUpdate puts the user X returned into the cache, the own
// ghost and the login's remote profile, so the change shows up before the
// next sync.
func (tc *TwitterClient) applyOwnProfileUpdate(ctx context.Context, user *types.User) {
	selfID := tc.client.GetCurrentUserID()
	if user == nil || selfID == "" || user.IDStr != selfID {
		return
	}
	tc.userCacheLock.Lock()
	merged := *user
	if existing := tc.userCache[selfID]; existing != nil {
		merged = *existing
		if user.Name != "" {
			merged.Name = user.Name
		}
		if user.ScreenName != "" {
			merged.ScreenName = user.ScreenName
		}
		if user.ProfileImageURLHTTPS != "" {
			merged.ProfileImageURL = user.ProfileImageURL
			merged.ProfileImageURLHTTPS = user.ProfileImageURLHTTPS
		}
	}
	tc.userCache[selfID] = &merged
	tc.userCacheLock.Unlock()

	if tc.connector == nil || tc.connector.br == nil || tc.userLogin == nil {
		return
	}
	remoteProfile := tc.makeXChatRemoteProfile(ctx, &merged)
	tc.userLogin.RemoteName = remoteProfile.Username
	tc.userLogin.RemoteProfile = *remoteProfile
	if err := tc.userLogin.Save(ctx); err != nil {
		zerolog.Ctx(ctx).Err(err).Msg("Failed to save login after X profile update")
	}
}
