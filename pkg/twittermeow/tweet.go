package twittermeow

import (
	"context"
	"fmt"
	"html"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/endpoints"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

const tweetPreviewTimeout = 10 * time.Second

func isValidPostID(id string) bool {
	if len(id) == 0 || id[0] < '1' || id[0] > '9' {
		return false
	}
	for i := 1; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return false
		}
	}
	_, err := strconv.ParseInt(id, 10, 64)
	return err == nil
}

func isValidPostHandle(handle string) bool {
	if len(handle) == 0 || len(handle) > 20 {
		return false
	}
	for i := 0; i < len(handle); i++ {
		c := handle[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' {
			return false
		}
	}
	return true
}

func isValidPostURLHost(host string) bool {
	switch strings.ToLower(host) {
	case "x.com", "twitter.com",
		"www.x.com", "mobile.x.com", "m.x.com", "0.x.com",
		"www.twitter.com", "mobile.twitter.com", "m.twitter.com", "0.twitter.com":
		return true
	default:
		return false
	}
}

func parsePostURLParts(rawURL string) []string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || !isValidPostURLHost(parsed.Hostname()) {
		return nil
	}
	trimmed := strings.Trim(parsed.Path, "/")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "/")
}

func ExtractPostIDFromURL(rawURL string) string {
	parts := parsePostURLParts(rawURL)
	if len(parts) >= 3 && isValidPostHandle(parts[0]) && (parts[1] == "status" || parts[1] == "statuses") && isValidPostID(parts[2]) {
		return parts[2]
	}
	if len(parts) >= 4 && parts[0] == "i" && parts[1] == "web" && (parts[2] == "status" || parts[2] == "statuses") && isValidPostID(parts[3]) {
		return parts[3]
	}
	return ""
}

func parsePostMediaURL(rawURL string) (string, int) {
	parts := parsePostURLParts(rawURL)
	if len(parts) < 5 || !isValidPostHandle(parts[0]) || (parts[1] != "status" && parts[1] != "statuses") || !isValidPostID(parts[2]) {
		return "", 0
	}
	if parts[3] != "photo" && parts[3] != "video" {
		return "", 0
	}
	idx, err := strconv.Atoi(parts[4])
	if err != nil || idx < 1 {
		return "", 0
	}
	return parts[2], idx
}

func extractPostMediaIDFromURL(rawURL string) string {
	postID, _ := parsePostMediaURL(rawURL)
	return postID
}

func unwrapXChatPostResult(res *response.XChatPostResult) *response.XChatPostResult {
	for depth := 0; depth < 4 && res != nil; depth++ {
		switch res.Typename {
		case "TweetWithVisibilityResults", "TweetPreviewDisplay":
			res = res.Tweet
		case "TweetTombstone", "TweetUnavailable":
			return nil
		case "Tweet":
			if res.Legacy != nil && res.Legacy.RepostedStatusResults != nil && res.Legacy.RepostedStatusResults.Result != nil {
				res = res.Legacy.RepostedStatusResults.Result
				continue
			}
			return res
		default:
			if res.Details != nil || res.Text != "" || res.Core != nil {
				return res
			}
			return nil
		}
	}
	return nil
}

func extractPostText(post *response.XChatPostResult) string {
	var text string
	var urls []response.XChatPostURLEntity
	if post.NoteTweet != nil && post.NoteTweet.NoteTweetResults != nil && post.NoteTweet.NoteTweetResults.Result != nil && post.NoteTweet.NoteTweetResults.Result.Text != "" {
		text = post.NoteTweet.NoteTweetResults.Result.Text
		if post.NoteTweet.NoteTweetResults.Result.EntitySet != nil {
			urls = post.NoteTweet.NoteTweetResults.Result.EntitySet.URLs
		}
	} else if post.Details != nil && post.Details.FullText != "" {
		text = html.UnescapeString(post.Details.FullText)
		urls = post.URLEntities
	} else if post.Text != "" {
		text = html.UnescapeString(post.Text)
		if post.Entities != nil {
			urls = post.Entities.URLs
		}
	}
	for _, media := range post.MediaEntities {
		if media.URL != "" {
			text = strings.ReplaceAll(text, media.URL, "")
		}
	}
	for _, entity := range urls {
		if entity.URL == "" {
			continue
		}
		replacement := entity.ExpandedURL
		if replacement == "" {
			replacement = entity.DisplayURL
		}
		if replacement != "" {
			text = strings.ReplaceAll(text, entity.URL, replacement)
		}
	}
	text = strings.TrimSpace(text)
	if post.Article != nil && post.Article.ArticleResults != nil && post.Article.ArticleResults.Result != nil {
		art := post.Article.ArticleResults.Result
		if text == "" || strings.HasPrefix(text, "https://x.com/i/article/") || strings.HasPrefix(text, "https://twitter.com/i/article/") {
			title := strings.TrimSpace(art.Title)
			preview := strings.TrimSpace(art.PreviewText)
			if title != "" && preview != "" {
				text = title + "\n" + preview
			} else if title != "" {
				text = title
			} else if preview != "" {
				text = preview
			}
		}
	}
	return text
}

func extractMediaImage(results *response.XChatMediaResults) *types.AttachmentInfo {
	if results == nil || results.Result == nil || results.Result.MediaInfo == nil {
		return nil
	}
	info := results.Result.MediaInfo
	imgURL := strings.TrimSpace(info.OriginalImgURL)
	width, height := info.OriginalImgWidth, info.OriginalImgHeight
	if imgURL == "" && info.PreviewImage != nil {
		imgURL = strings.TrimSpace(info.PreviewImage.OriginalImgURL)
		width, height = info.PreviewImage.OriginalImgWidth, info.PreviewImage.OriginalImgHeight
	}
	if imgURL == "" || !IsPublicCDNURL(imgURL) {
		return nil
	}
	return &types.AttachmentInfo{
		Type:          "photo",
		MediaURLHTTPS: imgURL,
		OriginalInfo: types.OriginalInfo{
			URL:    imgURL,
			Width:  width,
			Height: height,
		},
	}
}

func extractPostMedia(post *response.XChatPostResult, mediaIndex int) []types.AttachmentInfo {
	if mediaIndex >= 1 && mediaIndex <= len(post.MediaEntities) {
		if info := extractMediaImage(post.MediaEntities[mediaIndex-1].MediaResults); info != nil {
			return []types.AttachmentInfo{*info}
		}
	}
	for _, media := range post.MediaEntities {
		if info := extractMediaImage(media.MediaResults); info != nil {
			return []types.AttachmentInfo{*info}
		}
	}
	if post.Article != nil && post.Article.ArticleResults != nil && post.Article.ArticleResults.Result != nil {
		if info := extractMediaImage(post.Article.ArticleResults.Result.CoverMediaResults); info != nil {
			return []types.AttachmentInfo{*info}
		}
	}
	return nil
}

func (c *Client) GetTweetPreview(ctx context.Context, restID, postURL string) (*types.AttachmentTweet, error) {
	if c == nil || c.HTTP == nil {
		return nil, fmt.Errorf("twitter HTTP client is not configured")
	}
	postID := strings.TrimSpace(restID)
	if !isValidPostID(postID) {
		postID = ExtractPostIDFromURL(postURL)
	}
	if postID == "" {
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(ctx, tweetPreviewTimeout)
	defer cancel()

	resp, err := c.GetPostById(ctx, postID)
	if err != nil {
		return nil, err
	}
	post := unwrapXChatPostResult(resp.Data.TweetResultByRestID.Result)
	if post == nil {
		return nil, nil
	}

	var authorName, screenName string
	if post.Core != nil && post.Core.UserResults != nil && post.Core.UserResults.Result != nil && post.Core.UserResults.Result.Core != nil {
		authorName = strings.TrimSpace(post.Core.UserResults.Result.Core.Name)
		screenName = strings.TrimSpace(post.Core.UserResults.Result.Core.ScreenName)
	}
	postText := extractPostText(post)
	_, mediaIndex := parsePostMediaURL(postURL)
	media := extractPostMedia(post, mediaIndex)
	if authorName == "" && postText == "" && len(media) == 0 {
		return nil, nil
	}

	resolvedID := strings.TrimSpace(post.RestID)
	if !isValidPostID(resolvedID) {
		resolvedID = postID
	}
	canonicalURL := strings.TrimSpace(postURL)
	if screenName != "" {
		canonicalURL = endpoints.BASE_URL + "/" + screenName + "/status/" + resolvedID
	} else if canonicalURL == "" {
		canonicalURL = endpoints.BASE_URL + "/i/status/" + resolvedID
	}

	return &types.AttachmentTweet{
		RestID:      resolvedID,
		ExpandedURL: canonicalURL,
		Status: types.AttachmentTweetStatus{
			FullText: postText,
			Entities: types.Entities{
				Media: media,
			},
			User: types.User{
				Name:       authorName,
				ScreenName: screenName,
			},
		},
	}, nil
}
