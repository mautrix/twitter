package twittermeow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

var MaxHTTPRetries = 5

var (
	ErrRedirectAttempted   = errors.New("redirect attempted")
	ErrRequestCreateFailed = errors.New("failed to create request")
	ErrRequestFailed       = errors.New("failed to send request")
	ErrResponseReadFailed  = errors.New("failed to read response body")
	ErrMaxRetriesReached   = errors.New("maximum retries reached")

	errRequestNotSent = errors.New("request failed before obtaining a connection")
)

func (c *Client) MakeRequest(ctx context.Context, url string, method string, headers http.Header, payload []byte, contentType types.ContentType) (*http.Response, []byte, error) {
	return c.MakeRequestFull(ctx, MakeRequestParams{
		URL:         url,
		Method:      method,
		Headers:     headers,
		Payload:     payload,
		ContentType: contentType,
	})
}

func (c *Client) makeIdempotentPost(ctx context.Context, url string, headers http.Header, payload []byte, contentType types.ContentType) (*http.Response, []byte, error) {
	return c.MakeRequestFull(ctx, MakeRequestParams{
		URL:         url,
		Method:      http.MethodPost,
		Headers:     headers,
		Payload:     payload,
		ContentType: contentType,
		Idempotent:  true,
	})
}

type MakeRequestParams struct {
	URL          string
	Method       string
	Headers      http.Header
	Payload      []byte
	ContentType  types.ContentType
	DontReadBody bool
	// Idempotent allows retrying a non-GET request after it may have reached the server.
	Idempotent bool
}

func (c *Client) MakeRequestFull(ctx context.Context, params MakeRequestParams) (*http.Response, []byte, error) {
	log := zerolog.Ctx(ctx).With().
		Str("url", params.URL).
		Str("method", params.Method).
		Str("function", "MakeRequest").
		Logger()
	rateLimitKey := getRateLimitKey(params.URL)
	var attempts int
	for {
		attempts++
		if err := c.checkRateLimit(rateLimitKey); err != nil {
			log.Warn().Err(err).Msg("Not sending request to rate limited endpoint")
			return nil, nil, err
		}
		start := time.Now()
		resp, respDat, err := c.makeRequestDirect(ctx, params)
		dur := time.Since(start)
		c.updateRateLimit(rateLimitKey, resp)
		if errors.Is(err, ErrRatelimitExceeded) {
			if rlErr := c.checkRateLimit(rateLimitKey); rlErr != nil {
				err = fmt.Errorf("%w (%w)", err, rlErr)
			}
		}
		if err == nil {
			logLevel := zerolog.DebugLevel
			if strings.Contains(params.URL, "dm/user_updates.json") {
				// Don't spam log full of user_updates requests
				logLevel = zerolog.TraceLevel
			}
			log.WithLevel(logLevel).
				Dur("duration", dur).
				Msg("Request successful")
			return resp, respDat, nil
		} else if errors.Is(err, ErrRequestCreateFailed) {
			log.Err(err).Msg("Failed to create request")
			return nil, nil, err
		} else if IsClientHTTPError(err) {
			// The request never left the user's device, so retrying it server-side is
			// pointless (and would ask the client to run the same request again).
			log.Err(err).
				Dur("duration", dur).
				Msg("Request failed on the login client")
			return nil, nil, err
		} else if resp != nil && resp.StatusCode >= 400 && resp.StatusCode < 500 {
			log.Error().
				Err(err).
				Dur("duration", dur).
				Str("response_body", string(respDat)).
				Msg("Request failed")
			return resp, respDat, err
		} else if errors.Is(err, ErrRedirectAttempted) {
			c.Logger.Err(err).
				Str("location", resp.Header.Get("Location")).
				Dur("duration", dur).
				Msg("Redirect attempted")
			return resp, nil, err
		} else if errors.Is(err, ErrAccountAccessRequired) {
			var loc string
			if resp != nil {
				loc = resp.Header.Get("Location")
			}
			log.Err(err).
				Str("location", loc).
				Dur("duration", dur).
				Msg("Redirected to account access page")
			return resp, nil, err
		} else if attempts > MaxHTTPRetries {
			log.Err(err).
				Dur("duration", dur).
				Msg("Request failed, giving up")
			return nil, nil, fmt.Errorf("%w: %w", ErrMaxRetriesReached, err)
		} else if ctx.Err() != nil {
			return resp, nil, ctx.Err()
		} else if !canRetryRequest(params, err) {
			log.Err(err).
				Dur("duration", dur).
				Msg("Request failed after it may have reached the server, not retrying")
			return nil, respDat, err
		}
		log.Err(err).
			Dur("duration", dur).
			Str("response_body", string(respDat)).
			Msg("Request failed, retrying")
		select {
		case <-time.After(time.Duration(attempts) * 3 * time.Second):
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

func getRateLimitKey(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	return parsed.Host + parsed.Path
}

func (c *Client) checkRateLimit(key string) error {
	c.rateLimitLock.Lock()
	defer c.rateLimitLock.Unlock()
	reset, ok := c.rateLimitResets[key]
	if !ok {
		return nil
	} else if time.Now().After(reset) {
		delete(c.rateLimitResets, key)
		return nil
	}
	return RateLimitError{Reset: reset}
}

func (c *Client) updateRateLimit(key string, resp *http.Response) {
	if resp == nil {
		return
	}
	var reset time.Time
	if resp.Header.Get("x-rate-limit-remaining") == "0" {
		if resetUnix, err := strconv.ParseInt(resp.Header.Get("x-rate-limit-reset"), 10, 64); err == nil {
			reset = time.Unix(resetUnix, 0)
		}
	}
	if retryAfter := resp.Header.Get("Retry-After"); resp.StatusCode == http.StatusTooManyRequests && retryAfter != "" {
		var retryAt time.Time
		if seconds, err := strconv.Atoi(retryAfter); err == nil {
			retryAt = time.Now().Add(time.Duration(seconds) * time.Second)
		} else if date, err := http.ParseTime(retryAfter); err == nil {
			retryAt = date
		}
		if retryAt.After(reset) {
			reset = retryAt
		}
	}
	if time.Now().After(reset) {
		return
	}
	c.rateLimitLock.Lock()
	if reset.After(c.rateLimitResets[key]) {
		c.rateLimitResets[key] = reset
	}
	c.rateLimitLock.Unlock()
}

func canRetryRequest(params MakeRequestParams, err error) bool {
	switch params.Method {
	case "", http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return params.Idempotent || errors.Is(err, errRequestNotSent)
}

func (c *Client) makeRequestDirect(ctx context.Context, params MakeRequestParams) (*http.Response, []byte, error) {
	var getConn, gotConn atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { getConn.Store(true) },
		GotConn: func(httptrace.GotConnInfo) { gotConn.Store(true) },
	})
	var body io.Reader
	if params.Payload != nil {
		body = bytes.NewReader(params.Payload)
	}
	newRequest, err := http.NewRequestWithContext(ctx, params.Method, params.URL, body)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrRequestCreateFailed, err)
	}

	// An abandoned attempt's transport goroutine may still read the previous header map.
	newRequest.Header = params.Headers.Clone()
	if params.ContentType != types.ContentTypeNone {
		newRequest.Header.Set("content-type", string(params.ContentType))
	}

	response, err := c.HTTP.Do(newRequest)
	dontCloseBody := false
	defer func() {
		if response != nil && response.Body != nil && !dontCloseBody {
			_ = response.Body.Close()
		}
	}()
	if err != nil {
		if errors.Is(err, ErrRedirectAttempted) || errors.Is(err, ErrAccountAccessRequired) {
			return response, nil, err
		}
		err = fmt.Errorf("%w: %w", ErrRequestFailed, err)
		// Transports that don't report GetConn give no proof the request wasn't sent.
		if getConn.Load() && !gotConn.Load() {
			err = fmt.Errorf("%w: %w", errRequestNotSent, err)
		}
		return nil, nil, err
	}

	var responseBody []byte
	if !params.DontReadBody || response.StatusCode >= 300 || response.StatusCode < 200 {
		responseBody, err = io.ReadAll(response.Body)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %w", ErrResponseReadFailed, err)
		}
	} else {
		dontCloseBody = true
	}
	c.Logger.Trace().
		Int("status_code", response.StatusCode).
		Int("response_length", len(responseBody)).
		Msg("Raw HTTP response")
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		return response, responseBody, fmt.Errorf("HTTP %d: %w", response.StatusCode, ErrRedirectAttempted)
	}
	if response.StatusCode >= 400 {
		var respErr TwitterErrors
		if json.Unmarshal(responseBody, &respErr) == nil {
			respErr.StatusCode = response.StatusCode
			return response, responseBody, fmt.Errorf("HTTP %d: %w", response.StatusCode, &respErr)
		} else if response.StatusCode == http.StatusTooManyRequests && bytes.Contains(responseBody, []byte("1015")) && bytes.Contains(responseBody, []byte("Cloudflare")) {
			return response, responseBody, fmt.Errorf("HTTP %d: %w", response.StatusCode, ErrCloudflareRateLimited)
		} else if response.StatusCode == http.StatusTooManyRequests {
			return response, responseBody, fmt.Errorf("HTTP %d: %w", response.StatusCode, ErrRatelimitExceeded)
		} else if len(responseBody) == 0 {
			return response, responseBody, fmt.Errorf("HTTP %d (no response body)", response.StatusCode)
		} else if len(responseBody) < 512 {
			return response, responseBody, fmt.Errorf("HTTP %d: %s", response.StatusCode, responseBody)
		}
		return response, responseBody, fmt.Errorf("HTTP %d (%d bytes of data)", response.StatusCode, len(responseBody))
	}

	return response, responseBody, nil
}
