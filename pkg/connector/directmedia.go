package connector

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/mediaproxy"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
)

var _ bridgev2.DirectMediableNetwork = (*TwitterConnector)(nil)

func (tc *TwitterConnector) SetUseDirectMedia() {
	tc.directMedia = true
}

func (tc *TwitterConnector) Download(ctx context.Context, mediaID networkid.MediaID, params map[string]string) (mediaproxy.GetMediaResponse, error) {
	parsed, err := ParseMediaID(mediaID)
	if err != nil {
		return nil, err
	}

	switch info := parsed.(type) {
	case *MediaInfo:
		return tc.downloadLegacyMedia(ctx, info)
	case *EncryptedMediaInfo:
		return tc.downloadEncryptedMedia(ctx, info)
	default:
		return nil, fmt.Errorf("unknown media info type: %T", parsed)
	}
}

// downloadLegacyMedia downloads non-encrypted media directly from Twitter's servers.
func (tc *TwitterConnector) downloadLegacyMedia(ctx context.Context, info *MediaInfo) (mediaproxy.GetMediaResponse, error) {
	zerolog.Ctx(ctx).Trace().Any("mediaInfo", info).Msg("download legacy direct media")
	ul := tc.br.GetCachedUserLoginByID(info.UserID)
	if ul == nil || !ul.Client.IsLoggedIn() {
		return nil, fmt.Errorf("no logged in user found")
	}
	client := ul.Client.(*TwitterClient)
	resp, err := downloadFile(ctx, client.client, info.URL)
	if err != nil {
		return nil, err
	}
	return &mediaproxy.GetMediaResponseData{
		Reader:        resp.Body,
		ContentType:   resp.Header.Get("content-type"),
		ContentLength: resp.ContentLength,
	}, nil
}

// downloadEncryptedMedia downloads and decrypts encrypted XChat media.
func (tc *TwitterConnector) downloadEncryptedMedia(ctx context.Context, info *EncryptedMediaInfo) (mediaproxy.GetMediaResponse, error) {
	log := zerolog.Ctx(ctx)
	log.Trace().
		Str("conversation_id", info.ConversationID).
		Str("media_hash_key", info.MediaHashKey).
		Str("key_version", info.KeyVersion).
		Msg("download encrypted direct media")

	ul := tc.br.GetCachedUserLoginByID(info.UserID)
	if ul == nil || !ul.Client.IsLoggedIn() {
		return nil, fmt.Errorf("no logged in user found")
	}
	client := ul.Client.(*TwitterClient)

	return &mediaproxy.GetMediaResponseFile{
		Callback: func(w *os.File) (*mediaproxy.FileMeta, error) {
			_, err := client.client.DownloadXChatMedia(ctx, info.ConversationID, info.MediaHashKey, info.KeyVersion, info.KeyInfo, w)
			if err != nil {
				if errors.Is(err, twittermeow.ErrXChatMediaNotFound) {
					return nil, mautrix.MNotFound.WithMessage("Media not found")
				}
				return nil, fmt.Errorf("download and decrypt XChat media: %w", err)
			}
			return &mediaproxy.FileMeta{}, nil
		},
	}, nil
}
