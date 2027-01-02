package twitterfmt

import (
	"cmp"
	"context"
	"fmt"
	"html"
	"math"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

func Parse(ctx context.Context, portal *bridgev2.Portal, msg *types.MessageData) *event.MessageEventContent {
	body := strings.Builder{}
	bodyHTML := strings.Builder{}
	charArr := []rune(msg.Text)
	charArrLen := len(charArr)
	cursor := 0
	sortedEntites := sortEntities(msg.Entities)
	var mentions event.Mentions

	clamp := func(idx int) (int, bool) {
		switch {
		case idx < 0:
			return 0, true
		case idx > charArrLen:
			return charArrLen, true
		default:
			return idx, false
		}
	}

	for _, union := range sortedEntites {
		switch entity := union.(type) {
		case types.URLs:
			url := entity
			start, end := url.Indices[0], url.Indices[1]
			start, startClamped := clamp(start)
			end, endClamped := clamp(end)
			if end < start {
				end = start
			}
			if start < cursor {
				continue
			}
			if url.ExpandedURL == "" {
				end = urlTokenEnd(charArr, start, end)
			}
			rawURL := ""
			if start < end && start >= 0 && end <= charArrLen {
				rawURL = string(charArr[start:end])
			}
			if startClamped || endClamped {
				zerolog.Ctx(ctx).Debug().
					Int("start_raw", url.Indices[0]).
					Int("end_raw", url.Indices[1]).
					Int("start", start).
					Int("end", end).
					Int("text_len", charArrLen).
					Msg("Clamped URL entity indices to text length")
			}
			if cursor > charArrLen {
				cursor = charArrLen
			}
			if cursor < start {
				body.WriteString(string(charArr[cursor:start]))
				bodyHTML.WriteString(escapeHTML(string(charArr[cursor:start])))
			}
			expandedURL := url.ExpandedURL
			displayURL := url.DisplayURL
			if expandedURL == "" {
				expandedURL = rawURL
			}
			if displayURL == "" {
				displayURL = expandedURL
			}
			body.WriteString(expandedURL)
			if isWebURL(expandedURL) {
				_, _ = fmt.Fprintf(&bodyHTML,
					`<a href="%s">%s</a>`,
					escapeHTML(expandedURL),
					escapeHTML(displayURL),
				)
			} else if expandedURL != "" {
				bodyHTML.WriteString(escapeHTML(displayURL))
			}
			cursor = end
		case types.UserMention:
			mention := entity
			start, end := mention.Indices[0], mention.Indices[1]
			start, startClamped := clamp(start)
			end, endClamped := clamp(end)
			if end < start {
				end = start
			}
			if start < cursor {
				continue
			}
			if startClamped || endClamped {
				zerolog.Ctx(ctx).Debug().
					Int("start_raw", mention.Indices[0]).
					Int("end_raw", mention.Indices[1]).
					Int("start", start).
					Int("end", end).
					Int("text_len", charArrLen).
					Msg("Clamped mention entity indices to text length")
			}
			if cursor > charArrLen {
				cursor = charArrLen
			}
			if cursor < end {
				body.WriteString(string(charArr[cursor:end]))
			}
			if cursor < start {
				bodyHTML.WriteString(escapeHTML(string(charArr[cursor:start])))
			}

			uid := mention.IDStr
			if uid == "" || portal == nil || portal.Bridge == nil {
				if mention.ScreenName != "" {
					_, _ = fmt.Fprintf(&bodyHTML,
						`<a href="https://x.com/%s">%s</a>`,
						url.PathEscape(mention.ScreenName),
						escapeHTML(string(charArr[start:end])),
					)
				} else {
					bodyHTML.WriteString(escapeHTML(string(charArr[start:end])))
				}
				cursor = end
				continue
			}
			ghost, err := portal.Bridge.GetGhostByID(ctx, networkid.UserID(uid)) // TODO use MakeUserID
			if err != nil || ghost == nil {
				zerolog.Ctx(ctx).Err(err).Msg("Failed to get ghost")
				bodyHTML.WriteString(escapeHTML(string(charArr[start:end])))
				cursor = end
				continue
			}
			targetMXID := ghost.Intent.GetMXID()
			login := portal.Bridge.GetCachedUserLoginByID(networkid.UserLoginID(uid)) // TODO use MakeUserLoginID
			if login != nil {
				targetMXID = login.UserMXID
			}
			_, _ = fmt.Fprintf(&bodyHTML,
				`<a href="%s">%s</a>`,
				targetMXID.URI().MatrixToURL(),
				escapeHTML(string(charArr[start:end])),
			)
			mentions.Add(targetMXID)
			cursor = end
		}
	}

	body.WriteString(string(charArr[cursor:]))
	bodyHTML.WriteString(escapeHTML(string(charArr[cursor:])))

	plain := strings.Builder{}
	plain.WriteString(html.UnescapeString(body.String()))
	hasCTAs := false
	for _, cta := range msg.CTAs {
		if cta.Type != "" && cta.Type != "web_url" {
			continue
		}
		link := strings.TrimSpace(cta.URL)
		if link == "" {
			link = strings.TrimSpace(cta.TcoURL)
		}
		if link == "" {
			continue
		}
		hasCTAs = true
		label := html.UnescapeString(strings.TrimSpace(cta.Label))
		if plain.Len() > 0 {
			plain.WriteByte('\n')
		}
		if label != "" {
			plain.WriteString(label)
			plain.WriteString(": ")
		}
		plain.WriteString(link)

		if bodyHTML.Len() > 0 {
			bodyHTML.WriteByte('\n')
		}
		if isWebURL(link) {
			display := label
			if display == "" {
				display = link
			}
			_, _ = fmt.Fprintf(&bodyHTML, `<a href="%s">%s</a>`, html.EscapeString(link), html.EscapeString(display))
		} else if label != "" {
			bodyHTML.WriteString(html.EscapeString(label + ": " + link))
		} else {
			bodyHTML.WriteString(html.EscapeString(link))
		}
	}

	content := &event.MessageEventContent{
		MsgType:  event.MsgText,
		Body:     plain.String(),
		Mentions: &mentions,
	}

	if msg.Entities != nil || hasCTAs {
		content.Format = event.FormatHTML
		content.FormattedBody = strings.ReplaceAll(bodyHTML.String(), "\n", "<br>")
	}

	return content
}

func escapeHTML(text string) string {
	return html.EscapeString(html.UnescapeString(text))
}

func isWebURL(link string) bool {
	lower := strings.ToLower(link)
	return strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://")
}

func urlTokenEnd(text []rune, start, fallback int) int {
	end := start
	for end < len(text) && !unicode.IsSpace(text[end]) && !strings.ContainsRune("<>()", text[end]) {
		end++
	}
	for end > start && strings.ContainsRune(urlTokenTrim, text[end-1]) {
		end--
	}
	if end == start {
		return fallback
	}
	return end
}

const urlTokenTrim = ".,;:!?)]}>\"'"

type EntityUnion = any

func getStart(union any) int {
	switch entity := union.(type) {
	case types.URLs:
		return entity.Indices[0]
	case types.UserMention:
		return entity.Indices[0]
	default:
		return math.MaxInt32
	}
}

func sortEntities(entities *types.Entities) []EntityUnion {
	if entities == nil {
		return []EntityUnion{}
	}

	merged := make([]EntityUnion, 0)

	for _, url := range entities.URLs {
		merged = append(merged, url)
	}

	for _, mention := range entities.UserMentions {
		merged = append(merged, mention)
	}

	slices.SortFunc(merged, func(a EntityUnion, b EntityUnion) int {
		return cmp.Compare(getStart(a), getStart(b))
	})

	return merged
}
