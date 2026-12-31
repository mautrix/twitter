package connector

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/id"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
	twitCookies "go.mau.fi/mautrix-twitter/pkg/twittermeow/cookies"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/endpoints"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

func testProfilePNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(1, 1, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode() error = %v", err)
	}
	return buf.Bytes()
}

type profileTestRequest struct {
	method, url string
	form        url.Values
}

// newProfileTestTwitterClient returns a client whose X traffic goes to a
// fake that answers with the documented v1.1 shapes, and the requests it saw.
func newProfileTestTwitterClient(t *testing.T, avatar []byte, status map[string]int) (*TwitterClient, *[]profileTestRequest) {
	t.Helper()
	orig := downloadProfileAvatar
	t.Cleanup(func() { downloadProfileAvatar = orig })
	downloadProfileAvatar = func(_ context.Context, _ *TwitterClient, uri id.ContentURIString) ([]byte, error) {
		if uri != "mxc://example.com/avatar" {
			return nil, errors.New("unknown mxc")
		}
		return avatar, nil
	}

	var requests []profileTestRequest
	client := twittermeow.NewClient(twitCookies.NewCookiesFromString("ct0=csrf; auth_token=token"), nil, zerolog.Nop())
	client.SetCurrentUserID("42")
	client.HTTP = &http.Client{Transport: connectorRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		var form url.Values
		if strings.HasPrefix(req.Header.Get("content-type"), "application/x-www-form-urlencoded") {
			body, _ := io.ReadAll(req.Body)
			form, _ = url.ParseQuery(string(body))
		}
		key := req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
		if req.URL.Host == "upload.x.com" {
			key += "?" + req.URL.Query().Get("command")
		}
		requests = append(requests, profileTestRequest{method: req.Method, url: key, form: form})
		code := http.StatusOK
		if c, ok := status[key]; ok {
			code = c
		}
		var body string
		switch {
		case code >= 400:
			body = `{"errors":[{"code":131,"message":"Internal error"}]}`
		case key == endpoints.UPLOAD_MEDIA_URL+"?INIT":
			body = `{"media_id":555,"media_id_string":"555","expires_after_secs":86400}`
		case key == endpoints.UPLOAD_MEDIA_URL+"?APPEND":
			code, body = http.StatusNoContent, ""
		case key == endpoints.UPLOAD_MEDIA_URL+"?FINALIZE":
			body = `{"media_id":555,"media_id_string":"555","size":100,"image":{"image_type":"image/png","w":4,"h":4}}`
		case key == endpoints.UPDATE_PROFILE_IMAGE_URL, key == endpoints.UPDATE_PROFILE_URL:
			body = `{"id":42,"id_str":"42","name":"New Name","screen_name":"someone",` +
				`"profile_image_url_https":"https://pbs.twimg.com/profile_images/1/new_normal.png"}`
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		return &http.Response{
			StatusCode: code,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}
	tc := &TwitterClient{
		client:    client,
		userCache: map[string]*types.User{"42": {IDStr: "42", Name: "Old Name", ScreenName: "someone", ProfileImageURLHTTPS: "https://pbs.twimg.com/old.png"}},
	}
	return tc, &requests
}

func ptrTo[T any](v T) *T { return &v }

func TestUpdateProfileAvatarUploadsThenSetsImage(t *testing.T) {
	tc, requests := newProfileTestTwitterClient(t, testProfilePNG(t), nil)
	err := tc.UpdateProfile(context.Background(), &bridgev2.ProfileUpdateParams{
		Avatar: ptrTo(id.ContentURIString("mxc://example.com/avatar")),
	})
	if err != nil {
		t.Fatalf("UpdateProfile() error = %v", err)
	}
	var got []string
	for _, r := range *requests {
		got = append(got, r.url)
	}
	want := []string{
		endpoints.UPLOAD_MEDIA_URL + "?INIT",
		endpoints.UPLOAD_MEDIA_URL + "?APPEND",
		endpoints.UPLOAD_MEDIA_URL + "?FINALIZE",
		endpoints.UPDATE_PROFILE_IMAGE_URL,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if mediaID := (*requests)[3].form.Get("media_id"); mediaID != "555" {
		t.Errorf("media_id = %q, want 555", mediaID)
	}
	if got := tc.userCache["42"].ProfileImageURLHTTPS; got != "https://pbs.twimg.com/profile_images/1/new_normal.png" {
		t.Errorf("cached avatar = %q", got)
	}
	if got := tc.userCache["42"].ScreenName; got != "someone" {
		t.Errorf("cached screen name = %q", got)
	}
}

func TestUpdateProfileName(t *testing.T) {
	tc, requests := newProfileTestTwitterClient(t, nil, nil)
	err := tc.UpdateProfile(context.Background(), &bridgev2.ProfileUpdateParams{Name: ptrTo("  New Name  ")})
	if err != nil {
		t.Fatalf("UpdateProfile() error = %v", err)
	}
	if len(*requests) != 1 || (*requests)[0].url != endpoints.UPDATE_PROFILE_URL {
		t.Fatalf("requests = %+v", *requests)
	}
	if name := (*requests)[0].form.Get("name"); name != "New Name" {
		t.Errorf("name = %q, want trimmed", name)
	}
	if got := tc.userCache["42"].Name; got != "New Name" {
		t.Errorf("cached name = %q", got)
	}
}

func TestUpdateProfileRejectsBeforeSending(t *testing.T) {
	tests := []struct {
		name   string
		avatar []byte
		params bridgev2.ProfileUpdateParams
		want   error
	}{
		{"remove avatar", nil, bridgev2.ProfileUpdateParams{Avatar: ptrTo(id.ContentURIString(""))}, ErrProfileAvatarRemoval},
		{"not an image", []byte("hello, this is text"), bridgev2.ProfileUpdateParams{Avatar: ptrTo(id.ContentURIString("mxc://example.com/avatar"))}, ErrProfileImageType},
		{"too large", append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, maxProfileImageSize)...), bridgev2.ProfileUpdateParams{Avatar: ptrTo(id.ContentURIString("mxc://example.com/avatar"))}, ErrProfileImageTooLarge},
		{"empty name", nil, bridgev2.ProfileUpdateParams{Name: ptrTo("   ")}, ErrProfileNameEmpty},
		{"long name", nil, bridgev2.ProfileUpdateParams{Name: ptrTo(strings.Repeat("ä", twittermeow.MaxProfileNameLength+1))}, ErrProfileNameTooLong},
		{"bad name with good avatar", testProfilePNG(t), bridgev2.ProfileUpdateParams{
			Avatar: ptrTo(id.ContentURIString("mxc://example.com/avatar")),
			Name:   ptrTo(""),
		}, ErrProfileNameEmpty},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tc, requests := newProfileTestTwitterClient(t, tt.avatar, nil)
			err := tc.UpdateProfile(context.Background(), &tt.params)
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
			if len(*requests) != 0 {
				t.Errorf("sent %d requests to X, want none", len(*requests))
			}
		})
	}
}

func TestUpdateProfileNameAtLimit(t *testing.T) {
	if _, err := normalizeProfileName(strings.Repeat("ä", twittermeow.MaxProfileNameLength)); err != nil {
		t.Errorf("normalizeProfileName(50 runes) error = %v", err)
	}
}

func TestUpdateProfileMapsXErrors(t *testing.T) {
	tests := []struct {
		status int
		want   mautrix.RespError
		code   int
	}{
		{http.StatusTooManyRequests, mautrix.MLimitExceeded, http.StatusBadRequest},
		{http.StatusServiceUnavailable, mautrix.MUnknown, http.StatusInternalServerError},
		{http.StatusBadRequest, mautrix.MUnknown, http.StatusBadRequest},
		{http.StatusForbidden, mautrix.MUnknown, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			tc, _ := newProfileTestTwitterClient(t, nil, map[string]int{endpoints.UPDATE_PROFILE_URL: tt.status})
			err := tc.UpdateProfile(context.Background(), &bridgev2.ProfileUpdateParams{Name: ptrTo("New Name")})
			var respErr bridgev2.RespError
			if !errors.As(err, &respErr) {
				t.Fatalf("error = %#v, want RespError", err)
			}
			if respErr.ErrCode != tt.want.ErrCode || respErr.StatusCode != tt.code {
				t.Errorf("error = %s %d, want %s %d", respErr.ErrCode, respErr.StatusCode, tt.want.ErrCode, tt.code)
			}
			if got := tc.userCache["42"].Name; got != "Old Name" {
				t.Errorf("cached name changed to %q after a failure", got)
			}
		})
	}
}

func TestCapabilitiesAdvertiseProfileUpdate(t *testing.T) {
	if !(&TwitterConnector{}).GetCapabilities().Provisioning.ProfileUpdate {
		t.Error("Provisioning.ProfileUpdate = false")
	}
}
