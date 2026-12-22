package twittermeow

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/endpoints"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

// MaxProfileNameLength is the longest display name X accepts.
const MaxProfileNameLength = 50

// UpdateProfileImage sets the logged-in user's profile picture to an image
// previously uploaded through UploadMedia, and returns the updated user.
func (c *Client) UpdateProfileImage(ctx context.Context, mediaID string) (*types.User, error) {
	if mediaID == "" {
		return nil, fmt.Errorf("media ID is empty")
	}
	return c.postAccountForm(ctx, endpoints.UPDATE_PROFILE_IMAGE_URL, url.Values{
		"media_id":    {mediaID},
		"skip_status": {"1"},
		"return_user": {"true"},
	})
}

// UpdateProfileName sets the logged-in user's display name, and returns the
// updated user. Only the name is sent: X leaves every profile field that is
// not in the request unchanged, so bio, location and website stay as they are.
func (c *Client) UpdateProfileName(ctx context.Context, name string) (*types.User, error) {
	if name == "" {
		return nil, fmt.Errorf("name is empty")
	}
	return c.postAccountForm(ctx, endpoints.UPDATE_PROFILE_URL, url.Values{
		"name":        {name},
		"skip_status": {"1"},
	})
}

func (c *Client) postAccountForm(ctx context.Context, endpoint string, form url.Values) (*types.User, error) {
	// makeAPIRequest turns every status >= 300 into an error (*TwitterErrors
	// when X sends its usual error body), and doesn't retry non-idempotent POSTs.
	_, respBody, err := c.makeAPIRequest(ctx, apiRequestOpts{
		URL:         endpoint,
		Method:      http.MethodPost,
		Body:        []byte(form.Encode()),
		Referer:     endpoints.BASE_SETTINGS_PROFILE_URL,
		Origin:      endpoints.BASE_URL,
		ContentType: types.ContentTypeForm,
	})
	if err != nil {
		return nil, err
	}
	var user types.User
	if len(respBody) > 0 {
		if err = json.Unmarshal(respBody, &user); err != nil {
			return nil, fmt.Errorf("failed to parse updated profile: %w", err)
		}
	}
	return &user, nil
}
