// mautrix-twitter - A Matrix-Twitter puppeting bridge.
// Copyright (C) 2024 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog"
	"go.mau.fi/util/random"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/status"

	"go.mau.fi/util/l10n"

	"go.mau.fi/mautrix-twitter/pkg/juiceboxgo"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow"
	twitCookies "go.mau.fi/mautrix-twitter/pkg/twittermeow/cookies"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/crypto"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/endpoints"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/payload"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/response"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/methods"
)

type TwitterLogin struct {
	User              *bridgev2.User
	Cookies           string
	SecretKey         string
	SigningKey        string
	SigningKeyVersion string
	tc                *TwitterConnector
	isMigration       bool // True if upgrading from main branch (had cookies but no encryption keys)
	needsPINSetup     bool
	useCookieLogin    bool
	ssoProvider       string

	loginHTTPTransport        http.RoundTripper
	waitingForBrowserIdentity bool
	waitingForSSOResponse     bool
	accountAccessClient       *twittermeow.Client
	accountAccessAttempts     int

	client                *twittermeow.Client
	webLogin              *twittermeow.WebLoginSession
	webLoginIdentifier    string
	webLoginPassword      string
	webLoginCastleStage   string
	webLoginAuthMethod    string
	webLoginWebviewSubmit *twittermeow.JetfuelWebviewRequest
	webLoginText          string
	webLoginSSOResponse   string
	webLoginChallenge     *twittermeow.WebLoginChallenge
	webLoginMethods       []twittermeow.WebLoginAuthMethod
	browserHeaders        twittermeow.BrowserHeaders
	profile               twittermeow.CurrentUserProfile
}

var (
	LoginFlowIDPassword           = "password"
	LoginFlowIDCookies            = "cookies"
	LoginStepIDCredentials        = "fi.mau.twitter.login.enter_credentials"
	LoginStepIDBrowserIdentity    = "fi.mau.twitter.login.browser_identity"
	LoginStepIDPrepareLogin       = "fi.mau.twitter.login.prepare"
	LoginStepIDCastleToken        = "fi.mau.twitter.login.castle_token"
	LoginStepIDVerification       = "fi.mau.twitter.login.enter_verification"
	LoginStepIDAuthMethod         = "fi.mau.twitter.login.select_auth_method"
	LoginStepIDCookies            = "fi.mau.twitter.login.enter_cookies"
	LoginStepIDAccountAccess      = "fi.mau.twitter.login.account_access"
	LoginStepJuiceboxPIN          = "fi.mau.twitter.login.juicebox_pin"
	LoginStepIDComplete           = "fi.mau.twitter.login.complete"
	loginFieldIdentifier          = "identifier"
	loginFieldPassword            = "password"
	loginFieldCastleToken         = "castle_token"
	loginFieldPreludeID           = "prelude_dispatch_id"
	loginFieldWebviewSubmitStatus = "webview_submit_status"
	loginFieldWebviewSubmitBody   = "webview_submit_body"
	loginFieldBrowserUserAgent    = "browser_user_agent"
	loginFieldBrowserSecCHUA      = "browser_sec_ch_ua"
	loginFieldBrowserPlatform     = "browser_sec_ch_ua_platform"
	loginFieldBrowserMobile       = "browser_sec_ch_ua_mobile"
	loginFieldVerificationCode    = "verification_code"
	loginFieldAuthMethod          = "auth_method"
)

const (
	webLoginCastleStageIdentifier     = "identifier"
	webLoginCastleStagePassword       = "password"
	webLoginCastleStageCombined       = "combined"
	webLoginCastleStageBeginTwoFactor = "begin_two_factor"
	webLoginCastleStageAuthMethod     = "auth_method"
	webLoginCastleStageLoginAcid      = "login_acid"
	webLoginCastleStageText           = "text"
	webLoginCastleStageSSO            = "sso"
	castleTokenWebviewURL             = "https://x.com/robots.txt"
	castleTokenContextURL             = "https://x.com/i/jf/onboarding/web?mode=login"
	castleTokenHeaderPrefix           = "text/plain, application/x-mautrix-twitter-castle;v="
	castleTokenBatchSize              = 8
	preludeDispatchIDBatchSize        = 3
)

var castleTokenCookieNames = []string{
	"__cf_bm",
	"__cuid",
	"gt",
	"guest_id",
	"guest_id_ads",
	"guest_id_marketing",
	"personalization_id",
}

type browserHeaderField struct {
	ID         string
	HeaderName string
	Required   bool
	Pattern    string
}

var browserHeaderFields = []browserHeaderField{
	{
		ID:         loginFieldBrowserUserAgent,
		HeaderName: "user-agent",
		Required:   true,
		Pattern:    `^[^\r\n]{1,1024}$`,
	},
	{
		ID:         loginFieldBrowserSecCHUA,
		HeaderName: "sec-ch-ua",
		Pattern:    `^[^\r\n]{1,1024}$`,
	},
	{
		ID:         loginFieldBrowserPlatform,
		HeaderName: "sec-ch-ua-platform",
		Pattern:    `^[^\r\n]{1,1024}$`,
	},
	{
		ID:         loginFieldBrowserMobile,
		HeaderName: "sec-ch-ua-mobile",
		Pattern:    `^\?[01]$`,
	},
}

func decodeCastleTokenInput(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if idx := strings.Index(value, castleTokenHeaderPrefix); idx >= 0 {
		encoded := removeCastleTokenWhitespace(value[idx+len(castleTokenHeaderPrefix):])
		decoded, err := base64.RawURLEncoding.DecodeString(encoded)
		if err != nil {
			return "", fmt.Errorf("decode Castle header token: %w", err)
		}
		value = string(decoded)
	}
	return removeCastleTokenWhitespace(value), nil
}

func removeCastleTokenWhitespace(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, value)
}

func castleTokenFieldID(index int) string {
	if index <= 1 {
		return loginFieldCastleToken
	}
	return fmt.Sprintf("%s_%d", loginFieldCastleToken, index)
}

func preludeDispatchIDFieldID(index int) string {
	if index <= 1 {
		return loginFieldPreludeID
	}
	return fmt.Sprintf("%s_%d", loginFieldPreludeID, index)
}

func castleTokenCookieFields() []bridgev2.LoginCookieField {
	fields := []bridgev2.LoginCookieField{
		{
			ID:       loginFieldCastleToken,
			Required: true,
			Pattern:  `^[\s\S]{128,}$`,
			Sources: []bridgev2.LoginCookieFieldSource{
				{
					Type: bridgev2.LoginCookieTypeSpecial,
					Name: "fi.mau.twitter.castle_token",
				},
				{
					Type: bridgev2.LoginCookieTypeLocalStorage,
					Name: "fi.mau.twitter.castle_token",
				},
			},
		},
	}
	for index := 2; index <= castleTokenBatchSize; index++ {
		fieldID := castleTokenFieldID(index)
		storageKey := fmt.Sprintf("fi.mau.twitter.castle_token_%d", index)
		fields = append(fields, bridgev2.LoginCookieField{
			ID:       fieldID,
			Required: false,
			Pattern:  `^[\s\S]{128,}$`,
			Sources: []bridgev2.LoginCookieFieldSource{
				{
					Type: bridgev2.LoginCookieTypeSpecial,
					Name: storageKey,
				},
				{
					Type: bridgev2.LoginCookieTypeLocalStorage,
					Name: storageKey,
				},
			},
		})
	}
	for index := 1; index <= preludeDispatchIDBatchSize; index++ {
		fieldID := preludeDispatchIDFieldID(index)
		fields = append(fields, bridgev2.LoginCookieField{
			ID:      fieldID,
			Pattern: `^[0-9a-fA-F-]{36}$`,
			Sources: []bridgev2.LoginCookieFieldSource{{Type: bridgev2.LoginCookieTypeSpecial, Name: "fi.mau.twitter." + fieldID}},
		})
	}
	fields = append(fields, bridgev2.LoginCookieField{
		ID:      loginFieldWebviewSubmitStatus,
		Pattern: `^[0-9]{1,3}$`,
		Sources: []bridgev2.LoginCookieFieldSource{{Type: bridgev2.LoginCookieTypeSpecial, Name: "fi.mau.twitter." + loginFieldWebviewSubmitStatus}},
	}, bridgev2.LoginCookieField{
		ID:      loginFieldWebviewSubmitBody,
		Pattern: `^[A-Za-z0-9+/=]*$`,
		Sources: []bridgev2.LoginCookieFieldSource{{Type: bridgev2.LoginCookieTypeSpecial, Name: "fi.mau.twitter." + loginFieldWebviewSubmitBody}},
	})
	for _, field := range browserHeaderFields {
		fields = append(fields, bridgev2.LoginCookieField{
			ID:       field.ID,
			Required: field.Required,
			Pattern:  field.Pattern,
			Sources: []bridgev2.LoginCookieFieldSource{
				{
					Type:            bridgev2.LoginCookieTypeRequestHeader,
					Name:            field.HeaderName,
					RequestURLRegex: `^https://x\.com/`,
				},
				{
					Type: bridgev2.LoginCookieTypeSpecial,
					Name: field.ID,
				},
			},
		})
	}
	for _, name := range castleTokenCookieNames {
		fields = append(fields, bridgev2.LoginCookieField{
			ID:       name,
			Required: false,
			Sources: []bridgev2.LoginCookieFieldSource{
				{
					Type:         bridgev2.LoginCookieTypeCookie,
					Name:         name,
					CookieDomain: "x.com",
				},
				{
					Type:         bridgev2.LoginCookieTypeCookie,
					Name:         name,
					CookieDomain: ".x.com",
				},
				{
					Type: bridgev2.LoginCookieTypeSpecial,
					Name: "fi.mau.twitter.cookie." + name,
				},
				{
					Type: bridgev2.LoginCookieTypeLocalStorage,
					Name: "fi.mau.twitter.cookie." + name,
				},
			},
		})
	}
	return fields
}

var _ bridgev2.LoginProcessCookies = (*TwitterLogin)(nil)
var _ bridgev2.LoginProcessUserInput = (*TwitterLogin)(nil)
var _ bridgev2.LoginProcessWithOverride = (*TwitterLogin)(nil)
var _ bridgev2.LoginProcessWithParams = (*TwitterLogin)(nil)

const (
	pinLength           = 4
	pinRegex            = "^[0-9]{4}$"
	passcodeBodyRecover = "To retrieve your encrypted messages, please enter your passcode below. For more information see: https://help.x.com/en/using-x/about-chat\n\n" + passcodeResetHint
	passcodeResetHint   = "Forgot your passcode? Use \"Forgot passcode\" in X Chat on x.com or the X app. Changing it from a phone where X Chat is already open keeps your history; a full reset removes access to older encrypted messages. Then log in again."
	passcodeBodySetup   = "No PIN code is registered yet. Create your X Chat PIN below."
	cookiesBody         = "Open the Login URL in an Incognito/Private browsing mode. Then, extract the cookies as a JSON object/cURL command copied from the Network tab of your browser's DevTools. After that, close the browser **before** pasting the cookies.\n\nFor example: `{\"ct0\":\"123466-...\",\"auth_token\":\"abcde-...\"}`"
)

var (
	ErrJuiceboxLocked = bridgev2.RespError{
		ErrCode:        "FI.MAU.TWITTER.JUICEBOX_LOCKED",
		Err:            "Too many incorrect passcode attempts. X Chat is locked. Change your passcode from a phone where X Chat is already open to keep your history, or reset it with \"Forgot passcode\" in X Chat on x.com or the X app, then log in again.",
		StatusCode:     http.StatusForbidden,
		LoginErrorKind: mautrix.LoginErrorKindUserAccount,
	}
	ErrJuiceboxRateLimited = bridgev2.RespError{
		ErrCode:        "FI.MAU.TWITTER.JUICEBOX_RATE_LIMITED",
		Err:            "Too many attempts. Please try again later.",
		StatusCode:     http.StatusBadRequest,
		LoginErrorKind: mautrix.LoginErrorKindRemoteLimit,
	}
	ErrJuiceboxInvalidAuth = bridgev2.RespError{
		ErrCode:    "FI.MAU.TWITTER.JUICEBOX_INVALID_AUTH",
		Err:        "Couldn't verify your passcode. Please try again.",
		StatusCode: http.StatusBadRequest,
	}
	ErrJuiceboxNotRegistered = bridgev2.RespError{
		ErrCode:        "FI.MAU.TWITTER.JUICEBOX_NOT_REGISTERED",
		Err:            "Passcode isn't set up for X Chat. Set it up on x.com.",
		StatusCode:     http.StatusBadRequest,
		LoginErrorKind: mautrix.LoginErrorKindUserAccount,
	}
	ErrJuiceboxUpgradeRequired = bridgev2.RespError{
		ErrCode:        "FI.MAU.TWITTER.JUICEBOX_UPGRADE_REQUIRED",
		Err:            "This bridge is out of date. Update and try again.",
		StatusCode:     http.StatusUpgradeRequired,
		LoginErrorKind: mautrix.LoginErrorKindInternal,
	}
	ErrJuiceboxTransient = bridgev2.RespError{
		ErrCode:    "FI.MAU.TWITTER.JUICEBOX_TRANSIENT",
		Err:        "Temporary error. Try again.",
		StatusCode: http.StatusInternalServerError,
	}
	ErrMissingUserID = bridgev2.RespError{
		ErrCode:        "FI.MAU.TWITTER.MISSING_USER_ID",
		Err:            "Couldn't read your X account ID. Please try again.",
		StatusCode:     http.StatusInternalServerError,
		LoginErrorKind: mautrix.LoginErrorKindInternal,
	}
	ErrCookiesBeforePIN = bridgev2.RespError{
		ErrCode:        "FI.MAU.TWITTER.COOKIES_REQUIRED",
		Err:            "Log in to X before entering your passcode.",
		StatusCode:     http.StatusBadRequest,
		LoginErrorKind: mautrix.LoginErrorKindInternal,
	}
	ErrMissingLoginInput = bridgev2.RespError{
		ErrCode:        "FI.MAU.TWITTER.MISSING_LOGIN_INPUT",
		Err:            "Missing required login input.",
		StatusCode:     http.StatusBadRequest,
		LoginErrorKind: mautrix.LoginErrorKindUserInput,
	}
	ErrWebLoginFailed = bridgev2.RespError{
		ErrCode:    "FI.MAU.TWITTER.LOGIN_FAILED",
		Err:        "X login failed.",
		StatusCode: http.StatusInternalServerError,
	}
	ErrLoginBadCookies = bridgev2.RespError{
		ErrCode:        "FI.MAU.TWITTER.BAD_COOKIES",
		Err:            "X rejected those cookies. Please log in again and export a fresh set.",
		StatusCode:     http.StatusUnauthorized,
		LoginErrorKind: mautrix.LoginErrorKindUserInput,
	}
	ErrLoginAccountSuspended = bridgev2.RespError{
		ErrCode:        "FI.MAU.TWITTER.ACCOUNT_SUSPENDED",
		Err:            "This X account is suspended or inactive.",
		StatusCode:     http.StatusForbidden,
		LoginErrorKind: mautrix.LoginErrorKindUserAccount,
	}
	ErrLoginAccountLocked = bridgev2.RespError{
		ErrCode:        "FI.MAU.TWITTER.ACCOUNT_LOCKED",
		Err:            "X has temporarily locked this account. Open x.com, complete the checks it shows, then try again.",
		StatusCode:     http.StatusForbidden,
		LoginErrorKind: mautrix.LoginErrorKindUserAccount,
	}
	ErrLoginRateLimited = bridgev2.RespError{
		ErrCode:        "FI.MAU.TWITTER.RATE_LIMITED",
		Err:            "X is rate limiting the sign-in. Please wait a few minutes and try again.",
		StatusCode:     http.StatusBadRequest,
		LoginErrorKind: mautrix.LoginErrorKindRemoteLimit,
	}
	ErrLoginBlocked = bridgev2.RespError{
		ErrCode:        "FI.MAU.TWITTER.LOGIN_BLOCKED",
		Err:            "X blocked the sign-in with a security check. Please wait a while and try again.",
		StatusCode:     http.StatusForbidden,
		LoginErrorKind: mautrix.LoginErrorKindRemoteLimit,
	}
	ErrJuiceboxInvalidKeyData = bridgev2.RespError(mautrix.MUnknown.WithMessage("Couldn't read the encryption keys recovered from X Chat")).WithLoginErrorKind(mautrix.LoginErrorKindInternal)
	ErrLoginUnknown           = bridgev2.RespError{
		ErrCode:    "M_UNKNOWN",
		Err:        "Internal error logging in to X",
		StatusCode: http.StatusInternalServerError,
	}
)

// wrapTwitterLoginError translates a twittermeow error into one the client can act on,
// keeping the original in the chain with %w so logs are unaffected.
func wrapTwitterLoginError(err error) error {
	if err == nil {
		return nil
	}
	mapped := ErrLoginUnknown.WithInternalError(err)
	switch {
	case errors.Is(err, twittermeow.ErrAccountTemporarilyLocked), errors.Is(err, twittermeow.ErrAccountAccessRequired):
		mapped = ErrLoginAccountLocked
	case errors.Is(err, twittermeow.ErrUserSuspended), errors.Is(err, twittermeow.ErrNotActive):
		mapped = ErrLoginAccountSuspended
	case errors.Is(err, twittermeow.ErrRatelimitExceeded), errors.Is(err, twittermeow.ErrCloudflareRateLimited):
		mapped = ErrLoginRateLimited
	case errors.Is(err, twittermeow.ErrCloudflareChallenge):
		mapped = ErrLoginBlocked
	case errors.Is(err, twittermeow.ErrCouldNotAuthenticate),
		errors.Is(err, twittermeow.ErrCSRFMismatch),
		twittermeow.IsAuthError(err):
		mapped = ErrLoginBadCookies
	}
	return fmt.Errorf("%w: %w", mapped, err)
}

func (tc *TwitterConnector) GetLoginFlows() []bridgev2.LoginFlow {
	return []bridgev2.LoginFlow{
		{
			Name:        msgFlowCookiesName.Message(),
			Description: msgFlowCookiesDescription.Message(),
			ID:          LoginFlowIDCookies,
		},
		{
			Name:        msgFlowPasswordName.Message(),
			Description: msgFlowPasswordDescription.Message(),
			ID:          LoginFlowIDPassword,
		},
		{
			Name:        msgFlowGoogleName.Message(),
			Description: msgFlowGoogleDescription.Message(),
			ID:          LoginFlowIDGoogle,
		},
		{
			Name:        msgFlowAppleName.Message(),
			Description: msgFlowAppleDescription.Message(),
			ID:          LoginFlowIDApple,
		},
	}
}

func (t *TwitterLogin) StartWithParams(ctx context.Context, params bridgev2.LoginStartParams) (*bridgev2.LoginStep, error) {
	if params.HTTP != nil {
		t.loginHTTPTransport = params.HTTP
	}
	if params.Override != nil {
		return t.startWithOverride(ctx, params.Override)
	}
	return t.start(ctx)
}

func (t *TwitterLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	return t.StartWithParams(ctx, bridgev2.LoginStartParams{})
}

func (t *TwitterLogin) StartWithOverride(ctx context.Context, override *bridgev2.UserLogin) (*bridgev2.LoginStep, error) {
	return t.StartWithParams(ctx, bridgev2.LoginStartParams{Override: override})
}

func (t *TwitterLogin) log() zerolog.Logger {
	if t.User == nil {
		return zerolog.Nop()
	}
	return t.User.Log
}

func (t *TwitterLogin) newLoginClient() *twittermeow.Client {
	log := t.log().With().Str("component", "login_twitter_client").Logger()
	client := twittermeow.NewClient(twitCookies.NewCookies(nil), nil, log)
	client.SetLoginHTTPTransport(t.loginHTTPTransport) // nil resets if not provided
	client.SetBrowserHeaders(t.browserHeaders)
	if t.tc != nil {
		client.LogRedactedLoginResponses = t.tc.Config.LogRedactedLoginResponses
	}
	return client
}

// msgErrClientHTTPFailure is shown when the Beeper client couldn't execute a login
// request that was proxied to it (network error, blocked request, closed webview, ...).
func (t *TwitterLogin) mapClientHTTPFailure(step *bridgev2.LoginStep, err error) (*bridgev2.LoginStep, error) {
	if err == nil || !twittermeow.IsClientHTTPError(err) {
		return step, err
	}
	log := t.log()
	log.Warn().Err(err).Msg("Login client failed to execute a proxied X request")
	t.resetWebLoginState()
	return t.restartStep(msgErrClientHTTPFailure.Message()), nil
}

func (t *TwitterLogin) clearWebLoginInputs() {
	t.webLoginIdentifier = ""
	t.webLoginPassword = ""
	t.webLoginCastleStage = ""
	t.webLoginAuthMethod = ""
	t.webLoginWebviewSubmit = nil
	t.webLoginText = ""
	t.webLoginSSOResponse = ""
	t.webLoginChallenge = nil
	t.webLoginMethods = nil
}

func (t *TwitterLogin) resetWebLoginState() {
	t.waitingForBrowserIdentity = false
	t.waitingForSSOResponse = false
	t.accountAccessClient = nil
	t.accountAccessAttempts = 0
	t.clearWebLoginInputs()
	t.webLogin = nil
}

func (tc *TwitterConnector) CreateLogin(_ context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	if flowID == "" {
		flowID = LoginFlowIDCookies
	}
	switch flowID {
	case LoginFlowIDCookies, LoginFlowIDPassword, LoginFlowIDGoogle, LoginFlowIDApple:
	default:
		return nil, bridgev2.ErrInvalidLoginFlowID
	}
	return &TwitterLogin{
		User:           user,
		tc:             tc,
		useCookieLogin: flowID == LoginFlowIDCookies,
		ssoProvider:    ssoProviderForFlow(flowID),
	}, nil
}

// Hides Google and Apple sign-in, which don't work in webviews.
const cookieLoginExtractJS = `(() => {
	if (!window.__mautrixTwitterLogin) {
		window.__mautrixTwitterLogin = true;
		const hideSSO = () => {
			if (!/^\/i\/(flow|jf)\//.test(location.pathname)) return;
			const starts = [
				...document.querySelectorAll('iframe[src*="accounts.google.com/gsi"]'),
				...[...document.querySelectorAll("button")].filter(b => b.textContent.length < 60 && /\bapple\b/i.test(b.textContent)),
			];
			for (const start of starts) {
				let box = start;
				while (box.parentElement && ![...box.parentElement.querySelectorAll("button, input")].some(el => !box.contains(el))) box = box.parentElement;
				if (box.parentElement) box.style.setProperty("display", "none", "important");
			}
		};
		const start = () => {
			if (!document.head) return setTimeout(start, 50);
			const style = document.createElement("style");
			style.textContent = '[data-testid="google_sign_in_container"], [data-testid="google_placeholder_button"], [data-testid="apple_sign_in_button"], [data-testid="apple_sign_in_button"] + div { display: none !important; }';
			document.head.appendChild(style);
			hideSSO();
			new MutationObserver(hideSSO).observe(document.documentElement, { childList: true, subtree: true });
		};
		start();
	}
	return Promise.resolve({});
})()`

func (t *TwitterLogin) start(_ context.Context) (*bridgev2.LoginStep, error) {
	if t.ssoProvider != "" {
		t.browserHeaders = twittermeow.BrowserHeaders{}
		return t.makeSSOStep(l10n.Message{}), nil
	}
	if !t.useCookieLogin {
		t.browserHeaders = twittermeow.BrowserHeaders{}
		return makeCredentialsStep(l10n.Message{}), nil
	}
	return makeCookiesStep(l10n.Message{}), nil
}

func makeCookiesStep(errorLine l10n.Message) *bridgev2.LoginStep {
	instructions := msgStepCookiesInstructions.Message()
	if !errorLine.IsZero() {
		instructions = msgStepCookiesErrorInstructions.Render(l10n.Params{"error": errorLine})
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeCookies,
		StepID:       LoginStepIDCookies,
		Instructions: instructions,
		CookiesParams: &bridgev2.LoginCookiesParams{
			URL:       "https://x.com/i/flow/login",
			ExtractJS: cookieLoginExtractJS,
			Fields: []bridgev2.LoginCookieField{
				{
					ID:       "ct0",
					Required: true,
					Sources: []bridgev2.LoginCookieFieldSource{
						{Type: bridgev2.LoginCookieTypeCookie, Name: "ct0"},
					},
				},
				{
					ID:       "auth_token",
					Required: true,
					Sources: []bridgev2.LoginCookieFieldSource{
						{Type: bridgev2.LoginCookieTypeCookie, Name: "auth_token"},
					},
				},
			},
		},
	}
}

func (t *TwitterLogin) Cancel() {
	t.resetWebLoginState()
}

func (t *TwitterLogin) makeBrowserIdentityStep() *bridgev2.LoginStep {
	t.waitingForBrowserIdentity = true
	fields := make([]bridgev2.LoginCookieField, 0, len(browserHeaderFields))
	for _, field := range browserHeaderFields {
		fields = append(fields, bridgev2.LoginCookieField{
			ID: field.ID, Required: field.Required, Pattern: field.Pattern,
			Sources: []bridgev2.LoginCookieFieldSource{{Type: bridgev2.LoginCookieTypeSpecial, Name: field.ID}},
		})
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeCookies,
		StepID:       LoginStepIDBrowserIdentity,
		Instructions: msgStepPrepareInstructions.Message(),
		CookiesParams: &bridgev2.LoginCookiesParams{
			URL:               castleTokenWebviewURL,
			ExtractJS:         browserIdentityExtractJS,
			WaitForURLPattern: `^https://x\.com/robots\.txt$`,
			Hidden:            true,
			Fields:            fields,
		},
	}
}

// Desktop opens a hidden webview when the cookie-step component mounts, so two cookie steps in a
// row need this step between them for the second one to mount a new component.
func makePrepareLoginStep() *bridgev2.LoginStep {
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeDisplayAndWait,
		StepID:       LoginStepIDPrepareLogin,
		Instructions: msgStepPrepareInstructions.Message(),
		DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{
			Type: bridgev2.LoginDisplayTypeNothing,
		},
	}
}

func makeCredentialsStep(errorLine l10n.Message) *bridgev2.LoginStep {
	instructions := msgStepCredentialsInstructions.Message()
	if !errorLine.IsZero() {
		instructions = msgStepCredentialsErrorInstructions.Render(l10n.Params{"error": errorLine})
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       LoginStepIDCredentials,
		Instructions: instructions,
		UserInputParams: &bridgev2.LoginUserInputParams{
			Fields: []bridgev2.LoginInputDataField{
				{
					Type:           bridgev2.LoginInputFieldTypeUsername,
					ID:             loginFieldIdentifier,
					Name:           msgFieldIdentifierName.Message(),
					Description:    msgFieldIdentifierDescription.Message(),
					AutofillDomain: "x.com",
				},
				{
					Type:           bridgev2.LoginInputFieldTypePassword,
					ID:             loginFieldPassword,
					Name:           msgFieldPasswordName.Message(),
					AutofillDomain: "x.com",
				},
			},
		},
	}
}

func makeCastleTokenStep(info twittermeow.JetfuelCastleTokenInfo, identifier string, errorLine l10n.Message, submit *twittermeow.JetfuelWebviewRequest) *bridgev2.LoginStep {
	instructions := msgStepCastleTokenInstructions.Message()
	if !errorLine.IsZero() {
		instructions = msgStepCastleTokenErrorInstructions.Render(l10n.Params{"error": errorLine})
	}
	var initialCookies []bridgev2.LoginCookie
	if submit != nil {
		form, err := json.Marshal(submit.Form)
		if err != nil {
			panic(fmt.Errorf("marshal X webview form: %w", err))
		}
		formCookieName := "mautrix_twitter_login_form_" + random.String(16)
		// InitialCookies is redacted by login-step loggers; ExtractJS is not.
		initialCookies = append(initialCookies, bridgev2.LoginCookie{
			Name: formCookieName, Value: url.QueryEscape(string(form)),
			Domain: "x.com", Path: "/robots.txt", Secure: true,
		})
		publicSubmit := *submit
		publicSubmit.Form = nil
		publicSubmit.FormCookieName = formCookieName
		submit = &publicSubmit
	}
	step := &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeCookies,
		StepID:       LoginStepIDCastleToken,
		Instructions: instructions,
		CookiesParams: &bridgev2.LoginCookiesParams{
			URL:               castleTokenWebviewURL,
			ExtractJS:         castleTokenExtractJS(info, identifier, submit),
			WaitForURLPattern: `^https://x\.com/robots\.txt$`,
			Fields:            castleTokenCookieFields(),
			InitialCookies:    initialCookies,
			Hidden:            true,
		},
	}
	if submit != nil {
		for index := range step.CookiesParams.Fields {
			if step.CookiesParams.Fields[index].ID == loginFieldWebviewSubmitStatus {
				step.CookiesParams.Fields[index].Required = true
			}
		}
	}
	return step
}

func (t *TwitterLogin) makeWebLoginCastleTokenStep(errorLine l10n.Message) *bridgev2.LoginStep {
	if t.webLogin == nil || t.webLogin.Client() == nil {
		t.webLoginCastleStage = ""
		return t.restartStep(msgErrSessionExpired.Message())
	}
	info := t.webLogin.Client().JetfuelCastleTokenInfo()
	if !info.IsValid() {
		t.webLoginCastleStage = ""
		t.User.Log.Warn().Msg("X Castle web metadata missing from login page bootstrap")
		return t.restartStep(msgErrCastleMetadataMissing.Message())
	}
	step := makeCastleTokenStep(info, t.webLoginIdentifier, errorLine, t.webLoginWebviewSubmit)
	if t.webLoginWebviewSubmit != nil {
		client := t.webLogin.Client()
		for name, value := range client.GetCookies() {
			step.CookiesParams.InitialCookies = append(step.CookiesParams.InitialCookies, bridgev2.LoginCookie{
				Name: name, Value: value, Domain: ".x.com", Secure: true,
				HTTPOnly: name == "auth_token" || name == "att" || name == "kdt",
			})
		}
		for _, name := range jetfuelWebviewCookieNames(client) {
			if slices.Contains(castleTokenCookieNames, name) {
				continue
			}
			step.CookiesParams.Fields = append(step.CookiesParams.Fields, bridgev2.LoginCookieField{
				ID: name,
				Sources: []bridgev2.LoginCookieFieldSource{
					{Type: bridgev2.LoginCookieTypeCookie, Name: name, CookieDomain: "x.com"},
					{Type: bridgev2.LoginCookieTypeCookie, Name: name, CookieDomain: ".x.com"},
				},
			})
		}
		step.CookiesParams.JSRequired = true
	}
	return step
}

func jetfuelWebviewCookieNames(client *twittermeow.Client) []string {
	names := slices.Concat(client.GetCookieNames(), castleTokenCookieNames, []string{"auth_token", "ct0", "att", "kdt", "twid", "lang", "dtab_local", "cf_clearance", "_cfuvid"})
	slices.Sort(names)
	return slices.Compact(names)
}

const maxAccountAccessAttempts = 3

func (t *TwitterLogin) makeAccountAccessStep(client *twittermeow.Client) (*bridgev2.LoginStep, error) {
	// Preloaded cookies auto-submit once the webview reaches /home, so cap re-issues when X keeps redirecting the bridge.
	if t.accountAccessAttempts >= maxAccountAccessAttempts {
		t.accountAccessClient = nil
		return nil, ErrLoginAccountLocked
	}
	t.accountAccessAttempts++
	t.accountAccessClient = client
	cookies := client.GetCookies()
	initialCookies := make([]bridgev2.LoginCookie, 0, len(cookies))
	for name, value := range cookies {
		initialCookies = append(initialCookies, bridgev2.LoginCookie{
			Name:     name,
			Value:    value,
			Domain:   "." + endpoints.BASE_HOST,
			Secure:   true,
			HTTPOnly: name == "auth_token" || name == "att" || name == "kdt",
		})
	}
	fields := make([]bridgev2.LoginCookieField, 0)
	for _, name := range jetfuelWebviewCookieNames(client) {
		fields = append(fields, bridgev2.LoginCookieField{
			ID:       name,
			Required: name == "auth_token" || name == "ct0" || name == "twid",
			Sources: []bridgev2.LoginCookieFieldSource{
				{Type: bridgev2.LoginCookieTypeCookie, Name: name, CookieDomain: "x.com"},
				{Type: bridgev2.LoginCookieTypeCookie, Name: name, CookieDomain: ".x.com"},
			},
		})
	}
	for _, field := range browserHeaderFields {
		fields = append(fields, bridgev2.LoginCookieField{
			ID:      field.ID,
			Pattern: field.Pattern,
			Sources: []bridgev2.LoginCookieFieldSource{
				{Type: bridgev2.LoginCookieTypeRequestHeader, Name: field.HeaderName, RequestURLRegex: `^https://x\.com/`},
			},
		})
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeCookies,
		StepID:       LoginStepIDAccountAccess,
		Instructions: msgStepAccountAccessInstructions.Message(),
		CookiesParams: &bridgev2.LoginCookiesParams{
			URL:               endpoints.ACCOUNT_ACCESS_URL,
			UserAgent:         t.browserHeaders.UserAgent,
			InitialCookies:    initialCookies,
			WaitForURLPattern: `^https://x\.com/(home|messages)?([?#].*)?$`,
			Fields:            fields,
		},
	}, nil
}

func makeVerificationStep(challenge *twittermeow.WebLoginChallenge, errorLine l10n.Message) *bridgev2.LoginStep {
	var remoteInstructions string
	fieldName := msgFieldVerificationName.Message()
	fieldType := bridgev2.LoginInputFieldTypeToken
	var autofillDomain string
	if challenge != nil {
		if challenge.Description != "" {
			remoteInstructions = challenge.Description
		} else if challenge.Hint != "" {
			remoteInstructions = challenge.Hint
		}
		switch challenge.InputKind {
		case twittermeow.WebLoginChallengeInputKindPhoneNumber:
			fieldName = msgFieldVerificationPhoneName.Message()
			fieldType = bridgev2.LoginInputFieldTypePhoneNumber
			autofillDomain = "x.com"
		case twittermeow.WebLoginChallengeInputKindCode:
			fieldName = msgFieldVerificationCodeName.Message()
			fieldType = bridgev2.LoginInputFieldType2FACode
		default:
			if challenge.IsTwoFactor {
				fieldName = msgFieldVerificationCodeName.Message()
				fieldType = bridgev2.LoginInputFieldType2FACode
			}
		}
	}
	var instructions l10n.Message
	switch {
	case remoteInstructions != "" && !errorLine.IsZero():
		instructions = l10n.Unlocalized(fmt.Sprintf("%s\n\n%s", errorLine.Text, remoteInstructions))
	case remoteInstructions != "":
		instructions = l10n.Unlocalized(remoteInstructions)
	case !errorLine.IsZero():
		instructions = msgStepVerificationErrorInstructions.Render(l10n.Params{"error": errorLine})
	default:
		instructions = msgStepVerificationInstructions.Message()
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       LoginStepIDVerification,
		Instructions: instructions,
		UserInputParams: &bridgev2.LoginUserInputParams{
			Fields: []bridgev2.LoginInputDataField{
				{
					Type:           fieldType,
					ID:             loginFieldVerificationCode,
					Name:           fieldName,
					AutofillDomain: autofillDomain,
				},
			},
		},
	}
}

func makeAuthMethodStep(methods []twittermeow.WebLoginAuthMethod, errorLine l10n.Message) *bridgev2.LoginStep {
	instructions := msgStepAuthMethodInstructions.Message()
	if !errorLine.IsZero() {
		instructions = msgStepAuthMethodErrorInstructions.Render(l10n.Params{"error": errorLine})
	}
	options := make([]string, 0, len(methods))
	for _, method := range methods {
		if !method.Supported {
			if method.Description != "" {
				instructions = l10n.Unlocalized(fmt.Sprintf("%s\n\n%s", instructions.Text, method.Description))
			}
			continue
		}
		if method.Name == "" {
			options = append(options, method.ID)
		} else {
			options = append(options, method.Name)
		}
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       LoginStepIDAuthMethod,
		Instructions: instructions,
		UserInputParams: &bridgev2.LoginUserInputParams{
			Fields: []bridgev2.LoginInputDataField{
				{
					Type:        bridgev2.LoginInputFieldTypeSelect,
					ID:          loginFieldAuthMethod,
					Name:        msgFieldAuthMethodName.Message(),
					Description: msgFieldAuthMethodDescription.Message(),
					Options:     bridgev2.UnlocalizedOptions(options...),
				},
			},
		},
	}
}

func makePINStep(errorLine l10n.Message, isSetup bool) *bridgev2.LoginStep {
	instructions := msgStepPINInstructions.Message()
	fieldName := msgFieldPINName.Message()
	if isSetup {
		instructions = msgStepPINSetupInstructions.Message()
		fieldName = msgFieldPINSetupName.Message()
	}
	if !errorLine.IsZero() {
		if isSetup {
			instructions = msgStepPINSetupErrorInstructions.Render(l10n.Params{"error": errorLine})
		} else {
			instructions = msgStepPINErrorInstructions.Render(l10n.Params{"error": errorLine})
		}
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       LoginStepJuiceboxPIN,
		Instructions: instructions,
		UserInputParams: &bridgev2.LoginUserInputParams{
			Fields: []bridgev2.LoginInputDataField{
				{
					Type:      bridgev2.LoginInputFieldTypePassword,
					ID:        "pin",
					Name:      fieldName,
					Pattern:   pinRegex,
					MinLength: pinLength,
					MaxLength: pinLength,
				},
			},
		},
	}
}

// startWithOverride is called when re-authenticating an existing login.
// For migration users (cookies but no encryption keys), this skips to passcode step.
func (t *TwitterLogin) startWithOverride(ctx context.Context, override *bridgev2.UserLogin) (*bridgev2.LoginStep, error) {
	meta, ok := override.Metadata.(*UserLoginMetadata)
	if !ok || meta == nil || meta.Cookies == "" {
		return t.start(ctx)
	}

	// Migration case: validate existing cookies and skip to passcode
	t.Cookies = meta.Cookies
	if meta.BrowserHeaders != nil {
		t.browserHeaders = *meta.BrowserHeaders
	}
	if _, err := t.ensureClientForPIN(ctx); err != nil {
		// Cookies expired, fall back to normal flow
		log := t.log()
		log.Warn().Err(err).Msg("Migration: cookies invalid or missing user ID, falling back to full login")
		t.resetPINClientForLoginRetry()
		return t.start(ctx)
	}
	t.persistClientCookiesAndUserID()
	t.isMigration = true

	t.refreshPINSetupState(ctx, "Migration: failed to determine PIN setup state, using recovery prompt")

	t.User.Log.Info().Msg("Migration: cookies validated, skipping to passcode step")
	return makePINStep(l10n.Message{}, t.needsPINSetup), nil
}

func (t *TwitterLogin) SubmitCookies(ctx context.Context, cookies map[string]string) (*bridgev2.LoginStep, error) {
	if t.accountAccessClient != nil {
		client := t.accountAccessClient
		browserUserID, err := url.QueryUnescape(cookies["twid"])
		browserUserID = strings.TrimPrefix(browserUserID, "u=")
		if _, parseErr := strconv.ParseUint(browserUserID, 10, 64); err != nil || parseErr != nil || strings.TrimSpace(cookies["auth_token"]) == "" || strings.TrimSpace(cookies["ct0"]) == "" {
			return nil, ErrMissingLoginInput
		}
		if expectedUserID := client.GetCurrentUserID(); expectedUserID != "" && expectedUserID != browserUserID {
			return nil, ErrLoginBadCookies.WithMessage("Complete verification with the same X account, or restart login to use a different account.")
		}
		if t.browserHeaders.UserAgent == "" && client.SetBrowserHeaders(browserHeadersFromInput(cookies)) {
			t.browserHeaders = client.GetBrowserHeaders()
		}
		browserCookies := make(map[string]string)
		for _, name := range jetfuelWebviewCookieNames(client) {
			if value := strings.TrimSpace(cookies[name]); value != "" {
				browserCookies[name] = value
			}
		}
		client.ReplaceCookies(browserCookies)
		t.accountAccessClient = nil
		if t.webLogin != nil {
			return t.mapClientHTTPFailure(t.completeWebLogin(ctx))
		}
		return t.completeCookieLogin(ctx, client)
	}
	if t.waitingForSSOResponse {
		return t.submitSSOResponse(cookies), nil
	}
	if t.waitingForBrowserIdentity {
		t.waitingForBrowserIdentity = false
		client := t.newLoginClient()
		if !client.SetBrowserHeaders(browserHeadersFromInput(cookies)) {
			return nil, ErrWebLoginFailed.WithMessage("The X webview did not return a valid browser fingerprint. Try again.").
				WithLoginErrorKind(mautrix.LoginErrorKindInternal)
		}
		t.browserHeaders = client.GetBrowserHeaders()
		return makePrepareLoginStep(), nil
	}
	if t.isWaitingForWebLoginCastleToken() {
		wasSelectingMethod := t.webLoginCastleStage == webLoginCastleStageAuthMethod
		wasSendingLoginAcid := t.webLoginCastleStage == webLoginCastleStageLoginAcid
		wasSubmitting := t.webLoginWebviewSubmit != nil
		step, err := t.submitWebCastleTokenInput(ctx, cookies)
		if wasSendingLoginAcid && err == nil && step != nil && step.StepID == LoginStepIDCastleToken {
			return t.switchToCookieLogin(msgErrUseXSignInPageForStep.Message()), nil
		}
		if wasSelectingMethod && err == nil && step != nil && step.StepID == LoginStepIDCastleToken {
			if !wasSubmitting {
				t.webLoginAuthMethod = ""
				t.webLoginCastleStage = ""
				return makeAuthMethodStep(t.webLoginMethods, msgErrBrowserStepUnfinished.Message()), nil
			}
			// Reopening the hidden window may repeat an unacknowledged verification request.
			t.resetWebLoginState()
			return makeCredentialsStep(msgErrVerificationUnconfirmed.Message()), nil
		}
		return t.mapClientHTTPFailure(step, err)
	}
	cookieStruct := twitCookies.NewCookies(cookies)
	t.Cookies = cookieStruct.String()

	client := twittermeow.NewClient(cookieStruct, nil, t.User.Log.With().Str("component", "login_twitter_client").Logger())
	client.SetLoginHTTPTransport(t.loginHTTPTransport)
	if err := t.applyLoginProxy(ctx, client); err != nil {
		return nil, err
	}
	return t.completeCookieLogin(ctx, client)
}

func (t *TwitterLogin) completeCookieLogin(ctx context.Context, client *twittermeow.Client) (*bridgev2.LoginStep, error) {
	profile, err := client.LoadMessagesPage(ctx)
	if errors.Is(err, twittermeow.ErrAccountAccessRequired) {
		step, stepErr := t.makeAccountAccessStep(client)
		if stepErr != nil {
			client.SetLoginHTTPTransport(nil)
		}
		return step, stepErr
	} else if err != nil {
		client.SetLoginHTTPTransport(nil)
		return nil, wrapTwitterLoginError(err)
	}
	t.client = client
	t.profile = profile
	if _, err = t.ensureClientForPIN(ctx); err != nil {
		log := t.log()
		log.Warn().Err(err).Msg("Cookie login did not resolve an X user ID, requesting fresh cookies")
		t.resetPINClientForLoginRetry()
		return t.start(ctx)
	}
	t.persistClientCookiesAndUserID()

	t.refreshPINSetupState(ctx, "Failed to determine PIN setup state, using recovery prompt")

	return makePINStep(l10n.Message{}, t.needsPINSetup), nil
}

func parsePINInput(input map[string]string) (string, error) {
	pin, ok := input["pin"]
	if !ok {
		return "", ErrMissingLoginInput
	}
	pin = strings.TrimSpace(pin)
	if pin == "" {
		return "", ErrMissingLoginInput
	}
	return pin, nil
}

func (t *TwitterLogin) ensureClientForPIN(ctx context.Context) (string, error) {
	if t.client == nil {
		if t.Cookies == "" {
			return "", ErrCookiesBeforePIN
		}
		cookieStruct := twitCookies.NewCookiesFromString(t.Cookies)
		t.client = twittermeow.NewClient(cookieStruct, nil, t.log().With().Str("component", "login_twitter_client").Logger())
		t.client.SetLoginHTTPTransport(t.loginHTTPTransport)
		if err := t.applyLoginProxy(ctx, t.client); err != nil {
			t.client = nil
			return "", err
		}
		if t.browserHeaders.UserAgent != "" {
			t.client.SetBrowserHeaders(t.browserHeaders)
		}
		profile, err := t.client.LoadMessagesPage(ctx)
		if err != nil {
			t.client.SetLoginHTTPTransport(nil)
			return "", wrapTwitterLoginError(err)
		}
		t.profile = profile
	}

	currentUserID := strings.TrimSpace(t.client.GetCurrentUserID())
	if currentUserID == "" {
		t.client.SetLoginHTTPTransport(nil)
		return "", ErrMissingUserID
	}
	t.client.SetCurrentUserID(currentUserID)
	return currentUserID, nil
}

func (t *TwitterLogin) resetPINClientForLoginRetry() {
	if t.client != nil {
		t.client.SetLoginHTTPTransport(nil)
	}
	t.client = nil
	t.profile = twittermeow.CurrentUserProfile{}
	t.isMigration = false
}

func (t *TwitterLogin) attachLoginHTTPTransportForPIN() func() {
	if t.client == nil || t.loginHTTPTransport == nil {
		return func() {}
	}
	client := t.client
	client.SetLoginHTTPTransport(t.loginHTTPTransport)
	return func() {
		client.SetLoginHTTPTransport(nil)
	}
}

func (t *TwitterLogin) finishLoginHTTPTransport() {
	if t.client != nil {
		t.client.SetLoginHTTPTransport(nil)
	}
	t.loginHTTPTransport = nil
}

func (t *TwitterLogin) persistClientCookiesAndUserID() {
	// Persist any cookies set by LoadMessagesPage so subsequent sessions include them.
	t.Cookies = t.client.GetCookieString()
	t.client.SetCurrentUserID(t.client.GetCurrentUserID())
}

func (t *TwitterLogin) refreshPINSetupState(ctx context.Context, warnMsg string) {
	needsPINSetup, err := t.detectPINSetupNeeded(ctx)
	if err != nil {
		t.User.Log.Warn().Err(err).Msg(warnMsg)
		return
	}
	t.needsPINSetup = needsPINSetup
}

func (t *TwitterLogin) detectPINSetupNeeded(ctx context.Context) (bool, error) {
	currentUserID := strings.TrimSpace(t.client.GetCurrentUserID())
	if currentUserID == "" {
		return false, ErrMissingUserID
	}
	publicKeysResp, err := t.client.GetPublicKeys(ctx, []string{currentUserID})
	if err != nil {
		return false, err
	}
	_, hasJuiceboxTokens := latestPublicKeyWithJuiceboxTokens(publicKeysResp)
	needsSetup := !hasJuiceboxTokens
	t.User.Log.Debug().
		Bool("has_juicebox_tokens", hasJuiceboxTokens).
		Bool("needs_pin_setup", needsSetup).
		Msg("Determined PIN setup state from GetPublicKeys")
	return needsSetup, nil
}

func latestPublicKeyWithJuiceboxTokens(data *response.GetPublicKeysResponse) (response.PublicKeyWithTokenMap, bool) {
	if data == nil || len(data.Data.UserResultsByRestIDs) == 0 {
		return response.PublicKeyWithTokenMap{}, false
	}
	withTokens := data.Data.UserResultsByRestIDs[0].Result.GetPublicKeys.PublicKeysWithTokenMap
	var latest response.PublicKeyWithTokenMap
	found := false
	for _, keyData := range withTokens {
		if len(keyData.TokenMap.TokenMap) == 0 {
			continue
		}
		if !found || methods.CompareSnowflake(keyData.PublicKeyWithMetadata.Version, latest.PublicKeyWithMetadata.Version) > 0 {
			latest = keyData
			found = true
		}
	}
	return latest, found
}

func resolveJuiceboxConfigAndTokens(tokenMap response.KeyStoreTokenMap) (string, map[string]string) {
	juiceboxConfigJSON := strings.TrimSpace(tokenMap.KeyStoreTokenMapJSON)
	authTokens := make(map[string]string, len(tokenMap.TokenMap))
	for _, entry := range tokenMap.TokenMap {
		realmID := strings.ToLower(strings.TrimSpace(entry.Key))
		token := strings.TrimSpace(entry.Value.Token)
		if realmID != "" && token != "" {
			authTokens[realmID] = token
		}
	}
	return juiceboxConfigJSON, authTokens
}

type juiceboxRegistrationChecker func(context.Context, string, map[string]string) error

func selectRegisteredJuiceboxKey(
	ctx context.Context,
	data *response.GetPublicKeysResponse,
	checkRegistration juiceboxRegistrationChecker,
) (response.PublicKeyWithTokenMap, bool, error) {
	if data == nil || len(data.Data.UserResultsByRestIDs) == 0 {
		return response.PublicKeyWithTokenMap{}, false, nil
	}

	candidates := slices.Clone(data.Data.UserResultsByRestIDs[0].Result.GetPublicKeys.PublicKeysWithTokenMap)
	slices.SortStableFunc(candidates, func(a, b response.PublicKeyWithTokenMap) int {
		return methods.CompareSnowflake(b.PublicKeyWithMetadata.Version, a.PublicKeyWithMetadata.Version)
	})

	hasCandidates := false
	for _, keyData := range candidates {
		configJSON, authTokens := resolveJuiceboxConfigAndTokens(keyData.TokenMap)
		if configJSON == "" || len(authTokens) == 0 {
			continue
		}
		hasCandidates = true
		err := checkRegistration(ctx, configJSON, authTokens)
		switch {
		case err == nil:
			return keyData, true, nil
		case errors.Is(err, juiceboxgo.ErrNotRegistered):
			continue
		default:
			return response.PublicKeyWithTokenMap{}, true, err
		}
	}
	if hasCandidates {
		return response.PublicKeyWithTokenMap{}, true, juiceboxgo.ErrNotRegistered
	}
	return response.PublicKeyWithTokenMap{}, false, nil
}

func (t *TwitterLogin) selectRegisteredJuiceboxKey(ctx context.Context, data *response.GetPublicKeysResponse) (response.PublicKeyWithTokenMap, bool, error) {
	logger := t.User.Log.With().Str("component", "juicebox").Logger()
	return selectRegisteredJuiceboxKey(ctx, data, func(ctx context.Context, configJSON string, authTokens map[string]string) error {
		return CheckJuiceboxRegistration(ctx, configJSON, authTokens, t.client.HTTP, logger)
	})
}

func validateRecoveredKey(name, key string) error {
	if key == "" {
		return nil
	}
	if _, err := crypto.ParsePrivateKeyScalar(key); err != nil {
		return fmt.Errorf("recovered invalid %s: %w", name, err)
	}
	return nil
}

func handleRecoverPasscodeError(err error) (*bridgev2.LoginStep, error, bool) {
	var recoverErr *juiceboxgo.RecoverError
	if !errors.As(err, &recoverErr) {
		return nil, nil, false
	}

	if recoverErr.GuessesRemaining == nil {
		return makePINStep(msgErrInvalidPasscode.Message(), false), nil, true
	}

	guessesLeft := *recoverErr.GuessesRemaining
	if guessesLeft > 0 {
		return makePINStep(msgErrInvalidPasscodeGuesses.Render(l10n.Params{"count": guessesLeft}), false), nil, true
	}

	return nil, ErrJuiceboxLocked, true
}

func mapCommonJuiceboxError(err error) error {
	switch {
	case twittermeow.IsClientHTTPError(err):
		return nil
	case errors.Is(err, juiceboxgo.ErrRateLimitExceeded):
		return ErrJuiceboxRateLimited
	case errors.Is(err, juiceboxgo.ErrInvalidAuth):
		return ErrJuiceboxInvalidAuth
	case errors.Is(err, juiceboxgo.ErrUpgradeRequired):
		return ErrJuiceboxUpgradeRequired
	case errors.Is(err, juiceboxgo.ErrTransient):
		return ErrJuiceboxTransient
	default:
		return nil
	}
}

func (t *TwitterLogin) bootstrapJuiceboxPIN(ctx context.Context, pin string) (*KeyBackupData, string, error) {
	bootstrapData, err := GenerateFirstTimePINBootstrapData()
	if err != nil {
		return nil, "", fmt.Errorf("failed to generate first-time key material: %w", err)
	}

	requestVersion := strconv.FormatInt(time.Now().UnixMilli(), 10)
	addResp, err := t.client.AddXChatPublicKey(ctx, &payload.AddXChatPublicKeyMutationVariables{
		Version:         requestVersion,
		GenerateVersion: true,
		PublicKey: payload.AddXChatPublicKeyInput{
			PublicKey:                  bootstrapData.PublicKeySPKI,
			SigningPublicKey:           bootstrapData.SigningPublicKeySPKI,
			IdentityPublicKeySignature: bootstrapData.IdentityPublicKeySignature,
			RegistrationMethod:         payload.AddXChatPublicKeyRegistrationMethodCustomPin,
		},
	})
	if err != nil {
		return nil, "", wrapTwitterLoginError(fmt.Errorf("failed to register xchat public key: %w", err))
	}
	if len(addResp.Errors) > 0 {
		return nil, "", fmt.Errorf("failed to register xchat public key: %s", addResp.Errors[0].Message)
	}

	juiceboxConfigJSON, authTokens := resolveJuiceboxConfigAndTokens(addResp.Data.UserAddPublicKey.TokenMap)
	if juiceboxConfigJSON == "" {
		return nil, "", fmt.Errorf("xchat public key registration returned empty juicebox config")
	}
	if len(authTokens) == 0 {
		return nil, "", fmt.Errorf("xchat public key registration returned no juicebox auth tokens")
	}

	signingKeyVersion := strings.TrimSpace(addResp.Data.UserAddPublicKey.Version)
	if signingKeyVersion == "" {
		return nil, "", fmt.Errorf("xchat public key registration returned empty key version")
	}

	juiceboxLogger := t.User.Log.With().Str("component", "juicebox").Logger()
	juiceboxLogger.Debug().
		Int("juicebox_config_len", len(juiceboxConfigJSON)).
		Int("auth_tokens_count", len(authTokens)).
		Int("max_guess_count", addResp.Data.UserAddPublicKey.TokenMap.MaxGuessCount).
		Msg("Juicebox bootstrap parameters")

	err = RegisterSecretToJuicebox(
		ctx,
		juiceboxConfigJSON,
		authTokens,
		pin,
		"",
		bootstrapData.RawSecret,
		addResp.Data.UserAddPublicKey.TokenMap.MaxGuessCount,
		t.client.HTTP,
		juiceboxLogger,
	)
	if err != nil {
		if mappedErr := mapCommonJuiceboxError(err); mappedErr != nil {
			return nil, "", mappedErr
		}
		return nil, "", fmt.Errorf("failed to bootstrap juicebox secret: %w", err)
	}

	return &KeyBackupData{
		SecretKey:  bootstrapData.SecretKey,
		SigningKey: bootstrapData.SigningKey,
	}, signingKeyVersion, nil
}

func (t *TwitterLogin) recoverJuiceboxPIN(
	ctx context.Context,
	pin string,
	keyData response.PublicKeyWithTokenMap,
) (*KeyBackupData, string, *bridgev2.LoginStep, error) {
	juiceboxConfigJSON, authTokens := resolveJuiceboxConfigAndTokens(keyData.TokenMap)
	if juiceboxConfigJSON == "" || len(authTokens) == 0 {
		return nil, "", nil, ErrJuiceboxNotRegistered
	}

	juiceboxLogger := t.User.Log.With().Str("component", "juicebox").Logger()
	juiceboxLogger.Debug().
		Int("juicebox_config_len", len(juiceboxConfigJSON)).
		Int("auth_tokens_count", len(authTokens)).
		Msg("Juicebox recovery parameters")

	keys, err := RecoverKeysFromJuicebox(ctx, juiceboxConfigJSON, authTokens, pin, "", t.client.HTTP, juiceboxLogger)
	if err != nil {
		if retryStep, handledErr, handled := handleRecoverPasscodeError(err); handled {
			return nil, "", retryStep, handledErr
		}
		if mappedErr := mapCommonJuiceboxError(err); mappedErr != nil {
			return nil, "", nil, mappedErr
		}
		if errors.Is(err, juiceboxgo.ErrNotRegistered) {
			return nil, "", nil, ErrJuiceboxNotRegistered
		}
		return nil, "", nil, fmt.Errorf("failed to recover keys: %w", err)
	}

	// SigningKeyVersion comes from the API response, not Juicebox (binary data doesn't include it).
	return keys, keyData.PublicKeyWithMetadata.Version, nil, nil
}

func (t *TwitterLogin) SubmitUserInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	if _, ok := input["pin"]; ok {
		step, err := t.submitPINInput(ctx, input)
		if err != nil && twittermeow.IsClientHTTPError(err) {
			log := t.log()
			log.Warn().Err(err).Msg("Login client failed to execute a proxied request during PIN setup")
			return makePINStep(msgErrClientHTTPFailure.Message(), t.needsPINSetup), nil
		}
		return step, err
	}
	if _, ok := input[loginFieldAuthMethod]; ok {
		return t.mapClientHTTPFailure(t.submitWebAuthMethodInput(ctx, input))
	}
	if _, ok := input[loginFieldVerificationCode]; ok {
		return t.mapClientHTTPFailure(t.submitWebVerificationInput(ctx, input))
	}
	if _, ok := input[loginFieldIdentifier]; ok || input[loginFieldPassword] != "" {
		return t.mapClientHTTPFailure(t.submitCredentialsInput(ctx, input))
	}
	if t.webLoginChallenge != nil {
		return t.mapClientHTTPFailure(t.submitWebVerificationInput(ctx, input))
	}
	return nil, ErrMissingLoginInput.WithLoginErrorKind(mautrix.LoginErrorKindInternal)
}

func (t *TwitterLogin) submitCredentialsInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	identifier := strings.TrimSpace(input[loginFieldIdentifier])
	password := input[loginFieldPassword]
	if identifier == "" || password == "" {
		return nil, ErrMissingLoginInput
	}

	t.resetWebLoginState()
	t.webLoginIdentifier = identifier
	t.webLoginPassword = password
	if t.browserHeaders.UserAgent == "" {
		return t.makeBrowserIdentityStep(), nil
	}
	return t.startCredentialsLogin(ctx)
}

func (t *TwitterLogin) Wait(ctx context.Context) (*bridgev2.LoginStep, error) {
	if t.waitingForBrowserIdentity || !t.hasPendingWebLoginInput() {
		return nil, ErrMissingLoginInput.WithLoginErrorKind(mautrix.LoginErrorKindInternal)
	}
	return t.mapClientHTTPFailure(t.startCredentialsLogin(ctx))
}

// applyLoginProxy doesn't call the proxy lookup when login requests go through the user's device.
func (t *TwitterLogin) applyLoginProxy(ctx context.Context, client *twittermeow.Client) error {
	if t.loginHTTPTransport != nil {
		return t.tc.initProxy(client)
	}
	return t.tc.applyProxy(ctx, client, "login")
}

func (t *TwitterLogin) startCredentialsLogin(ctx context.Context) (*bridgev2.LoginStep, error) {
	client := t.newLoginClient()
	if err := t.applyLoginProxy(ctx, client); err != nil {
		return nil, err
	}
	t.webLogin = twittermeow.NewWebLoginSession(client)

	result, err := t.webLogin.Start(ctx)
	if err != nil {
		return nil, webLoginFailureError(err)
	}
	return t.continueStartedCredentialsLogin(ctx, result)
}

func (t *TwitterLogin) continueStartedCredentialsLogin(ctx context.Context, result *twittermeow.WebLoginResult) (*bridgev2.LoginStep, error) {
	if result.Status != twittermeow.WebLoginStatusNeedsIdentifier {
		return t.handleWebLoginResult(ctx, result)
	}
	if t.webLoginSSOResponse != "" {
		if !t.webLogin.UsesJetfuel() {
			return t.restartStep(msgErrSSOUnavailable.Message()), nil
		}
		t.webLoginCastleStage = webLoginCastleStageSSO
		return t.makeWebLoginCastleTokenStep(l10n.Message{}), nil
	}
	if t.webLogin.UsesJetfuel() {
		return t.startWebCastleLogin(), nil
	}

	result, err := t.webLogin.SubmitCredentials(ctx, t.webLoginIdentifier, t.webLoginPassword)
	if err != nil {
		return t.handleWebLoginCredentialsError(err)
	}
	return t.handleWebLoginResult(ctx, result)
}

func (t *TwitterLogin) startWebCastleLogin() *bridgev2.LoginStep {
	t.webLoginCastleStage = webLoginCastleStageIdentifier
	return t.makeWebLoginCastleTokenStep(l10n.Message{})
}

func (t *TwitterLogin) hasPendingWebLoginInput() bool {
	return t.webLoginSSOResponse != "" || (t.webLoginIdentifier != "" && t.webLoginPassword != "")
}

func (t *TwitterLogin) isWaitingForWebLoginCastleToken() bool {
	return t.webLogin != nil && t.webLoginCastleStage != "" && t.hasPendingWebLoginInput()
}

func (t *TwitterLogin) submitWebCastleTokenInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	if !t.isWaitingForWebLoginCastleToken() {
		t.webLoginCastleStage = ""
		return t.restartStep(msgErrSessionExpired.Message()), nil
	}
	castleTokens, err := decodeCastleTokenBatchInput(input)
	if err != nil {
		return t.makeWebLoginCastleTokenStep(msgErrWebviewInvalidToken.Message()), nil
	}
	if len(castleTokens) == 0 {
		return t.makeWebLoginCastleTokenStep(msgErrWebviewNoToken.Message()), nil
	}
	client := t.webLogin.Client()
	if t.browserHeaders.UserAgent != "" && strings.TrimSpace(input[loginFieldBrowserUserAgent]) != t.browserHeaders.UserAgent {
		t.clearWebLoginInputs()
		return nil, ErrWebLoginFailed.WithMessage("The X webview could not use the detected browser fingerprint. Try again.").
			WithLoginErrorKind(mautrix.LoginErrorKindInternal)
	}
	if !client.SetBrowserHeaders(browserHeadersFromInput(input)) {
		return t.makeWebLoginCastleTokenStep(msgErrWebviewInvalidFingerprint.Message()), nil
	}
	t.browserHeaders = client.GetBrowserHeaders()
	client.SetCookies(castleWebviewCookies(input))
	client.SetNextJetfuelCastleTokens(castleTokens)
	preludeIDs := make([]string, 0, preludeDispatchIDBatchSize)
	for index := 1; index <= preludeDispatchIDBatchSize; index++ {
		if id := strings.TrimSpace(input[preludeDispatchIDFieldID(index)]); id != "" {
			preludeIDs = append(preludeIDs, id)
		}
	}
	isWebviewSubmit := t.webLoginWebviewSubmit != nil &&
		(t.webLoginCastleStage == webLoginCastleStageAuthMethod || t.webLoginCastleStage == webLoginCastleStageLoginAcid)
	if !isWebviewSubmit || len(preludeIDs) > 0 {
		client.SetNextJetfuelPreludeDispatchIDs(preludeIDs)
	}
	if isWebviewSubmit {
		cookies := make(map[string]string)
		for _, name := range jetfuelWebviewCookieNames(client) {
			if value := strings.TrimSpace(input[name]); value != "" {
				cookies[name] = value
			}
		}
		client.ReplaceCookies(cookies)
		if t.webLoginCastleStage == webLoginCastleStageLoginAcid {
			return t.finishWebviewLoginAcidSubmit(ctx, input)
		}
		return t.finishWebviewAuthMethodSubmit(ctx, input)
	}
	return t.continueWebCastleLogin(ctx)
}

func (t *TwitterLogin) finishWebviewAuthMethodSubmit(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	methodID := t.webLoginAuthMethod
	t.webLoginWebviewSubmit = nil
	t.webLoginAuthMethod = ""
	t.webLoginCastleStage = ""
	status := strings.TrimSpace(input[loginFieldWebviewSubmitStatus])
	body, err := base64.StdEncoding.DecodeString(strings.TrimSpace(input[loginFieldWebviewSubmitBody]))
	if status != "200" || err != nil || len(body) == 0 {
		zerolog.Ctx(ctx).Warn().
			Str("status", status).
			Int("body_length", len(input[loginFieldWebviewSubmitBody])).
			Msg("Client webview did not return the X text message request response")
		return makeAuthMethodStep(t.webLoginMethods, msgErrSMSRequestFailed.Message()), nil
	}
	result, err := t.webLogin.SubmitWebviewAuthMethodResponse(ctx, methodID, body)
	if err != nil {
		logWebCastleFailure(ctx, webLoginCastleStageAuthMethod, err)
		return handleWebLoginAuthMethodError(t.webLoginMethods, err)
	}
	return t.handleWebLoginResult(ctx, result)
}

func (t *TwitterLogin) finishWebviewLoginAcidSubmit(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	t.webLoginWebviewSubmit = nil
	t.webLoginCastleStage = ""
	body, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(input[loginFieldWebviewSubmitBody]))
	result, err := t.webLogin.SubmitWebviewLoginAcidResponse(ctx, strings.TrimSpace(input[loginFieldWebviewSubmitStatus]), body)
	if err != nil {
		logWebCastleFailure(ctx, webLoginCastleStageLoginAcid, err)
		return t.switchToCookieLogin(msgErrUseXSignInPageForStep.Message()), nil
	}
	return t.handleWebLoginResult(ctx, result)
}

func browserHeadersFromInput(input map[string]string) twittermeow.BrowserHeaders {
	return twittermeow.BrowserHeaders{
		UserAgent:      input[loginFieldBrowserUserAgent],
		SecCHUserAgent: input[loginFieldBrowserSecCHUA],
		SecCHPlatform:  input[loginFieldBrowserPlatform],
		SecCHMobile:    input[loginFieldBrowserMobile],
	}
}

func decodeCastleTokenBatchInput(input map[string]string) ([]string, error) {
	tokens := make([]string, 0, castleTokenBatchSize)
	seen := make(map[string]struct{}, castleTokenBatchSize)
	for index := 1; index <= castleTokenBatchSize; index++ {
		token, err := decodeCastleTokenInput(input[castleTokenFieldID(index)])
		if err != nil {
			return nil, err
		}
		if token == "" {
			continue
		}
		if len(token) < 128 || len(token) > 20000 {
			return nil, fmt.Errorf("invalid Castle token length")
		}
		if _, ok := seen[token]; ok {
			continue
		}
		seen[token] = struct{}{}
		tokens = append(tokens, token)
	}
	return tokens, nil
}

func (t *TwitterLogin) continueWebCastleLogin(ctx context.Context) (*bridgev2.LoginStep, error) {
	for attempts := 0; attempts < castleTokenBatchSize; attempts++ {
		stage := t.webLoginCastleStage
		zerolog.Ctx(ctx).Debug().
			Str("stage", stage).
			Bool("castle_token_available", t.webLogin.Client().HasNextJetfuelCastleToken()).
			Msg("Processing X Jetfuel Castle stage")

		var (
			result *twittermeow.WebLoginResult
			err    error
		)
		switch stage {
		case webLoginCastleStageIdentifier:
			result, err = t.webLogin.SubmitIdentifier(ctx, t.webLoginIdentifier)
			if errors.Is(err, twittermeow.ErrJetfuelIdentifierNoSupportedAction) {
				t.webLoginCastleStage = webLoginCastleStageCombined
				continue
			}
		case webLoginCastleStageSSO:
			result, err = t.webLogin.SubmitSSO(ctx, t.ssoProvider, t.webLoginSSOResponse)
		case webLoginCastleStagePassword:
			result, err = t.webLogin.SubmitPassword(ctx, t.webLoginPassword)
		case webLoginCastleStageCombined:
			result, err = t.webLogin.SubmitCombinedCredentials(ctx, t.webLoginIdentifier, t.webLoginPassword)
		case webLoginCastleStageBeginTwoFactor:
			result, err = t.webLogin.SubmitPendingTwoFactor(ctx)
		case webLoginCastleStageAuthMethod:
			methodID := t.webLoginAuthMethod
			if methodID == "" {
				t.webLoginCastleStage = ""
				return makeAuthMethodStep(t.webLoginMethods, msgErrChooseVerificationMethod.Message()), nil
			}
			result, err = t.webLogin.SubmitAuthMethod(ctx, methodID)
		case webLoginCastleStageText:
			text := t.webLoginText
			if text == "" {
				t.webLoginCastleStage = ""
				return makeVerificationStep(t.webLoginChallenge, msgErrEnterVerificationCode.Message()), nil
			}
			result, err = t.webLogin.SubmitText(ctx, text)
		default:
			t.webLoginCastleStage = ""
			return t.restartStep(msgErrSessionExpired.Message()), nil
		}
		if err != nil {
			if errors.Is(err, twittermeow.ErrJetfuelCastleTokenRequired) {
				if stage == webLoginCastleStagePassword || stage == webLoginCastleStageText {
					t.webLoginCastleStage = webLoginCastleStageBeginTwoFactor
					continue
				}
				return t.makeWebLoginCastleTokenStep(msgErrFreshTokenNeeded.Message()), nil
			}
			logWebCastleFailure(ctx, stage, err)
			t.webLoginCastleStage = ""
			return t.handleWebCastleStageError(stage, err)
		}
		if stage == webLoginCastleStageAuthMethod {
			t.webLoginAuthMethod = ""
		}
		if stage == webLoginCastleStageText {
			t.webLoginText = ""
		}
		if result != nil && result.Status == twittermeow.WebLoginStatusNeedsPassword && t.webLoginPassword != "" {
			t.webLoginCastleStage = webLoginCastleStagePassword
			if !t.webLogin.Client().HasNextJetfuelCastleToken() {
				return t.makeWebLoginCastleTokenStep(msgErrFreshTokenNeeded.Message()), nil
			}
			continue
		}
		t.webLoginCastleStage = ""
		return t.handleWebLoginResult(ctx, result)
	}
	return t.makeWebLoginCastleTokenStep(msgErrFreshTokenNeeded.Message()), nil
}

func logWebCastleFailure(ctx context.Context, stage string, err error) {
	event := zerolog.Ctx(ctx).Debug().Str("stage", stage)
	var webErr *twittermeow.WebLoginError
	switch {
	case errors.As(err, &webErr):
		event = event.Str("error_kind", "x_response").Int("error_code", webErr.Code)
	case errors.Is(err, twittermeow.ErrWebLoginPasswordRejected):
		event = event.Str("error_kind", "password_rejected")
	case errors.Is(err, twittermeow.ErrWebLoginUnexpectedSubtask):
		event = event.Str("error_kind", "unsupported_response")
	default:
		event = event.Str("error_kind", "request")
	}
	event.Msg("X Jetfuel Castle stage failed")
}

func (t *TwitterLogin) handleWebCastleStageError(stage string, err error) (*bridgev2.LoginStep, error) {
	switch stage {
	case webLoginCastleStageIdentifier, webLoginCastleStagePassword, webLoginCastleStageCombined:
		return t.handleWebLoginCredentialsError(err)
	case webLoginCastleStageText:
		return handleWebLoginVerificationError(t.webLoginChallenge, err)
	case webLoginCastleStageAuthMethod:
		return handleWebLoginAuthMethodError(t.webLoginMethods, err)
	default:
		return nil, webLoginFailureError(err)
	}
}

func castleWebviewCookies(input map[string]string) map[string]string {
	out := make(map[string]string)
	for _, name := range castleTokenCookieNames {
		if value := strings.TrimSpace(input[name]); value != "" {
			out[name] = value
		}
	}
	return out
}

func (t *TwitterLogin) submitWebAuthMethodInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	if t.webLogin == nil {
		t.webLoginMethods = nil
		return t.restartStep(msgErrSessionExpired.Message()), nil
	}
	methodID := strings.TrimSpace(input[loginFieldAuthMethod])
	if methodID == "" {
		return nil, ErrMissingLoginInput
	}
	freshPrelude := false
	if method, ok := findWebLoginAuthMethod(t.webLoginMethods, methodID); ok {
		methodID = method.ID
		if methodID == "" {
			methodID = method.Name
		}
		freshPrelude = method.Kind == twittermeow.WebLoginAuthMethodKindSMS && t.webLogin.Client().JetfuelCastleTokenInfo().HasPrelude()
	}
	if t.webLogin.UsesJetfuel() {
		t.webLoginAuthMethod = methodID
		t.webLoginCastleStage = webLoginCastleStageAuthMethod
		t.webLoginWebviewSubmit = nil
		if freshPrelude {
			submit, err := t.webLogin.PrepareWebviewAuthMethodSubmit(methodID)
			if err != nil {
				t.webLoginCastleStage = ""
				return handleWebLoginAuthMethodError(t.webLoginMethods, err)
			}
			t.webLoginWebviewSubmit = submit
		}
		if !freshPrelude && t.webLogin.Client().HasNextJetfuelCastleToken() {
			return t.continueWebCastleLogin(ctx)
		}
		return t.makeWebLoginCastleTokenStep(l10n.Message{}), nil
	}
	result, err := t.webLogin.SubmitAuthMethod(ctx, methodID)
	if err != nil {
		return nil, webLoginFailureError(err)
	}
	return t.handleWebLoginResult(ctx, result)
}

func findWebLoginAuthMethod(methods []twittermeow.WebLoginAuthMethod, selected string) (twittermeow.WebLoginAuthMethod, bool) {
	selected = normalizeLoginChoice(selected)
	for _, method := range methods {
		if normalizeLoginChoice(method.ID) == selected || normalizeLoginChoice(method.Name) == selected {
			return method, true
		}
	}
	return twittermeow.WebLoginAuthMethod{}, false
}

func normalizeLoginChoice(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.ReplaceAll(value, " ", "")
	value = strings.ReplaceAll(value, "_", "")
	value = strings.ReplaceAll(value, "-", "")
	value = strings.ReplaceAll(value, ".", "")
	return value
}

func (t *TwitterLogin) submitWebVerificationInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	if t.webLogin == nil {
		t.webLoginChallenge = nil
		t.webLoginPassword = ""
		t.webLoginMethods = nil
		return t.restartStep(msgErrSessionExpired.Message()), nil
	}
	text := strings.TrimSpace(input[loginFieldVerificationCode])
	if text == "" {
		return nil, ErrMissingLoginInput
	}
	if t.webLogin.UsesJetfuel() {
		t.webLoginText = text
		t.webLoginCastleStage = webLoginCastleStageText
		if t.webLogin.Client().HasNextJetfuelCastleToken() {
			return t.continueWebCastleLogin(ctx)
		}
		return t.makeWebLoginCastleTokenStep(l10n.Message{}), nil
	}
	result, err := t.webLogin.SubmitText(ctx, text)
	if err != nil {
		return handleWebLoginVerificationError(t.webLoginChallenge, err)
	}
	if result.Status == twittermeow.WebLoginStatusNeedsPassword && t.webLoginPassword != "" {
		if t.webLogin.UsesJetfuel() {
			t.webLoginCastleStage = webLoginCastleStagePassword
			return t.makeWebLoginCastleTokenStep(l10n.Message{}), nil
		}
		result, err = t.webLogin.SubmitPassword(ctx, t.webLoginPassword)
		if err != nil {
			return t.handleWebLoginCredentialsError(err)
		}
	}
	return t.handleWebLoginResult(ctx, result)
}

func (t *TwitterLogin) handleWebLoginResult(ctx context.Context, result *twittermeow.WebLoginResult) (*bridgev2.LoginStep, error) {
	if result == nil {
		return t.restartStep(msgErrNoLoginStep.Message()), nil
	}
	switch result.Status {
	case twittermeow.WebLoginStatusComplete:
		return t.completeWebLogin(ctx)
	case twittermeow.WebLoginStatusNeedsAuthMethod:
		if len(result.AuthMethods) == 0 {
			return t.restartStep(msgErrNoAuthMethods.Message()), nil
		}
		t.webLoginChallenge = nil
		t.webLoginMethods = result.AuthMethods
		return makeAuthMethodStep(result.AuthMethods, l10n.Message{}), nil
	case twittermeow.WebLoginStatusNeedsText:
		t.webLoginChallenge = result.Challenge
		t.webLoginMethods = nil
		return makeVerificationStep(result.Challenge, l10n.Message{}), nil
	case twittermeow.WebLoginStatusNeedsPassword:
		if t.webLogin != nil && t.webLoginPassword != "" {
			if t.webLogin.UsesJetfuel() {
				t.webLoginCastleStage = webLoginCastleStagePassword
				return t.makeWebLoginCastleTokenStep(l10n.Message{}), nil
			}
			next, err := t.webLogin.SubmitPassword(ctx, t.webLoginPassword)
			if err != nil {
				return t.handleWebLoginCredentialsError(err)
			}
			if next != nil && next.Status != twittermeow.WebLoginStatusNeedsPassword {
				return t.handleWebLoginResult(ctx, next)
			}
		}
		return t.restartStep(msgErrNeedsPassword.Message()), nil
	case twittermeow.WebLoginStatusNeedsIdentifier:
		return t.restartStep(msgErrNeedsIdentifier.Message()), nil
	default:
		t.User.Log.Warn().
			Str("subtask_id", result.CurrentSubtaskID).
			Str("status", string(result.Status)).
			Msg("X returned unsupported login subtask")
		if result.CurrentSubtaskID == twittermeow.WebLoginSubtaskJetfuelLoginAcidGate {
			if submit := t.webLogin.PrepareWebviewLoginAcidSubmit(); submit != nil {
				t.webLoginCastleStage = webLoginCastleStageLoginAcid
				t.webLoginWebviewSubmit = submit
				return t.makeWebLoginCastleTokenStep(l10n.Message{}), nil
			}
			return t.switchToCookieLogin(msgErrUseXSignInPageForStep.Message()), nil
		}
		if result.CurrentSubtaskID == twittermeow.WebLoginSubtaskJetfuelUnsupportedResponse && t.ssoProvider == "" {
			return t.switchToCookieLogin(msgErrUseXSignInPageForStep.Message()), nil
		}
		return t.restartStep(webLoginUnsupportedInstructions(result)), nil
	}
}

func (t *TwitterLogin) switchToCookieLogin(errorLine l10n.Message) *bridgev2.LoginStep {
	t.resetWebLoginState()
	t.useCookieLogin = true
	t.browserHeaders = twittermeow.BrowserHeaders{}
	return makeCookiesStep(errorLine)
}

func webLoginUnsupportedInstructions(result *twittermeow.WebLoginResult) l10n.Message {
	if result != nil && result.Challenge != nil {
		description := strings.TrimSpace(result.Challenge.Description)
		if description != "" {
			return l10n.Unlocalized(description)
		}
	}
	return msgErrUnsupportedChallenge.Message()
}

func (t *TwitterLogin) handleWebLoginCredentialsError(err error) (*bridgev2.LoginStep, error) {
	var webErr *twittermeow.WebLoginError
	if errors.As(err, &webErr) && webErr.Code == 399 {
		log := t.log()
		log.Warn().Err(err).Msg("X refused the password login, switching to cookie login")
		return t.switchToCookieLogin(msgErrUseXSignInPage.Message()), nil
	}
	if isWebLoginCredentialsInputError(err) {
		return makeCredentialsStep(webLoginErrorInstructions(err)), nil
	}
	return nil, webLoginFailureError(err)
}

func handleWebLoginVerificationError(challenge *twittermeow.WebLoginChallenge, err error) (*bridgev2.LoginStep, error) {
	if isWebLoginVerificationInputError(err) {
		return makeVerificationStep(challenge, webLoginErrorInstructions(err)), nil
	}
	return nil, webLoginFailureError(err)
}

func handleWebLoginAuthMethodError(methods []twittermeow.WebLoginAuthMethod, err error) (*bridgev2.LoginStep, error) {
	if errors.Is(err, twittermeow.ErrWebLoginUnsupportedAuthMethod) {
		return makeAuthMethodStep(methods, webLoginErrorInstructions(err)), nil
	}
	if errors.Is(err, twittermeow.ErrWebLoginMissingAuthMethodState) {
		return makeCredentialsStep(webLoginErrorInstructions(err)), nil
	}
	var webErr *twittermeow.WebLoginError
	if errors.As(err, &webErr) && webErr.Code == 0 {
		return makeAuthMethodStep(methods, webLoginErrorInstructions(err)), nil
	}
	return nil, webLoginFailureError(err)
}

func isWebLoginCredentialsInputError(err error) bool {
	if errors.Is(err, twittermeow.ErrWebLoginPasswordRejected) {
		return true
	}
	var webErr *twittermeow.WebLoginError
	if !errors.As(err, &webErr) {
		return false
	}
	msg := strings.ToLower(strings.TrimSpace(webErr.Message))
	if webErr.Code != 32 {
		return false
	}
	return strings.Contains(msg, "wrong password") ||
		strings.Contains(msg, "incorrect password") ||
		strings.Contains(msg, "invalid password") ||
		strings.Contains(msg, "password you entered") ||
		strings.Contains(msg, "password is incorrect") ||
		strings.Contains(msg, "username and password") && strings.Contains(msg, "did not match") ||
		strings.Contains(msg, "invalid username or password") ||
		strings.Contains(msg, "invalid credentials") ||
		strings.Contains(msg, "missing_account") ||
		strings.Contains(msg, "not registered")
}

func isWebLoginVerificationInputError(err error) bool {
	var webErr *twittermeow.WebLoginError
	if !errors.As(err, &webErr) {
		return false
	}
	msg := strings.ToLower(strings.TrimSpace(webErr.Message))
	return strings.Contains(msg, "wrong code") ||
		strings.Contains(msg, "couldn't send you a text message") ||
		strings.Contains(msg, "incorrect code") ||
		strings.Contains(msg, "invalid code") ||
		strings.Contains(msg, "code is incorrect") ||
		strings.Contains(msg, "verification code") && strings.Contains(msg, "incorrect") ||
		strings.Contains(msg, "authentication code") && strings.Contains(msg, "incorrect")
}

func webLoginFailureError(err error) error {
	if err == nil {
		return ErrWebLoginFailed
	}
	if twittermeow.IsClientHTTPError(err) {
		// RespError can't wrap a cause, so pass the error through untouched and let
		// mapClientHTTPFailure turn it into a retry step.
		return err
	}
	return ErrWebLoginFailed.WithMessage(webLoginErrorInstructions(err).Text).WithInternalError(err).WithLoginErrorKind(webLoginFailureKind(err))
}

func webLoginFailureKind(err error) mautrix.LoginErrorKind {
	var webErr *twittermeow.WebLoginError
	if errors.As(err, &webErr) {
		switch webErr.Code {
		case 88, 226:
			return mautrix.LoginErrorKindRemoteLimit
		case 64, 326:
			return mautrix.LoginErrorKindUserAccount
		}
	}
	switch {
	case errors.Is(err, twittermeow.ErrCloudflareChallenge),
		errors.Is(err, twittermeow.ErrCloudflareRateLimited),
		errors.Is(err, twittermeow.ErrRatelimitExceeded):
		return mautrix.LoginErrorKindRemoteLimit
	case errors.Is(err, twittermeow.ErrWebLoginPasswordRejected):
		return mautrix.LoginErrorKindUserInput
	case errors.Is(err, twittermeow.ErrWebLoginUnexpectedSubtask),
		errors.Is(err, twittermeow.ErrWebLoginUnsupportedAuthMethod):
		return mautrix.LoginErrorKindUnsupported
	default:
		return ""
	}
}

func (t *TwitterLogin) completeWebLogin(ctx context.Context) (*bridgev2.LoginStep, error) {
	if t.webLogin == nil || t.webLogin.Client() == nil {
		return t.restartStep(msgErrSessionExpired.Message()), nil
	}
	client := t.webLogin.Client()
	profile, err := client.LoadMessagesPage(ctx)
	if errors.Is(err, twittermeow.ErrAccountAccessRequired) {
		t.clearWebLoginInputs()
		return t.makeAccountAccessStep(client)
	} else if err != nil {
		return nil, wrapTwitterLoginError(err)
	}
	t.client = client
	t.profile = profile
	if _, err = t.ensureClientForPIN(ctx); err != nil {
		log := t.log()
		log.Warn().Err(err).Msg("Native login did not resolve an X user ID, restarting login")
		t.resetPINClientForLoginRetry()
		t.resetWebLoginState()
		return t.restartStep(msgErrAccountIDUnreadable.Message()), nil
	}
	t.persistClientCookiesAndUserID()
	t.refreshPINSetupState(ctx, "Failed to determine PIN setup state after native login, using recovery prompt")
	// Keep the login-scoped transport available through PIN setup. In particular,
	// first-time setup must route AddXChatPublicKey through the user's device.
	t.clearWebLoginInputs()

	return makePINStep(l10n.Message{}, t.needsPINSetup), nil
}

func webLoginErrorInstructions(err error) l10n.Message {
	if err == nil {
		return msgErrLoginRejected.Message()
	}
	var webErr *twittermeow.WebLoginError
	if errors.As(err, &webErr) {
		switch webErr.Code {
		case 32, 64, 89, 99:
			return msgErrBadCredentials.Message()
		case 88, 226, 326, 399:
			return msgErrRateLimited.Message()
		default:
			msg := strings.TrimSpace(webErr.Message)
			if msg == "" {
				return msgErrLoginRejected.Message()
			}
			return msgErrLoginRejectedWithReason.Render(l10n.Params{"reason": l10n.Unlocalized(msg)})
		}
	}
	if errors.Is(err, twittermeow.ErrWebLoginPasswordRejected) {
		return msgErrPasswordRejected.Message()
	}
	if errors.Is(err, twittermeow.ErrWebLoginUnexpectedSubtask) {
		return msgErrUnsupportedChallenge.Message()
	}
	if errors.Is(err, twittermeow.ErrWebLoginUnsupportedAuthMethod) {
		return msgErrAuthMethodUnavailable.Message()
	}
	if errors.Is(err, twittermeow.ErrWebLoginMissingAuthMethodState) {
		return msgErrAuthMethodExpired.Message()
	}
	msg := strings.TrimSpace(err.Error())
	if msg == "" {
		return msgErrLoginRejected.Message()
	}
	return msgErrLoginFailed.Render(l10n.Params{"error": l10n.Unlocalized(msg)})
}

func (t *TwitterLogin) submitPINInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	pin, err := parsePINInput(input)
	if err != nil {
		return nil, err
	}

	currentUserID, err := t.ensureClientForPIN(ctx)
	if err != nil {
		return nil, err
	}
	restoreDefaultTransport := t.attachLoginHTTPTransportForPIN()
	defer restoreDefaultTransport()
	t.persistClientCookiesAndUserID()

	// Get recovery config from X API
	publicKeysResp, err := t.client.GetPublicKeys(ctx, []string{currentUserID})
	if err != nil {
		return nil, wrapTwitterLoginError(fmt.Errorf("failed to get public keys: %w", err))
	}

	var (
		keys              *KeyBackupData
		signingKeyVersion string
	)

	keyData, hasJuiceboxCandidates, selectionErr := t.selectRegisteredJuiceboxKey(ctx, publicKeysResp)
	needsPINSetup := !hasJuiceboxCandidates
	t.needsPINSetup = needsPINSetup
	if needsPINSetup {
		keys, signingKeyVersion, err = t.bootstrapJuiceboxPIN(ctx, pin)
		if err != nil {
			return nil, err
		}
	} else {
		if selectionErr != nil {
			if mappedErr := mapCommonJuiceboxError(selectionErr); mappedErr != nil {
				return nil, mappedErr
			}
			if errors.Is(selectionErr, juiceboxgo.ErrNotRegistered) {
				return nil, ErrJuiceboxNotRegistered
			}
			return nil, wrapTwitterLoginError(fmt.Errorf("failed to select registered juicebox key: %w", selectionErr))
		}
		var retryStep *bridgev2.LoginStep
		keys, signingKeyVersion, retryStep, err = t.recoverJuiceboxPIN(ctx, pin, keyData)
		if err != nil {
			return nil, err
		}
		if retryStep != nil {
			return retryStep, nil
		}
	}

	t.SecretKey = keys.SecretKey
	t.SigningKey = keys.SigningKey
	t.SigningKeyVersion = signingKeyVersion

	if err := validateRecoveredKey("secret key", t.SecretKey); err != nil {
		return nil, err
	}
	if err := validateRecoveredKey("signing key", t.SigningKey); err != nil {
		return nil, err
	}

	meta := &UserLoginMetadata{
		Cookies:           t.Cookies,
		SecretKey:         t.SecretKey,
		SigningKey:        t.SigningKey,
		SigningKeyVersion: t.SigningKeyVersion,
	}
	if browserHeaders := t.client.GetBrowserHeaders(); browserHeaders.UserAgent != "" {
		meta.BrowserHeaders = &browserHeaders
	}

	// If this is a migration, mark it and flag for full encrypted room sync
	if t.isMigration {
		now := time.Now()
		meta.MigratedAt = &now
		meta.PendingEncryptedSync = true
		meta.Session = nil          // Clear cached session to force full resync
		meta.MaxUserSequenceID = "" // Reset sequence ID to fetch all messages
		t.User.Log.Info().Msg("Migration: flagged for full encrypted room backfill")
	}

	// The client becomes persistent in NewLogin below, so detach the login-scoped
	// transport before exposing it to the long-lived bridge client.
	usedDeviceTransport := t.loginHTTPTransport != nil
	t.finishLoginHTTPTransport()
	if usedDeviceTransport {
		if err := t.tc.applyProxy(ctx, t.client, "login"); err != nil {
			t.User.Log.Warn().Err(err).Msg("Failed to set proxy after device login, requests are blocked until connect sets it")
		}
	}

	remoteProfile := &status.RemoteProfile{
		Username: strings.TrimSpace(t.profile.ScreenName),
		Name:     strings.TrimSpace(t.profile.Name),
	}
	id := MakeUserLoginID(currentUserID)
	ul, err := t.User.NewLogin(
		ctx,
		&database.UserLogin{
			ID:            id,
			Metadata:      meta,
			RemoteName:    remoteProfile.Username,
			RemoteProfile: *remoteProfile,
		},
		&bridgev2.NewLoginParams{
			DeleteOnConflict:  true,
			DontReuseExisting: false,
			LoadUserLogin: func(ctx context.Context, login *bridgev2.UserLogin) error {
				if t.client != nil {
					t.client.SetKeyStore(newUserLoginKeyStore(login, t.tc))
				}
				t.client.Logger = login.Log.With().Str("component", "twitter_client").Logger()
				login.Client = NewTwitterClient(login, t.tc, t.client)
				return nil
			},
		},
	)
	if err != nil {
		return nil, err
	}

	if profile := t.profile; profile.AvatarURL != "" {
		now := time.Now()
		loginUser := &types.User{
			IDStr:                currentUserID,
			ScreenName:           profile.ScreenName,
			Name:                 profile.Name,
			ProfileImageURLHTTPS: profile.AvatarURL,
		}
		client := ul.Client.(*TwitterClient)
		client.cacheUserForID(currentUserID, loginUser, now, true)
		updatedProfile := client.makeXChatRemoteProfile(ctx, loginUser, now)
		if ul.UserLogin.RemoteName != updatedProfile.Username || ul.UserLogin.RemoteProfile != *updatedProfile {
			err := ul.Client.(*TwitterClient).saveUserLogin(ctx, func(*UserLoginMetadata) {
				ul.UserLogin.RemoteName = updatedProfile.Username
				ul.UserLogin.RemoteProfile = *updatedProfile
			})
			if err != nil {
				t.User.Log.Warn().Err(err).Msg("Failed to save login profile after syncing avatar")
			}
		}
	}

	go func(ctx context.Context, client *TwitterClient) {
		client.DoConnect(ctx)
	}(context.WithoutCancel(ctx), ul.Client.(*TwitterClient))

	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeComplete,
		StepID:       LoginStepIDComplete,
		Instructions: msgStepCompleteInstructions.Render(l10n.Params{"username": ul.UserLogin.RemoteName}),
		CompleteParams: &bridgev2.LoginCompleteParams{
			UserLoginID: ul.ID,
			UserLogin:   ul,
		},
	}, nil
}
