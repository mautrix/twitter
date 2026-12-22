package twittermeow

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/cookies"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/endpoints"
)

// Response shape of POST 1.1/account/update_profile_image.json and
// update_profile.json: the v1.1 user object (trimmed).
const testUpdatedUserJSON = `{"id":42,"id_str":"42","name":"New Name","screen_name":"someone",` +
	`"profile_image_url":"http://pbs.twimg.com/profile_images/1/new_normal.png",` +
	`"profile_image_url_https":"https://pbs.twimg.com/profile_images/1/new_normal.png"}`

func newProfileTestClient(t *testing.T, handler func(req *http.Request, form url.Values) *http.Response) *Client {
	t.Helper()
	client := NewClient(cookies.NewCookiesFromString("ct0=csrf; auth_token=token; twid=u%3D42"), nil, zerolog.Nop())
	client.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var form url.Values
		if req.Body != nil && strings.HasPrefix(req.Header.Get("content-type"), "application/x-www-form-urlencoded") {
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatalf("ReadAll(request body) error = %v", err)
			}
			if form, err = url.ParseQuery(string(body)); err != nil {
				t.Fatalf("ParseQuery(request body) error = %v", err)
			}
		}
		resp := handler(req, form)
		resp.Request = req
		return resp, nil
	})}
	return client
}

func profileTestResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestUpdateProfileImageRequestShape(t *testing.T) {
	calls := 0
	client := newProfileTestClient(t, func(req *http.Request, form url.Values) *http.Response {
		calls++
		if req.Method != http.MethodPost || req.URL.String() != endpoints.UPDATE_PROFILE_IMAGE_URL {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		if got := req.Header.Get("x-csrf-token"); got != "csrf" {
			t.Errorf("x-csrf-token = %q, want csrf", got)
		}
		if req.Header.Get("x-client-transaction-id") == "" {
			t.Error("x-client-transaction-id is missing")
		}
		want := url.Values{"media_id": {"1234"}, "skip_status": {"1"}, "return_user": {"true"}}
		if form.Encode() != want.Encode() {
			t.Errorf("form = %q, want %q", form.Encode(), want.Encode())
		}
		return profileTestResponse(http.StatusOK, testUpdatedUserJSON)
	})
	user, err := client.UpdateProfileImage(context.Background(), "1234")
	if err != nil {
		t.Fatalf("UpdateProfileImage() error = %v", err)
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1", calls)
	}
	if user.IDStr != "42" || user.ProfileImageURLHTTPS != "https://pbs.twimg.com/profile_images/1/new_normal.png" {
		t.Errorf("user = %+v", user)
	}
}

func TestUpdateProfileNameSendsOnlyName(t *testing.T) {
	client := newProfileTestClient(t, func(req *http.Request, form url.Values) *http.Response {
		if req.URL.String() != endpoints.UPDATE_PROFILE_URL {
			t.Fatalf("unexpected request %s %s", req.Method, req.URL)
		}
		// Sending description, location or url (even empty) would overwrite them.
		want := url.Values{"name": {"New Name"}, "skip_status": {"1"}}
		if form.Encode() != want.Encode() {
			t.Errorf("form = %q, want %q", form.Encode(), want.Encode())
		}
		return profileTestResponse(http.StatusOK, testUpdatedUserJSON)
	})
	user, err := client.UpdateProfileName(context.Background(), "New Name")
	if err != nil {
		t.Fatalf("UpdateProfileName() error = %v", err)
	}
	if user.Name != "New Name" {
		t.Errorf("user.Name = %q", user.Name)
	}
}

func TestUpdateProfileErrors(t *testing.T) {
	t.Run("rate limited", func(t *testing.T) {
		client := newProfileTestClient(t, func(*http.Request, url.Values) *http.Response {
			return profileTestResponse(http.StatusTooManyRequests, `{"errors":[{"code":88,"message":"Rate limit exceeded"}]}`)
		})
		_, err := client.UpdateProfileImage(context.Background(), "1234")
		if !errors.Is(err, ErrRatelimitExceeded) {
			t.Fatalf("error = %v, want rate limit", err)
		}
	})
	t.Run("rejected image", func(t *testing.T) {
		calls := 0
		client := newProfileTestClient(t, func(*http.Request, url.Values) *http.Response {
			calls++
			return profileTestResponse(http.StatusBadRequest, `{"errors":[{"code":324,"message":"Image dimensions are not within the allowed limits"}]}`)
		})
		_, err := client.UpdateProfileImage(context.Background(), "1234")
		var twitterErrs *TwitterErrors
		if !errors.As(err, &twitterErrs) || twitterErrs.StatusCode != http.StatusBadRequest {
			t.Fatalf("error = %v, want TwitterErrors 400", err)
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1 (profile writes must not be retried)", calls)
		}
	})
	t.Run("empty input", func(t *testing.T) {
		client := newProfileTestClient(t, func(req *http.Request, _ url.Values) *http.Response {
			t.Fatalf("unexpected request %s", req.URL)
			return nil
		})
		if _, err := client.UpdateProfileImage(context.Background(), ""); err == nil {
			t.Error("UpdateProfileImage(\"\") error = nil")
		}
		if _, err := client.UpdateProfileName(context.Background(), ""); err == nil {
			t.Error("UpdateProfileName(\"\") error = nil")
		}
	})
}
