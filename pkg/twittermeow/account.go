package twittermeow

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/endpoints"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

type CurrentUserProfile struct {
	ID         string
	ScreenName string
	Name       string
	AvatarURL  string
}

func (c *Client) Login(ctx context.Context) error {
	err := c.loadPage(ctx, endpoints.BASE_LOGIN_URL, false)
	if err != nil {
		return err
	}
	return nil
}

func (c *Client) GetCurrentUserProfile(ctx context.Context) (CurrentUserProfile, error) {
	currentUserID := strings.TrimSpace(c.GetCurrentUserID())
	if currentUserID == "" {
		return CurrentUserProfile{}, fmt.Errorf("current user ID is empty")
	}

	resp, err := c.GetUsersByIdsForXChat(ctx, payload.NewGetUsersByIdsForXChatVariables([]string{currentUserID}))
	if err != nil {
		return CurrentUserProfile{}, err
	}
	if len(resp.Data.GetMemberResults.Results) != 1 {
		return CurrentUserProfile{}, fmt.Errorf("expected 1 user result for %s, got %d", currentUserID, len(resp.Data.GetMemberResults.Results))
	}

	result := resp.Data.GetMemberResults.Results[0]
	if result.MemberResults == nil || result.MemberResults.Result == nil || result.MemberResults.Result.Core == nil {
		return CurrentUserProfile{}, fmt.Errorf("GetUsersByIdsForXChat returned no user for %s", currentUserID)
	}

	resultUserID := result.MemberResults.RestID
	if resultUserID == "" {
		resultUserID = result.MemberResults.Result.RestID
	}
	if resultUserID != "" && resultUserID != currentUserID {
		return CurrentUserProfile{}, fmt.Errorf("GetUsersByIdsForXChat returned user %s for %s", resultUserID, currentUserID)
	}

	profile := CurrentUserProfile{
		ID:         currentUserID,
		ScreenName: strings.TrimSpace(result.MemberResults.Result.Core.ScreenName),
		Name:       strings.TrimSpace(result.MemberResults.Result.Core.Name),
	}
	if resultUserID != "" {
		profile.ID = resultUserID
	}
	if result.MemberResults.Result.Avatar != nil {
		profile.AvatarURL = strings.TrimSpace(result.MemberResults.Result.Avatar.ImageURL)
	}

	return profile, nil
}

func (c *Client) GetDMPermissions(ctx context.Context, params payload.GetDMPermissionsQuery) (*response.GetDMPermissionsResponse, error) {
	encodedQuery, err := params.Encode()
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("%s?%s", endpoints.DM_PERMISSIONS_URL, string(encodedQuery))
	apiRequestOpts := apiRequestOpts{
		URL:            url,
		Method:         http.MethodGet,
		WithClientUUID: true,
	}
	_, respBody, err := c.makeAPIRequest(ctx, apiRequestOpts)
	if err != nil {
		return nil, err
	}

	data := response.GetDMPermissionsResponse{}
	return &data, json.Unmarshal(respBody, &data)
}

func (c *Client) SetUserDMBlocked(ctx context.Context, userID string, blocked bool) error {
	reqURL, field := endpoints.DM_UNBLOCK_MUTATION_URL, "user_dm_unblock"
	if blocked {
		reqURL, field = endpoints.DM_BLOCK_MUTATION_URL, "user_dm_block"
	}
	body, err := (&payload.GraphQLPayload{
		Variables: map[string][]string{"recipient_ids": {userID}},
	}).Encode()
	if err != nil {
		return err
	}
	_, respBody, err := c.makeAPIRequest(ctx, apiRequestOpts{
		URL:            reqURL,
		Method:         http.MethodPost,
		Idempotent:     true,
		WithClientUUID: true,
		Origin:         endpoints.BASE_URL,
		Body:           body,
		ContentType:    types.ContentTypeJSON,
	})
	if err != nil {
		return err
	}
	var resp struct {
		Data map[string]*struct {
			ErrorCode string `json:"error_code"`
		} `json:"data"`
		Errors []response.XChatGraphQLError `json:"errors"`
	}
	if err = json.Unmarshal(respBody, &resp); err != nil {
		return err
	} else if len(resp.Errors) > 0 {
		return fmt.Errorf("%s returned GraphQL errors: %w", field, resp.Errors[0])
	} else if resp.Data[field] == nil {
		return fmt.Errorf("missing %s in response", field)
	} else if resp.Data[field].ErrorCode != "" {
		return fmt.Errorf("%s failed: %s", field, resp.Data[field].ErrorCode)
	}
	return nil
}

type WebPushConfig struct {
	Endpoint string
	P256DH   []byte
	Auth     []byte

	Settings *payload.PushNotificationSettings
}

type PushNotificationConfigAction int

const (
	PushRegister PushNotificationConfigAction = iota
	PushUnregister
	PushCheckin
	PushSave
)

func (c *Client) SetPushNotificationConfig(ctx context.Context, action PushNotificationConfigAction, config WebPushConfig) error {
	var url string
	switch action {
	case PushRegister:
		url = endpoints.NOTIFICATION_LOGIN_URL
	case PushUnregister:
		url = endpoints.NOTIFICATION_LOGOUT_URL
	case PushCheckin:
		url = endpoints.NOTIFICATION_CHECKIN_URL
	case PushSave:
		url = endpoints.NOTIFICATION_SAVE_URL
	default:
		return fmt.Errorf("unknown push notification setting: %d", action)
	}

	webPushPayload := payload.WebPushConfigPayload{
		Env:             3,
		ProtocolVersion: 1,

		Locale:    "en",
		OSVersion: UDID,
		UDID:      UDID,

		Token:  config.Endpoint,
		P256DH: base64.RawURLEncoding.EncodeToString(config.P256DH),
		Auth:   base64.RawURLEncoding.EncodeToString(config.Auth),

		Settings: config.Settings,
	}

	var wrappedPayload any
	if action != PushUnregister {
		wrappedPayload = &payload.PushConfigPayloadWrapper{
			PushDeviceInfo: &webPushPayload,
		}
	} else {
		wrappedPayload = &webPushPayload
	}

	encodedBody, err := json.Marshal(wrappedPayload)
	if err != nil {
		return err
	}

	apiRequestOpts := apiRequestOpts{
		URL:            url,
		Method:         http.MethodPost,
		Idempotent:     true,
		WithClientUUID: true,
		Referer:        endpoints.BASE_NOTIFICATION_SETTINGS_URL,
		Origin:         endpoints.BASE_URL,
		Body:           encodedBody,
		ContentType:    types.ContentTypeJSON,
	}
	_, _, err = c.makeAPIRequest(ctx, apiRequestOpts)
	return err
}

func (c *Client) GenerateXChatToken(ctx context.Context) (*response.XChatGetAuthTokenResponse, error) {
	payload := (&payload.GenerateXChatTokenMutationPayload{}).Default()

	// derive the sha256 hash from the endpoint path segment
	u, err := url.Parse(endpoints.GENERATE_XCHAT_TOKEN_MUTATION_URL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse xchat token endpoint: %w", err)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 3 {
		return nil, fmt.Errorf("unexpected xchat token endpoint path: %s", u.Path)
	}
	payload.Extensions.PersistedQuery.Sha256Hash = parts[len(parts)-2]

	encodedBody, err := json.Marshal(payload)

	if err != nil {
		return nil, err
	}

	apiRequestOpts := apiRequestOpts{
		URL:            endpoints.GENERATE_XCHAT_TOKEN_MUTATION_URL,
		Method:         http.MethodPost,
		Idempotent:     true,
		WithClientUUID: true,
		Origin:         endpoints.BASE_URL,
		ContentType:    types.ContentTypeJSON,
		Body:           encodedBody,
	}
	_, respBody, err := c.makeAPIRequest(ctx, apiRequestOpts)
	if err != nil {
		return nil, err
	}

	var out response.XChatGetAuthTokenResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, err
	}
	if len(out.Errors) > 0 {
		return nil, fmt.Errorf("GenerateXChatToken returned %d GraphQL errors", len(out.Errors))
	}
	return &out, nil
}
