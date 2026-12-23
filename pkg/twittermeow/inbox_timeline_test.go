package twittermeow

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/cookies"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
)

func TestGetInboxTimelineRequestsTheFolder(t *testing.T) {
	for _, folder := range []InboxFolder{InboxFolderTrusted, InboxFolderUntrusted, InboxFolderUntrustedLowQuality} {
		t.Run(string(folder), func(t *testing.T) {
			client := NewClient(cookies.NewCookies(nil), nil, zerolog.Nop())
			var paths []string
			var maxIDs []string
			client.HTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				paths = append(paths, req.URL.Host+req.URL.Path)
				maxIDs = append(maxIDs, req.URL.Query().Get("max_id"))
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"inbox_timeline":{"status":"HAS_MORE","min_entry_id":"41"}}`)),
					Request:    req,
				}, nil
			})}
			query := (payload.DMRequestQuery{}).Default()
			query.MaxID = "42"
			resp, err := client.GetInboxTimeline(context.Background(), folder, &query)
			if err != nil {
				t.Fatalf("GetInboxTimeline() error = %v", err)
			}
			want := "x.com/i/api/1.1/dm/inbox_timeline/" + string(folder) + ".json"
			if len(paths) != 1 || paths[0] != want || maxIDs[0] != "42" {
				t.Fatalf("requested %v with max_id %v, want %s with max_id 42", paths, maxIDs, want)
			}
			if resp.InboxTimeline == nil || resp.InboxTimeline.MinEntryID != "41" {
				t.Fatalf("inbox timeline = %+v", resp.InboxTimeline)
			}
		})
	}
}

func TestGetInboxTimelineRefusesAnUnknownFolder(t *testing.T) {
	client := NewClient(cookies.NewCookies(nil), nil, zerolog.Nop())
	client.HTTP = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("an unknown folder was requested")
		return nil, nil
	})}
	query := (payload.DMRequestQuery{}).Default()
	for _, folder := range []InboxFolder{"", "../user_updates", "requests"} {
		if _, err := client.GetInboxTimeline(context.Background(), folder, &query); err == nil {
			t.Fatalf("folder %q was taken", folder)
		}
	}
}
