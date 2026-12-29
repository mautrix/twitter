package twittermeow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-twitter/pkg/twittermeow/cookies"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/crypto"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/endpoints"
	"go.mau.fi/mautrix-twitter/pkg/twittermeow/data/types"
)

const (
	webLoginBackendOCF     webLoginBackend = "ocf"
	webLoginBackendJetfuel webLoginBackend = "jetfuel"

	jetfuelHeaderVersion = "JP-5"
	jetfuelHeaderTheme   = "dark"

	WebLoginSubtaskJetfuelUnsupportedResponse = "JetfuelUnsupportedResponse"
	WebLoginSubtaskJetfuelLoginAcidGate       = "JetfuelLoginAcidGate"
)

var (
	jetfuelActionPathRegex       = regexp.MustCompile(`/onboarding/web/actions/[A-Za-z0-9_./-]+`)
	jetfuelFieldRegex            = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$-]{1,80}$`)
	jetfuelNumericIDRegex        = regexp.MustCompile(`\b[0-9]{5,30}\b`)
	jetfuelUUIDRegex             = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	jetfuelDiagnosticActionRegex = regexp.MustCompile(`^/onboarding/web/actions/[a-z][a-z0-9_]{1,80}$`)
	jetfuelPreludeSDKKeyRegex    = regexp.MustCompile(`sdk_[A-Za-z0-9]{16,}`)
	jetfuelActionAliases         = map[string]string{
		"begin_login":            endpoints.JETFUEL_BEGIN_LOGIN_PATH,
		"login_enter_password":   endpoints.JETFUEL_LOGIN_ENTER_PASSWORD_PATH,
		"begin_two_factor_auth":  endpoints.JETFUEL_BEGIN_TWO_FACTOR_AUTH_PATH,
		"finish_two_factor_auth": endpoints.JETFUEL_FINISH_TWO_FACTOR_AUTH_PATH,
		"two_factor_code":        "/onboarding/web/actions/two_factor_code",
	}
)

type webLoginBackend string

type jetfuelLoginState struct {
	identifier         string
	passwordAction     string
	verificationAction string
	verificationFields []string
	verificationMethod *WebLoginAuthMethod
	twoFactorAction    string
	loginAcidAction    string
	twoFactorMethods   []WebLoginAuthMethod
	sessionToken       string
	userID             string
	fromPreludeGate    bool
}

type jetfuelLoginResponse struct {
	strings []string
	paths   []string
	fields  []string
	raw     []byte
}

func (wls *WebLoginSession) startJetfuel(ctx context.Context) (*WebLoginResult, error) {
	if err := wls.client.loadPage(ctx, endpoints.JETFUEL_LOGIN_DOCUMENT_URL, false); err != nil {
		return nil, fmt.Errorf("failed to load X login page: %w", err)
	}
	if _, err := wls.client.jetfuelGet(ctx, endpoints.JETFUEL_LANDING_PATH); err != nil {
		if IsClientHTTPError(err) {
			return nil, err
		}
		wls.client.Logger.Debug().Err(err).Msg("Jetfuel login landing preflight failed")
	}
	body, err := wls.client.jetfuelGet(ctx, endpoints.JETFUEL_LOGIN_PATH)
	if err != nil {
		return nil, err
	}
	castleInfo := parseJetfuelCastleTokenInfo(body)
	if !castleInfo.IsValid() && !wls.client.jetfuelCastleInfo.IsValid() {
		headers := wls.client.buildHeaders(HeaderOpts{WithCookies: true, Extra: map[string]string{
			"upgrade-insecure-requests": "1",
			"sec-fetch-site":            "none",
			"sec-fetch-user":            "?1",
			"sec-fetch-dest":            "document",
		}})
		documentResp, document, documentErr := wls.client.MakeRequest(ctx, endpoints.JETFUEL_LOGIN_DOCUMENT_URL, http.MethodGet, headers, nil, types.ContentTypeNone)
		if documentResp != nil {
			wls.client.cookies.UpdateFromResponse(documentResp)
		}
		if documentErr != nil {
			if IsClientHTTPError(documentErr) {
				return nil, documentErr
			}
			wls.client.Logger.Debug().Err(documentErr).Msg("Failed to fetch Jetfuel login document for Castle metadata")
		} else {
			castleInfo = parseJetfuelCastleTokenInfo(document)
		}
	}
	if castleInfo.IsValid() {
		wls.client.jetfuelCastleInfo = castleInfo
	}
	parsed := parseJetfuelLoginResponse(body)
	if key := parsed.preludeSDKKey(); key != "" {
		wls.client.jetfuelCastleInfo.PreludeSDKKey = key
	}
	if !parsed.hasPath(endpoints.JETFUEL_BEGIN_LOGIN_PATH) && !parsed.hasField("username_or_email") {
		return nil, fmt.Errorf("%w: jetfuel login page did not expose a username action", ErrWebLoginUnexpectedSubtask)
	}
	wls.backend = webLoginBackendJetfuel
	wls.jetfuel = &jetfuelLoginState{}
	return &WebLoginResult{
		Status:           WebLoginStatusNeedsIdentifier,
		CurrentSubtaskID: "JetfuelBeginLogin",
		Challenge: &WebLoginChallenge{
			SubtaskID: "JetfuelBeginLogin",
			Hint:      "Phone, email, or username",
		},
	}, nil
}

func (wls *WebLoginSession) submitJetfuelIdentifier(ctx context.Context, identifier string) (*WebLoginResult, error) {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return nil, fmt.Errorf("x username, email, or phone is required")
	}
	if shouldSendJetfuelViewerContextEvent() {
		if err := wls.client.sendJetfuelViewerContextEvent(ctx); err != nil {
			if IsClientHTTPError(err) {
				return nil, err
			}
			wls.client.Logger.Debug().Err(err).Msg("Jetfuel viewer-context preflight failed")
		}
	}
	body, err := wls.client.jetfuelPostForm(ctx, endpoints.JETFUEL_BEGIN_LOGIN_PATH, url.Values{
		"username_or_email": {identifier},
	})
	if err != nil {
		return nil, err
	}
	parsed := parseJetfuelLoginResponse(body)
	if err := parsed.loginError(); err != nil {
		return nil, err
	}
	wls.updateJetfuelState(parsed)
	wls.jetfuel.identifier = identifier
	if wls.client.IsLoggedIn() {
		return &WebLoginResult{Status: WebLoginStatusComplete}, nil
	}
	if action := parsed.passwordAction(); action != "" {
		wls.jetfuel.passwordAction = action
		return &WebLoginResult{
			Status:           WebLoginStatusNeedsPassword,
			CurrentSubtaskID: "JetfuelPassword",
			Challenge: &WebLoginChallenge{
				SubtaskID: "JetfuelPassword",
				Hint:      "Password",
			},
		}, nil
	}
	if action := parsed.verificationAction(); action != "" {
		wls.jetfuel.verificationAction = action
		wls.jetfuel.verificationFields = parsed.verificationCodeFields()
		return &WebLoginResult{
			Status:           WebLoginStatusNeedsText,
			CurrentSubtaskID: "JetfuelVerification",
			Challenge:        parsed.verificationChallenge(),
		}, nil
	}
	wls.logUnsupportedJetfuelResponse(ctx, "identifier", endpoints.JETFUEL_BEGIN_LOGIN_PATH, parsed)
	return nil, ErrJetfuelIdentifierNoSupportedAction
}

func (wls *WebLoginSession) submitJetfuelCredentials(ctx context.Context, identifier, password string) (*WebLoginResult, error) {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return nil, fmt.Errorf("x username, email, or phone is required")
	}
	if password == "" {
		return nil, fmt.Errorf("x password is required")
	}
	result, err := wls.submitJetfuelIdentifier(ctx, identifier)
	if err != nil {
		if !isJetfuelPrePasswordParityError(err) {
			return nil, err
		}
		wls.client.Logger.Debug().Err(err).Msg("Jetfuel sequential identifier submit failed, trying combined credentials submit")
		return wls.submitJetfuelCombinedCredentials(ctx, identifier, password)
	}
	if result.Status != WebLoginStatusNeedsPassword {
		return result, nil
	}
	return wls.submitJetfuelPassword(ctx, password)
}

func (wls *WebLoginSession) submitJetfuelSSO(ctx context.Context, provider, response string) (*WebLoginResult, error) {
	switch provider {
	case "google", "apple":
	default:
		return nil, fmt.Errorf("unsupported SSO provider %q", provider)
	}
	if strings.TrimSpace(response) == "" {
		return nil, fmt.Errorf("x %s sign-in response is required", provider)
	}
	if wls.jetfuel == nil {
		return nil, fmt.Errorf("%w: jetfuel session state is missing", ErrWebLoginUnexpectedSubtask)
	}
	body, err := wls.client.jetfuelPostForm(ctx, endpoints.JETFUEL_BEGIN_SIGNUP_SSO_PATH, url.Values{
		provider + "_sso": {response},
	})
	if err != nil {
		return nil, err
	}
	parsed := parseJetfuelLoginResponse(body)
	if err := parsed.loginError(); err != nil {
		return nil, err
	}
	wls.updateJetfuelState(parsed)
	if wls.client.IsLoggedIn() || parsed.isComplete() {
		return &WebLoginResult{Status: WebLoginStatusComplete}, nil
	}
	if result := wls.jetfuelAuthMethodChoiceResult(parsed); result != nil {
		return result, nil
	}
	if action := parsed.beginTwoFactorAction(); action != "" {
		return wls.submitJetfuelBeginTwoFactor(ctx, action)
	}
	if action := parsed.verificationAction(); action != "" {
		wls.jetfuel.verificationAction = action
		wls.jetfuel.verificationFields = parsed.verificationCodeFields()
		return &WebLoginResult{
			Status:           WebLoginStatusNeedsText,
			CurrentSubtaskID: "JetfuelVerification",
			Challenge:        parsed.verificationChallenge(),
		}, nil
	}
	return wls.handleUnsupportedJetfuelResponse(ctx, provider+"_sso", endpoints.JETFUEL_BEGIN_SIGNUP_SSO_PATH, parsed)
}

func isJetfuelPrePasswordParityError(err error) bool {
	if errors.Is(err, ErrJetfuelIdentifierNoSupportedAction) {
		return true
	}
	var webErr *WebLoginError
	if !errors.As(err, &webErr) {
		return false
	}
	text := strings.ToLower(webErr.Message)
	return webErr.Code == 399 && (strings.Contains(text, "temporarily limited") ||
		strings.Contains(text, "official x apps") || strings.Contains(text, "use x.com"))
}

func (wls *WebLoginSession) submitJetfuelCombinedCredentials(ctx context.Context, identifier, password string) (*WebLoginResult, error) {
	body, err := wls.client.jetfuelPostForm(ctx, endpoints.JETFUEL_BEGIN_LOGIN_PATH, url.Values{
		"username_or_email": {identifier},
		"password":          {password},
	})
	if err != nil {
		return nil, err
	}
	parsed := parseJetfuelLoginResponse(body)
	if err := parsed.loginError(); err != nil {
		return nil, err
	}
	wls.updateJetfuelState(parsed)
	if wls.jetfuel != nil {
		wls.jetfuel.identifier = identifier
	}
	if wls.client.IsLoggedIn() || parsed.isComplete() {
		return &WebLoginResult{Status: WebLoginStatusComplete}, nil
	}
	if result := wls.jetfuelAuthMethodChoiceResult(parsed); result != nil {
		return result, nil
	}
	if action := parsed.verificationAction(); action != "" {
		wls.jetfuel.verificationAction = action
		wls.jetfuel.verificationFields = parsed.verificationCodeFields()
		return &WebLoginResult{
			Status:           WebLoginStatusNeedsText,
			CurrentSubtaskID: "JetfuelVerification",
			Challenge:        parsed.verificationChallenge(),
		}, nil
	}
	if action := parsed.passwordAction(); action != "" {
		wls.jetfuel.passwordAction = action
		return &WebLoginResult{
			Status:           WebLoginStatusNeedsPassword,
			CurrentSubtaskID: "JetfuelPassword",
			Challenge: &WebLoginChallenge{
				SubtaskID: "JetfuelPassword",
				Hint:      "Password",
			},
		}, nil
	}
	return wls.handleUnsupportedJetfuelResponse(ctx, "combined_credentials", endpoints.JETFUEL_BEGIN_LOGIN_PATH, parsed)
}

func (wls *WebLoginSession) submitJetfuelPassword(ctx context.Context, password string) (*WebLoginResult, error) {
	if password == "" {
		return nil, fmt.Errorf("x password is required")
	}
	if wls.jetfuel == nil || wls.jetfuel.passwordAction == "" {
		return nil, fmt.Errorf("%w: jetfuel password action is missing", ErrWebLoginUnexpectedSubtask)
	}
	form := url.Values{
		"password": {password},
	}
	if wls.jetfuel.identifier != "" {
		form.Set("username", wls.jetfuel.identifier)
	}
	if wls.jetfuel.sessionToken != "" {
		form.Set("session_token", wls.jetfuel.sessionToken)
	}
	submittedAction := wls.jetfuel.passwordAction
	body, err := wls.client.jetfuelPostForm(ctx, submittedAction, form)
	if err != nil {
		return nil, err
	}
	parsed := parseJetfuelLoginResponse(body)
	if err := parsed.loginError(); err != nil {
		return nil, err
	}
	wls.updateJetfuelState(parsed)
	if wls.client.IsLoggedIn() || parsed.isComplete() {
		return &WebLoginResult{Status: WebLoginStatusComplete}, nil
	}
	if result := wls.jetfuelAuthMethodChoiceResult(parsed); result != nil {
		return result, nil
	}
	if action := parsed.beginTwoFactorAction(); action != "" {
		return wls.submitJetfuelBeginTwoFactor(ctx, action)
	}
	if action := parsed.verificationAction(); action != "" {
		wls.jetfuel.verificationAction = action
		wls.jetfuel.verificationFields = parsed.verificationCodeFields()
		return &WebLoginResult{
			Status:           WebLoginStatusNeedsText,
			CurrentSubtaskID: "JetfuelVerification",
			Challenge:        parsed.verificationChallenge(),
		}, nil
	}
	if parsed.hasPath(submittedAction) {
		wls.logUnsupportedJetfuelResponse(ctx, "password_rejected", submittedAction, parsed)
		return nil, ErrWebLoginPasswordRejected
	}
	if action := parsed.loginAcidAction(); action != "" && wls.client.JetfuelCastleTokenInfo().HasPrelude() {
		wls.logUnsupportedJetfuelResponse(ctx, "password", submittedAction, parsed)
		wls.jetfuel.loginAcidAction = action
		wls.jetfuel.fromPreludeGate = parsed.hasField("from_prelude_gate")
		return &WebLoginResult{
			Status:           WebLoginStatusUnsupported,
			CurrentSubtaskID: WebLoginSubtaskJetfuelLoginAcidGate,
		}, nil
	}
	return wls.handleUnsupportedJetfuelResponse(ctx, "password", submittedAction, parsed)
}

func (wls *WebLoginSession) PrepareWebviewLoginAcidSubmit() *JetfuelWebviewRequest {
	if wls.jetfuel == nil || wls.jetfuel.loginAcidAction == "" {
		return nil
	}
	fullURL := endpoints.JETFUEL_BASE_URL + ensureLeadingSlash(wls.jetfuel.loginAcidAction)
	req := &JetfuelWebviewRequest{
		URL:     fullURL,
		Form:    make(map[string]string),
		Headers: wls.client.jetfuelWebviewHeaders(fullURL),
	}
	if wls.jetfuel.fromPreludeGate {
		req.Form["from_prelude_gate"] = "1"
	}
	if wls.jetfuel.sessionToken != "" {
		req.Form["session_token"] = wls.jetfuel.sessionToken
	}
	return req
}

func (wls *WebLoginSession) SubmitWebviewLoginAcidResponse(ctx context.Context, status string, body []byte) (*WebLoginResult, error) {
	if wls.jetfuel == nil || wls.jetfuel.loginAcidAction == "" {
		return nil, fmt.Errorf("%w: jetfuel login acid action is missing", ErrWebLoginUnexpectedSubtask)
	}
	action := wls.jetfuel.loginAcidAction
	wls.jetfuel.loginAcidAction = ""
	if wls.client.LogRedactedLoginResponses {
		wls.client.logRedactedJetfuelResponse(ctx, http.MethodPost, action, nil, nil, body)
	}
	wls.client.Logger.Info().
		Str("webview_status", status).
		Int("response_bytes", len(body)).
		Msg("Captured X login acid response from client webview")
	parsed := parseJetfuelLoginResponse(body)
	if err := parsed.loginError(); err != nil {
		return nil, err
	}
	wls.updateJetfuelState(parsed)
	if wls.client.IsLoggedIn() || parsed.isComplete() {
		return &WebLoginResult{Status: WebLoginStatusComplete}, nil
	}
	if parsed.hasPath(endpoints.JETFUEL_FINISH_LOGIN_ACID_PATH) {
		return &WebLoginResult{
			Status:           WebLoginStatusNeedsText,
			CurrentSubtaskID: "JetfuelVerification",
			Challenge:        parsed.verificationChallenge(),
		}, nil
	}
	return wls.handleUnsupportedJetfuelResponse(ctx, "login_acid", action, parsed)
}

func (wls *WebLoginSession) logUnsupportedJetfuelResponse(
	ctx context.Context,
	stage string,
	action string,
	parsed jetfuelLoginResponse,
) {
	if wls == nil || wls.client == nil {
		return
	}
	logger := wls.client.Logger
	if contextLogger := zerolog.Ctx(ctx); contextLogger != nil && contextLogger.GetLevel() != zerolog.Disabled {
		logger = *contextLogger
	}
	responseActions := diagnosticJetfuelActions(parsed.paths)
	state := wls.jetfuel
	logger.Warn().
		Str("stage", stage).
		Str("action", diagnosticJetfuelAction(action)).
		Str("error_kind", "unsupported_response").
		Str("response_class", diagnosticJetfuelResponseClass(parsed)).
		Strs("response_actions", responseActions).
		Int("response_bytes", len(parsed.raw)).
		Int("string_count", len(parsed.strings)).
		Int("path_count", len(parsed.paths)).
		Int("field_count", len(parsed.fields)).
		Int("response_auth_method_count", len(parsed.authMethods())).
		Bool("response_has_session_token", parsed.uuidValue("session_token") != "").
		Bool("response_has_user_id", parsed.numericValue("user_id") != "").
		Bool("has_completion_marker", parsed.isComplete()).
		Bool("has_login_error", parsed.loginError() != nil).
		Bool("has_auth_cookie", wls.client.IsLoggedIn()).
		Bool("state_has_session_token", state != nil && state.sessionToken != "").
		Bool("state_has_user_id", state != nil && state.userID != "").
		Msg("Jetfuel response did not expose a supported next action")
}

func diagnosticJetfuelResponseClass(parsed jetfuelLoginResponse) string {
	switch {
	case len(parsed.raw) == 0:
		return "empty"
	case parsed.isComplete():
		return "complete"
	case parsed.loginError() != nil:
		return "login_error"
	case parsed.isAuthMethodChoice():
		return "auth_method_choice"
	case parsed.beginTwoFactorAction() != "":
		return "begin_two_factor"
	case parsed.verificationAction() != "":
		return "verification"
	case parsed.passwordAction() != "":
		return "password"
	case parsed.isStructuredActionless():
		return "structured_actionless"
	case parsed.isActionlessRejection():
		return "field_only_actionless"
	case len(parsed.paths) > 0:
		return "unknown_action"
	default:
		return "opaque"
	}
}

func diagnosticJetfuelActions(paths []string) []string {
	actions := make([]string, 0, len(paths))
	for _, path := range paths {
		if action := diagnosticJetfuelAction(path); action != "" {
			actions = append(actions, action)
		}
	}
	return actions
}

func diagnosticJetfuelAction(action string) string {
	action = canonicalJetfuelActionPath(action)
	if jetfuelDiagnosticActionRegex.MatchString(action) {
		return action
	}
	return ""
}

func (wls *WebLoginSession) handleUnsupportedJetfuelResponse(
	ctx context.Context,
	stage string,
	action string,
	parsed jetfuelLoginResponse,
) (*WebLoginResult, error) {
	wls.logUnsupportedJetfuelResponse(ctx, stage, action, parsed)
	if wls != nil {
		wls.jetfuel = nil
	}
	return &WebLoginResult{
		Status:           WebLoginStatusUnsupported,
		CurrentSubtaskID: WebLoginSubtaskJetfuelUnsupportedResponse,
		Challenge: &WebLoginChallenge{
			SubtaskID:   WebLoginSubtaskJetfuelUnsupportedResponse,
			Description: "X returned a login step this bridge does not support yet. Please try again.",
		},
	}, nil
}

func (wls *WebLoginSession) submitJetfuelBeginTwoFactor(ctx context.Context, action string) (*WebLoginResult, error) {
	if wls.jetfuel == nil {
		return nil, fmt.Errorf("%w: jetfuel session state is missing", ErrWebLoginUnexpectedSubtask)
	}
	form := url.Values{}
	if wls.jetfuel.fromPreludeGate {
		form.Set("from_prelude_gate", "1")
	}
	if id := wls.client.takeNextJetfuelPreludeDispatchID(); id != "" {
		form.Set("prelude_dispatch_id", id)
	}
	if wls.jetfuel.sessionToken != "" {
		form.Set("session_token", wls.jetfuel.sessionToken)
	}
	body, err := wls.client.jetfuelPostForm(ctx, action, form)
	if err != nil {
		return nil, err
	}
	parsed := parseJetfuelLoginResponse(body)
	if err := parsed.loginError(); err != nil {
		return nil, err
	}
	wls.updateJetfuelState(parsed)
	if wls.client.IsLoggedIn() || parsed.isComplete() {
		return &WebLoginResult{Status: WebLoginStatusComplete}, nil
	}
	if result := wls.jetfuelAuthMethodChoiceResult(parsed); result != nil {
		return result, nil
	}
	if action := parsed.verificationAction(); action != "" {
		wls.jetfuel.verificationAction = action
		wls.jetfuel.verificationFields = parsed.verificationCodeFields()
		return &WebLoginResult{
			Status:           WebLoginStatusNeedsText,
			CurrentSubtaskID: "JetfuelVerification",
			Challenge:        parsed.verificationChallenge(),
		}, nil
	}
	return wls.handleUnsupportedJetfuelResponse(ctx, "begin_two_factor", action, parsed)
}

func (wls *WebLoginSession) submitJetfuelText(ctx context.Context, text string) (*WebLoginResult, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, fmt.Errorf("x verification code is required")
	}
	if wls.jetfuel == nil || wls.jetfuel.verificationAction == "" {
		return nil, fmt.Errorf("%w: jetfuel verification action is missing", ErrWebLoginUnexpectedSubtask)
	}
	postedAction := wls.jetfuel.verificationAction
	postedFields := wls.jetfuelVerificationFields()
	postedPhoneNumber := slices.ContainsFunc(postedFields, func(field string) bool {
		lower := strings.ToLower(field)
		return strings.Contains(lower, "phone") || strings.Contains(lower, "acid")
	})
	form := url.Values{}
	for _, field := range postedFields {
		form.Set(field, text)
	}
	if wls.jetfuel.sessionToken != "" {
		form.Set("session_token", wls.jetfuel.sessionToken)
	}
	if id := wls.client.takeNextJetfuelPreludeDispatchID(); id != "" {
		form.Set("prelude_dispatch_id", id)
	}
	body, err := wls.client.jetfuelPostForm(ctx, wls.jetfuel.verificationAction, form)
	if err != nil {
		return nil, err
	}
	parsed := parseJetfuelLoginResponse(body)
	if err := parsed.loginError(); err != nil {
		return nil, err
	}
	wls.updateJetfuelState(parsed)
	if wls.client.IsLoggedIn() || parsed.isComplete() {
		return &WebLoginResult{Status: WebLoginStatusComplete}, nil
	}
	if result := wls.jetfuelAuthMethodChoiceResult(parsed); result != nil {
		return result, nil
	}
	if action := parsed.passwordAction(); action != "" {
		wls.jetfuel.passwordAction = action
		return &WebLoginResult{
			Status:           WebLoginStatusNeedsPassword,
			CurrentSubtaskID: "JetfuelPassword",
			Challenge: &WebLoginChallenge{
				SubtaskID: "JetfuelPassword",
				Hint:      "Password",
			},
		}, nil
	}
	if action := parsed.beginTwoFactorAction(); action != "" {
		return wls.submitJetfuelBeginTwoFactor(ctx, action)
	}
	if action := parsed.verificationAction(); action != "" {
		if action == postedAction && !postedPhoneNumber && !parsed.isPhoneNumberChallenge() {
			wls.logUnsupportedJetfuelResponse(ctx, "text_code_rejected", postedAction, parsed)
			return nil, &WebLoginError{Message: "Incorrect code. Try again."}
		}
		wls.jetfuel.verificationAction = action
		wls.jetfuel.verificationFields = parsed.verificationCodeFields()
		challenge := parsed.verificationChallenge()
		if method := wls.jetfuel.verificationMethod; method != nil {
			challenge = parsed.verificationChallengeForMethod(*method)
		}
		return &WebLoginResult{
			Status:           WebLoginStatusNeedsText,
			CurrentSubtaskID: "JetfuelVerification",
			Challenge:        challenge,
		}, nil
	}
	if parsed.isActionlessRejection() {
		wls.logUnsupportedJetfuelResponse(ctx, "text_code_rejected", wls.jetfuel.verificationAction, parsed)
		return nil, &WebLoginError{Message: "Incorrect code. Try again."}
	}
	return wls.handleUnsupportedJetfuelResponse(ctx, "text", wls.jetfuel.verificationAction, parsed)
}

func (wls *WebLoginSession) updateJetfuelState(parsed jetfuelLoginResponse) {
	if wls.jetfuel == nil {
		wls.jetfuel = &jetfuelLoginState{}
	}
	if key := parsed.preludeSDKKey(); key != "" {
		wls.client.jetfuelCastleInfo.PreludeSDKKey = key
	}
	if token := parsed.uuidValue("session_token"); token != "" {
		wls.jetfuel.sessionToken = token
	}
	if id := parsed.numericValue("user_id"); id != "" {
		wls.jetfuel.userID = id
	}
	if action := parsed.passwordAction(); action != "" {
		wls.jetfuel.passwordAction = action
		wls.jetfuel.verificationMethod = nil
	}
	if action := parsed.beginTwoFactorAction(); action != "" {
		wls.jetfuel.twoFactorAction = action
		wls.jetfuel.verificationMethod = nil
		wls.jetfuel.fromPreludeGate = parsed.hasField("from_prelude_gate")
	}
	if action := parsed.verificationAction(); action != "" {
		if action != wls.jetfuel.verificationAction || parsed.isPhoneNumberChallenge() {
			wls.jetfuel.verificationMethod = nil
		}
		wls.jetfuel.verificationAction = action
		wls.jetfuel.verificationFields = parsed.verificationCodeFields()
	}
	if methods := parsed.authMethods(); len(methods) > 0 {
		wls.jetfuel.twoFactorMethods = methods
	}
}

func (wls *WebLoginSession) jetfuelVerificationFields() []string {
	if wls.jetfuel != nil && len(wls.jetfuel.verificationFields) > 0 {
		return wls.jetfuel.verificationFields
	}
	return defaultJetfuelVerificationFields()
}

func (wls *WebLoginSession) jetfuelAuthMethodChoiceResult(parsed jetfuelLoginResponse) *WebLoginResult {
	methods := parsed.authMethods()
	if len(methods) == 0 && wls.jetfuel != nil {
		methods = wls.jetfuel.twoFactorMethods
	}
	if len(methods) == 0 || !parsed.isAuthMethodChoice() {
		return nil
	}
	if wls.jetfuel != nil {
		wls.jetfuel.twoFactorMethods = methods
		wls.jetfuel.verificationMethod = nil
	}
	if len(supportedWebLoginAuthMethods(methods)) == 0 {
		return &WebLoginResult{
			Status:           WebLoginStatusUnsupported,
			Challenge:        unsupportedWebLoginAuthMethodChallenge(methods),
			CurrentSubtaskID: "JetfuelTwoFactorMethod",
		}
	}
	return &WebLoginResult{
		Status:           WebLoginStatusNeedsAuthMethod,
		CurrentSubtaskID: "JetfuelTwoFactorMethod",
		Challenge: &WebLoginChallenge{
			SubtaskID:   "JetfuelTwoFactorMethod",
			Hint:        "Verification method",
			Description: "Choose how to verify this X login.",
			IsTwoFactor: true,
		},
		AuthMethods: methods,
	}
}

func unsupportedWebLoginAuthMethodChallenge(methods []WebLoginAuthMethod) *WebLoginChallenge {
	description := "X returned a login challenge this bridge does not support yet."
	if len(methods) == 1 && methods[0].Description != "" {
		description = methods[0].Description
	}
	return &WebLoginChallenge{
		SubtaskID:   "JetfuelTwoFactorMethod",
		Hint:        "Verification method",
		Description: description,
		IsTwoFactor: true,
	}
}

func supportedWebLoginAuthMethods(methods []WebLoginAuthMethod) []WebLoginAuthMethod {
	supported := make([]WebLoginAuthMethod, 0, len(methods))
	for _, method := range methods {
		if method.Supported {
			supported = append(supported, method)
		}
	}
	return supported
}

func (wls *WebLoginSession) jetfuelAuthMethodAction(methodID string) (WebLoginAuthMethod, string, error) {
	if wls.jetfuel == nil || len(wls.jetfuel.twoFactorMethods) == 0 {
		return WebLoginAuthMethod{}, "", ErrWebLoginMissingAuthMethodState
	}
	method, ok := wls.jetfuel.findAuthMethod(methodID)
	if !ok {
		return WebLoginAuthMethod{}, "", fmt.Errorf("%w: %s", ErrWebLoginUnsupportedAuthMethod, strings.TrimSpace(methodID))
	}
	if !method.Supported {
		return WebLoginAuthMethod{}, "", fmt.Errorf("%w: %s", ErrWebLoginUnsupportedAuthMethod, method.Name)
	}
	action := wls.jetfuel.twoFactorAction
	if action == "" {
		action = endpoints.JETFUEL_BEGIN_TWO_FACTOR_AUTH_PATH
	}
	return method, action, nil
}

// JetfuelWebviewRequest is a Jetfuel form POST for the client webview to send itself. Prelude compares the
// TLS fingerprint of the request that asks X for a text message with the one that dispatched the Prelude
// signals, so that request has to come from the same webview.
type JetfuelWebviewRequest struct {
	URL            string            `json:"url"`
	Form           map[string]string `json:"form"`
	Headers        map[string]string `json:"headers"`
	FormCookieName string            `json:"formCookieName,omitempty"`
}

func (wls *WebLoginSession) PrepareWebviewAuthMethodSubmit(methodID string) (*JetfuelWebviewRequest, error) {
	if wls.backend != webLoginBackendJetfuel {
		return nil, nil
	}
	method, action, err := wls.jetfuelAuthMethodAction(methodID)
	if err != nil {
		return nil, err
	}
	if method.Kind != WebLoginAuthMethodKindSMS || !wls.client.JetfuelCastleTokenInfo().HasPrelude() {
		return nil, nil
	}
	fullURL := endpoints.JETFUEL_BASE_URL + ensureLeadingSlash(action)
	req := &JetfuelWebviewRequest{
		URL:     fullURL,
		Form:    make(map[string]string),
		Headers: wls.client.jetfuelWebviewHeaders(fullURL),
	}
	for key, values := range wls.jetfuel.authMethodForm(method) {
		if len(values) > 0 {
			req.Form[key] = values[0]
		}
	}
	return req, nil
}

func (wls *WebLoginSession) SubmitWebviewAuthMethodResponse(ctx context.Context, methodID string, body []byte) (*WebLoginResult, error) {
	method, _, err := wls.jetfuelAuthMethodAction(methodID)
	if err != nil {
		return nil, err
	}
	wls.client.Logger.Debug().
		Str("method_id", method.ID).
		Str("method_kind", string(method.Kind)).
		Int("response_bytes", len(body)).
		Msg("Handling Jetfuel auth method response from client webview")
	return wls.handleJetfuelAuthMethodResponse(method, body)
}

func (wls *WebLoginSession) submitJetfuelAuthMethod(ctx context.Context, methodID string) (*WebLoginResult, error) {
	method, action, err := wls.jetfuelAuthMethodAction(methodID)
	if err != nil {
		return nil, err
	}
	wls.client.Logger.Debug().
		Str("method_id", method.ID).
		Str("method_submit_id", method.SubmitID).
		Str("method_kind", string(method.Kind)).
		Int("method_index", method.Index).
		Str("action", action).
		Msg("Submitting Jetfuel auth method")
	form := wls.jetfuel.authMethodForm(method)
	if method.Kind == WebLoginAuthMethodKindSMS {
		if id := wls.client.takeNextJetfuelPreludeDispatchID(); id != "" {
			form.Set("prelude_dispatch_id", id)
		} else if wls.client.jetfuelCastleInfo.HasPrelude() {
			return nil, fmt.Errorf("%w: text message verification needs a Prelude dispatch ID", ErrJetfuelCastleTokenRequired)
		}
	}
	body, err := wls.client.jetfuelPostForm(ctx, action, form)
	if err != nil {
		return nil, err
	}
	return wls.handleJetfuelAuthMethodResponse(method, body)
}

func (wls *WebLoginSession) handleJetfuelAuthMethodResponse(method WebLoginAuthMethod, body []byte) (*WebLoginResult, error) {
	parsed := parseJetfuelLoginResponse(body)
	if err := parsed.loginError(); err != nil {
		return nil, err
	}
	wls.updateJetfuelState(parsed)
	if wls.client.IsLoggedIn() || parsed.isComplete() {
		return &WebLoginResult{Status: WebLoginStatusComplete}, nil
	}
	if action := parsed.verificationActionForMethod(method); action != "" {
		wls.jetfuel.verificationAction = action
		wls.jetfuel.verificationFields = parsed.verificationCodeFields()
		wls.jetfuel.verificationMethod = &method
		return &WebLoginResult{
			Status:           WebLoginStatusNeedsText,
			CurrentSubtaskID: "JetfuelVerification",
			Challenge:        parsed.verificationChallengeForMethod(method),
		}, nil
	}
	if result := wls.jetfuelAuthMethodChoiceResult(parsed); result != nil {
		return result, nil
	}
	wls.client.Logger.Debug().
		Str("method_id", method.ID).
		Str("method_submit_id", method.SubmitID).
		Str("method_kind", string(method.Kind)).
		Strs("paths", parsed.paths).
		Strs("fields", parsed.fields).
		Bool("has_verification_challenge", parsed.hasVerificationChallengeForMethod(method)).
		Msg("Jetfuel auth method response did not expose a supported verification challenge")
	return nil, fmt.Errorf("%w: jetfuel auth method response did not expose a verification challenge", ErrWebLoginUnexpectedSubtask)
}

func (jls *jetfuelLoginState) findAuthMethod(methodID string) (WebLoginAuthMethod, bool) {
	methodID = normalizeJetfuelMethodID(methodID)
	for _, method := range jls.twoFactorMethods {
		if normalizeJetfuelMethodID(method.ID) == methodID ||
			normalizeJetfuelMethodID(method.SubmitID) == methodID ||
			normalizeJetfuelMethodID(method.Name) == methodID {
			return method, true
		}
	}
	return WebLoginAuthMethod{}, false
}

func (jls *jetfuelLoginState) authMethodForm(method WebLoginAuthMethod) url.Values {
	methodID := method.ID
	if method.SubmitID != "" {
		methodID = method.SubmitID
	}
	form := url.Values{
		"two_factor_auth_method_type": {methodID},
		"_selected_method_idx":        {fmt.Sprintf("%d", method.Index)},
	}
	if jls.userID != "" {
		form.Set("user_id", jls.userID)
	}
	if jls.sessionToken != "" {
		form.Set("session_token", jls.sessionToken)
	}
	return form
}

func (c *Client) jetfuelGet(ctx context.Context, path string) ([]byte, error) {
	return c.jetfuelRequest(ctx, path, http.MethodGet, nil)
}

func (c *Client) jetfuelPostForm(ctx context.Context, path string, form url.Values) ([]byte, error) {
	if err := c.addJetfuelCastleTokenToForm(form); err != nil {
		c.Logger.Trace().Err(err).Msg("Failed to attach Castle request token")
		return nil, err
	}
	return c.jetfuelRequest(ctx, path, http.MethodPost, []byte(form.Encode()))
}

func (c *Client) jetfuelWebviewHeaders(fullURL string) map[string]string {
	txID, err := crypto.SignTransaction(c.session.AnimationToken, c.session.VerificationToken, fullURL, http.MethodPost)
	if err != nil {
		txID = "e:"
	}
	authorization := c.session.bearerToken
	if authorization == "" {
		authorization = BearerToken
	}
	headers := map[string]string{
		"authorization":             authorization,
		"timezone":                  jetfuelTimezone(),
		"x-client-transaction-id":   txID,
		"x-jf-client-theme":         jetfuelHeaderTheme,
		"x-jf-v":                    jetfuelHeaderVersion,
		"x-twitter-active-user":     "yes",
		"x-twitter-client-language": "en",
	}
	return headers
}

func (c *Client) jetfuelRequest(ctx context.Context, path, method string, body []byte) ([]byte, error) {
	fullURL := endpoints.JETFUEL_BASE_URL + ensureLeadingSlash(path)
	txID, err := crypto.SignTransaction(c.session.AnimationToken, c.session.VerificationToken, fullURL, method)
	if err != nil {
		c.Logger.Trace().Err(err).Msg("Failed to create X Jetfuel client transaction ID")
		txID = "e:"
	}
	extra := map[string]string{
		"accept":                  "*/*",
		"origin":                  endpoints.BASE_URL,
		"priority":                "u=1, i",
		"sec-fetch-dest":          "empty",
		"sec-fetch-mode":          "cors",
		"sec-fetch-site":          "same-site",
		"timezone":                jetfuelTimezone(),
		"x-client-transaction-id": txID,
		"x-jf-client-theme":       jetfuelHeaderTheme,
		"x-jf-v":                  jetfuelHeaderVersion,
		"x-twitter-active-user":   "yes",
	}
	if csrfToken := c.cookies.Get(cookies.XCt0); csrfToken != "" {
		extra["x-csrf-token"] = csrfToken
	}
	headers := c.buildHeaders(HeaderOpts{
		WithNonAuthBearer: true,
		WithCookies:       true,
		WithXGuestToken:   true,
		Referer:           endpoints.BASE_URL + "/",
		Extra:             extra,
	})
	headers.Del("x-twitter-client-language")
	contentType := types.ContentTypeNone
	if method == http.MethodPost {
		contentType = types.ContentTypeForm
	}
	resp, respBody, err := c.makeRequestDirect(ctx, MakeRequestParams{
		URL:         fullURL,
		Method:      method,
		Headers:     headers,
		Payload:     body,
		ContentType: contentType,
	})
	if resp != nil {
		c.cookies.UpdateFromResponse(resp)
	}
	if c.LogRedactedLoginResponses {
		c.logRedactedJetfuelResponse(ctx, method, path, body, resp, respBody)
	}
	if err != nil {
		return respBody, err
	}
	return respBody, nil
}

type jetfuelViewerContextEvent struct {
	Category                          string                      `json:"_category_"`
	FormatVersion                     int                         `json:"format_version"`
	TriggeredOn                       int64                       `json:"triggered_on"`
	Items                             []any                       `json:"items"`
	EventNamespace                    jetfuelViewerEventNamespace `json:"event_namespace"`
	ClientEventSequenceStartTimestamp int64                       `json:"client_event_sequence_start_timestamp"`
	ClientEventSequenceNumber         int                         `json:"client_event_sequence_number"`
	ClientAppID                       string                      `json:"client_app_id"`
}

type jetfuelViewerEventNamespace struct {
	Page    string `json:"page"`
	Action  string `json:"action"`
	Element string `json:"element"`
	Client  string `json:"client"`
}

func (c *Client) sendJetfuelViewerContextEvent(ctx context.Context) error {
	now := time.Now().UnixMilli()
	event := jetfuelViewerContextEvent{
		Category:                          "client_event",
		FormatVersion:                     2,
		TriggeredOn:                       now,
		Items:                             []any{},
		EventNamespace:                    jetfuelViewerEventNamespace{Page: "front", Action: "click", Element: "continue", Client: "m5"},
		ClientEventSequenceStartTimestamp: now,
		ClientEventSequenceNumber:         1,
		ClientAppID:                       "3033300",
	}
	logPayload, err := json.Marshal([]jetfuelViewerContextEvent{event})
	if err != nil {
		return err
	}
	form := url.Values{
		"debug": {"true"},
		"log":   {string(logPayload)},
	}
	txID, err := crypto.SignTransaction(c.session.AnimationToken, c.session.VerificationToken, endpoints.VIEWER_CONTEXT_URL, http.MethodPost)
	if err != nil {
		c.Logger.Trace().Err(err).Msg("Failed to create X viewer-context client transaction ID")
		txID = "e:"
	}
	headers := c.buildHeaders(HeaderOpts{
		WithNonAuthBearer:   true,
		WithCookies:         true,
		WithXGuestToken:     true,
		WithXTwitterHeaders: true,
		Origin:              endpoints.BASE_URL,
		Referer:             endpoints.BASE_URL + "/",
		Extra: map[string]string{
			"accept":                  "*/*",
			"priority":                "u=1, i",
			"sec-fetch-dest":          "empty",
			"sec-fetch-mode":          "cors",
			"sec-fetch-site":          "same-site",
			"x-client-transaction-id": txID,
		},
	})
	resp, _, err := c.makeRequestDirect(ctx, MakeRequestParams{
		URL:         endpoints.VIEWER_CONTEXT_URL,
		Method:      http.MethodPost,
		Headers:     headers,
		Payload:     []byte(form.Encode()),
		ContentType: types.ContentTypeForm,
	})
	if resp != nil {
		c.cookies.UpdateFromResponse(resp)
	}
	return err
}

func jetfuelTimezone() string {
	if timezone := strings.TrimSpace(os.Getenv("TWITTER_JETFUEL_TIMEZONE")); timezone != "" {
		return timezone
	}
	if local := time.Local.String(); strings.Contains(local, "/") {
		return local
	}
	_, offset := time.Now().Zone()
	switch offset {
	case -10 * 60 * 60:
		return "Pacific/Honolulu"
	case -9 * 60 * 60:
		return "America/Anchorage"
	case -8 * 60 * 60:
		return "America/Los_Angeles"
	case -7 * 60 * 60:
		return "America/Denver"
	case -6 * 60 * 60, -5 * 60 * 60:
		return "America/Chicago"
	case -4 * 60 * 60:
		return "America/New_York"
	default:
		return "UTC"
	}
}

func shouldSendJetfuelViewerContextEvent() bool {
	return strings.TrimSpace(os.Getenv("TWITTER_JETFUEL_VIEWER_CONTEXT")) == "1"
}

func ensureLeadingSlash(path string) string {
	if strings.HasPrefix(path, "/") {
		return path
	}
	return "/" + path
}

func parseJetfuelLoginResponse(body []byte) jetfuelLoginResponse {
	strs := extractJetfuelStrings(body)
	paths := make([]string, 0)
	seenPaths := make(map[string]struct{})
	fields := make([]string, 0)
	for _, str := range strs {
		for _, path := range jetfuelActionPathRegex.FindAllString(str, -1) {
			paths = appendJetfuelPath(paths, seenPaths, path)
		}
		if path := canonicalJetfuelActionPath(str); path != "" {
			paths = appendJetfuelPath(paths, seenPaths, path)
		}
		if jetfuelFieldRegex.MatchString(str) {
			fields = append(fields, str)
		}
	}
	return jetfuelLoginResponse{strings: strs, paths: paths, fields: fields, raw: body}
}

func canonicalJetfuelActionPath(value string) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "/onboarding/web/actions/") {
		return value
	}
	return jetfuelActionAliases[value]
}

func appendJetfuelPath(paths []string, seen map[string]struct{}, path string) []string {
	if _, ok := seen[path]; ok || path == "" {
		return paths
	}
	seen[path] = struct{}{}
	return append(paths, path)
}

func extractJetfuelStrings(body []byte) []string {
	var out []string
	seen := make(map[string]struct{})
	start := -1
	for i := 0; i < len(body); {
		r, size := utf8.DecodeRune(body[i:])
		if r == utf8.RuneError && size == 1 {
			if start >= 0 {
				addJetfuelString(body[start:i], seen, &out)
				start = -1
			}
			i++
			continue
		}
		if isJetfuelStringRune(r) {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			addJetfuelString(body[start:i], seen, &out)
			start = -1
		}
		i += size
	}
	if start >= 0 {
		addJetfuelString(body[start:], seen, &out)
	}
	return out
}

func isJetfuelStringRune(r rune) bool {
	return r == '\n' || r == '\r' || r == '\t' || r >= 0x20 && r != utf8.RuneError
}

func addJetfuelString(raw []byte, seen map[string]struct{}, out *[]string) {
	str := strings.TrimSpace(string(bytes.Trim(raw, "\x00")))
	if len(str) < 3 {
		return
	}
	if _, ok := seen[str]; ok {
		return
	}
	seen[str] = struct{}{}
	*out = append(*out, str)
}

func (jfr jetfuelLoginResponse) text() string {
	return strings.ToLower(strings.Join(jfr.strings, "\n"))
}

func (jfr jetfuelLoginResponse) hasPath(path string) bool {
	return slices.Contains(jfr.paths, path)
}

func (jfr jetfuelLoginResponse) hasField(field string) bool {
	return slices.Contains(jfr.fields, field)
}

func (jfr jetfuelLoginResponse) isStructuredActionless() bool {
	return len(jfr.raw) > 0 && len(jfr.paths) > 0 && len(jfr.fields) > 0
}

// X answers a rejected verification code with a small structured body that carries no next action.
func (jfr jetfuelLoginResponse) isActionlessRejection() bool {
	return len(jfr.raw) > 0 && len(jfr.paths) == 0 && len(jfr.fields) > 0
}

func (jfr jetfuelLoginResponse) passwordAction() string {
	for _, path := range jfr.paths {
		lower := strings.ToLower(path)
		if strings.Contains(lower, "password") {
			return path
		}
	}
	if jfr.hasField("password") || strings.Contains(jfr.text(), "password") {
		return endpoints.JETFUEL_LOGIN_ENTER_PASSWORD_PATH
	}
	return ""
}

func (jfr jetfuelLoginResponse) loginAcidAction() string {
	for _, path := range jfr.paths {
		if strings.Contains(strings.ToLower(path), "begin_login_acid") {
			return path
		}
	}
	return ""
}

func (jfr jetfuelLoginResponse) beginTwoFactorAction() string {
	for _, path := range jfr.paths {
		if strings.Contains(strings.ToLower(path), "begin_two_factor_auth") {
			return path
		}
	}
	return ""
}

func (jfr jetfuelLoginResponse) verificationAction() string {
	for _, path := range jfr.paths {
		lower := strings.ToLower(path)
		if strings.Contains(lower, "begin_two_factor_auth") {
			continue
		}
		if strings.Contains(lower, "two_factor") || strings.Contains(lower, "2fa") ||
			strings.Contains(lower, "challenge") || strings.Contains(lower, "verification") ||
			path == endpoints.JETFUEL_FINISH_LOGIN_ACID_PATH {
			return path
		}
	}
	return ""
}

func (jfr jetfuelLoginResponse) verificationActionForMethod(method WebLoginAuthMethod) string {
	if action := jfr.verificationAction(); action != "" {
		return action
	}
	if action := jfr.methodVerificationAction(method); action != "" {
		return action
	}
	if jfr.hasVerificationChallengeForMethod(method) {
		return endpoints.JETFUEL_FINISH_TWO_FACTOR_AUTH_PATH
	}
	return ""
}

func (jfr jetfuelLoginResponse) methodVerificationAction(method WebLoginAuthMethod) string {
	if method.Kind != WebLoginAuthMethodKindSMS {
		return ""
	}
	isPhoneNumberChallenge := jfr.isPhoneNumberChallenge()
	for _, path := range jfr.paths {
		lower := strings.ToLower(path)
		if strings.Contains(lower, "begin_two_factor_auth") || strings.Contains(lower, "resend") {
			continue
		}
		if isPhoneNumberChallenge &&
			(strings.Contains(lower, "phone") || strings.Contains(lower, "sms") ||
				strings.Contains(lower, "text") || strings.Contains(lower, "send")) {
			return path
		}
		if !isPhoneNumberChallenge && (strings.Contains(lower, "code") || strings.Contains(lower, "pin")) {
			return path
		}
	}
	return ""
}

func (jfr jetfuelLoginResponse) hasVerificationChallengeForMethod(method WebLoginAuthMethod) bool {
	text := jfr.text()
	if strings.Contains(text, "verification code") ||
		strings.Contains(text, "authentication code") ||
		strings.Contains(text, "two-factor code") ||
		strings.Contains(text, "two factor code") ||
		strings.Contains(text, "backup code") {
		return true
	}
	if method.Kind == WebLoginAuthMethodKindSMS &&
		(strings.Contains(text, "text message") || strings.Contains(text, "sms") ||
			isJetfuelPhoneNumberChallengeText(text) || jfr.hasExplicitPhoneNumberField()) {
		return true
	}
	return jfr.hasExplicitVerificationField()
}

func (jfr jetfuelLoginResponse) hasExplicitPhoneNumberField() bool {
	for _, field := range jfr.fields {
		lower := strings.ToLower(field)
		if lower == "phone_number" || lower == "phone" || lower == "loginacid" || lower == "login_acid" ||
			strings.Contains(lower, "phone") || strings.Contains(lower, "acid") {
			return true
		}
	}
	return false
}

func (jfr jetfuelLoginResponse) hasExplicitVerificationField() bool {
	for _, field := range jfr.fields {
		lower := strings.ToLower(field)
		if lower == "session_token" || lower == "prelude_dispatch_id" ||
			strings.Contains(lower, "csrf") || strings.Contains(lower, "oauth") ||
			strings.Contains(lower, "castle") {
			continue
		}
		if lower == "challenge_response" || lower == "verification_code" ||
			lower == "two_factor_code" || lower == "backup_code" ||
			lower == "code" || lower == "response" || lower == "token" ||
			strings.Contains(lower, "otp") || strings.Contains(lower, "phone") ||
			strings.Contains(lower, "acid") {
			return true
		}
	}
	return false
}

func (jfr jetfuelLoginResponse) verificationCodeFields() []string {
	if jfr.isPhoneNumberChallenge() {
		if fields := jfr.phoneNumberVerificationFields(); len(fields) > 0 {
			return fields
		}
	}
	fields := make([]string, 0, 8)
	text := jfr.text()
	preferred := []string{
		"challenge_response",
		"verification_code",
		"two_factor_code",
		"code",
		"token",
	}
	if strings.Contains(text, "backup code") {
		preferred = append([]string{"backup_code"}, preferred...)
	}
	for _, field := range preferred {
		if jfr.hasField(field) {
			fields = appendJetfuelVerificationField(fields, field)
		}
	}
	for _, field := range jfr.fields {
		lower := strings.ToLower(field)
		if field != lower {
			continue
		}
		if lower == "session_token" || lower == "prelude_dispatch_id" ||
			strings.Contains(lower, "csrf") || strings.Contains(lower, "oauth") ||
			strings.Contains(lower, "castle") {
			continue
		}
		if (strings.Contains(lower, "code") || strings.Contains(lower, "otp") ||
			strings.Contains(lower, "challenge") || strings.Contains(lower, "response") ||
			strings.Contains(lower, "token")) && !slices.Contains(preferred, field) {
			fields = append(fields, field)
		}
	}
	if len(fields) == 0 {
		return defaultJetfuelVerificationFields()
	}
	return fields
}

func (jfr jetfuelLoginResponse) phoneNumberVerificationFields() []string {
	fields := make([]string, 0, 4)
	for _, field := range []string{"phone_number", "phone", "LoginAcid", "login_acid"} {
		if jfr.hasField(field) {
			fields = appendJetfuelVerificationField(fields, field)
		}
	}
	if len(fields) > 0 {
		return fields
	}
	for _, field := range jfr.fields {
		lower := strings.ToLower(field)
		if lower == "session_token" || lower == "prelude_dispatch_id" ||
			strings.Contains(lower, "csrf") || strings.Contains(lower, "oauth") ||
			strings.Contains(lower, "castle") {
			continue
		}
		if strings.Contains(lower, "phone") || strings.Contains(lower, "acid") {
			fields = append(fields, field)
		}
	}
	if len(fields) > 0 {
		return fields
	}
	for _, field := range []string{"challenge_response", "response"} {
		if jfr.hasField(field) {
			fields = appendJetfuelVerificationField(fields, field)
		}
	}
	return fields
}

func appendJetfuelVerificationField(fields []string, field string) []string {
	field = strings.TrimSpace(field)
	if field == "" || slices.Contains(fields, field) {
		return fields
	}
	return append(fields, field)
}

func defaultJetfuelVerificationFields() []string {
	return []string{"challenge_response", "verification_code", "two_factor_code", "backup_code", "code"}
}

func (jfr jetfuelLoginResponse) uuidValue(field string) string {
	field = strings.ToLower(field)
	for i, str := range jfr.strings {
		if !strings.Contains(strings.ToLower(str), field) {
			continue
		}
		if uuid := firstJetfuelUUID(str); uuid != "" {
			return uuid
		}
		for next := i + 1; next < len(jfr.strings) && next <= i+6; next++ {
			if uuid := firstJetfuelUUID(jfr.strings[next]); uuid != "" {
				return uuid
			}
		}
	}
	return ""
}

func (jfr jetfuelLoginResponse) numericValue(field string) string {
	field = strings.ToLower(field)
	for i, str := range jfr.strings {
		if !strings.Contains(strings.ToLower(str), field) {
			continue
		}
		if id := firstJetfuelNumericID(str); id != "" {
			return id
		}
		for next := i + 1; next < len(jfr.strings) && next <= i+6; next++ {
			if id := firstJetfuelNumericID(jfr.strings[next]); id != "" {
				return id
			}
		}
	}
	return ""
}

func firstJetfuelUUID(value string) string {
	return jetfuelUUIDRegex.FindString(value)
}

func firstJetfuelNumericID(value string) string {
	return jetfuelNumericIDRegex.FindString(value)
}

func (jfr jetfuelLoginResponse) isAuthMethodChoice() bool {
	text := jfr.text()
	if strings.Contains(text, "select a method") ||
		strings.Contains(text, "choose the method") ||
		strings.Contains(text, "two_factor_method") ||
		strings.Contains(text, "two factor method") {
		return true
	}
	if strings.Contains(text, "verification code") || strings.Contains(text, "authentication code") ||
		strings.Contains(text, "backup code") || strings.Contains(text, "two-factor code") ||
		strings.Contains(text, "two factor code") {
		return false
	}
	return jfr.beginTwoFactorAction() != "" && jfr.hasAuthMethodToken()
}

func (jfr jetfuelLoginResponse) hasAuthMethodToken() bool {
	return slices.ContainsFunc(jfr.strings, func(str string) bool {
		_, ok := classifyJetfuelAuthMethod(str)
		return ok
	})
}

func (jfr jetfuelLoginResponse) authMethods() []WebLoginAuthMethod {
	if !jfr.isAuthMethodChoice() {
		return nil
	}
	methods := make([]WebLoginAuthMethod, 0, 3)
	methodIndex := 0
	for _, str := range jfr.strings {
		method, ok := classifyJetfuelAuthMethod(str)
		if !ok {
			continue
		}
		if updated := updateJetfuelAuthMethod(methods, method); updated {
			continue
		}
		method.Index = methodIndex
		methodIndex++
		methods = append(methods, method)
	}
	return methods
}

func classifyJetfuelAuthMethod(value string) (WebLoginAuthMethod, bool) {
	normalized := normalizeJetfuelMethodID(value)
	switch normalized {
	case "totp", "authenticatorapp", "authenticationapp":
		return WebLoginAuthMethod{
			ID:          "Totp",
			Name:        "Authenticator App",
			Description: "Use the code from your authentication app.",
			Kind:        WebLoginAuthMethodKindCode,
			Supported:   true,
		}, true
	case "backupcode":
		return WebLoginAuthMethod{
			ID:          "BackupCode",
			Name:        "Backup Code",
			Description: "Use a backup code from your X account settings.",
			Kind:        WebLoginAuthMethodKindBackupCode,
			Supported:   true,
		}, true
	case "sms", "smscode", "smsverification", "smsauth", "smsauthentication", "text", "textmessage", "textmessagecode", "textmessageauth", "textmessageauthentication", "phone", "phonecode", "phonenumber", "phoneverification", "phoneauth", "phoneauthentication", "mobile", "mobilephone":
		return WebLoginAuthMethod{
			ID:          "Sms",
			SubmitID:    jetfuelAuthMethodSubmitID("Sms", value),
			Name:        "Text Message",
			Description: "Get a code by text message.",
			Kind:        WebLoginAuthMethodKindSMS,
			Supported:   true,
		}, true
	case "u2fsecuritykey", "securitykey", "securitykeypc", "passkey":
		return WebLoginAuthMethod{
			ID:          "U2fSecurityKey",
			Name:        "Security Key PC",
			Description: "Security keys and passkeys only work with Login with Browser. To use one, add X with Login with Browser instead.",
			Kind:        WebLoginAuthMethodKindUnknown,
			Supported:   false,
		}, true
	default:
		return WebLoginAuthMethod{}, false
	}
}

func jetfuelAuthMethodSubmitID(canonicalID, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || normalizeJetfuelMethodID(raw) == normalizeJetfuelMethodID(canonicalID) {
		return ""
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return ""
	}
	return raw
}

func updateJetfuelAuthMethod(methods []WebLoginAuthMethod, method WebLoginAuthMethod) bool {
	normalized := normalizeJetfuelMethodID(method.ID)
	for i := range methods {
		if normalizeJetfuelMethodID(methods[i].ID) != normalized {
			continue
		}
		if methods[i].SubmitID == "" && method.SubmitID != "" {
			method.Index = methods[i].Index
			methods[i] = method
		}
		return true
	}
	return false
}

func normalizeJetfuelMethodID(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = strings.ReplaceAll(value, " ", "")
	value = strings.ReplaceAll(value, "_", "")
	value = strings.ReplaceAll(value, "-", "")
	value = strings.ReplaceAll(value, ".", "")
	return value
}

func (jfr jetfuelLoginResponse) verificationChallenge() *WebLoginChallenge {
	text := jfr.text()
	isPhoneNumber := jfr.isPhoneNumberChallenge()
	hint := "Verification code"
	inputKind := WebLoginChallengeInputKindCode
	if isPhoneNumber {
		hint = "Phone number"
		inputKind = WebLoginChallengeInputKindPhoneNumber
	}
	return &WebLoginChallenge{
		SubtaskID:   "JetfuelVerification",
		Hint:        hint,
		Description: jetfuelChallengeDescription(text),
		IsTwoFactor: !isPhoneNumber && (strings.Contains(text, "two-factor") || strings.Contains(text, "two factor") ||
			strings.Contains(text, "authentication code") || strings.Contains(text, "verification code") ||
			strings.Contains(text, "backup code") || strings.Contains(text, "totp")),
		InputKind: inputKind,
	}
}

func (jfr jetfuelLoginResponse) verificationChallengeForMethod(method WebLoginAuthMethod) *WebLoginChallenge {
	challenge := jfr.verificationChallenge()
	switch method.Kind {
	case WebLoginAuthMethodKindCode:
		challenge.Description = "Enter the code from your authentication app."
	case WebLoginAuthMethodKindBackupCode:
		challenge.Hint = "Backup code"
		challenge.Description = "Enter a backup code from X."
	case WebLoginAuthMethodKindSMS:
		if challenge.InputKind == WebLoginChallengeInputKindPhoneNumber {
			challenge.Description = "Enter the phone number associated with your X account."
		} else {
			challenge.Description = "Enter the code sent to your phone number."
		}
	}
	challenge.IsTwoFactor = challenge.InputKind != WebLoginChallengeInputKindPhoneNumber
	return challenge
}

func jetfuelChallengeDescription(text string) string {
	switch {
	case isJetfuelPhoneNumberChallengeText(text):
		return "Enter the phone number associated with your X account."
	case strings.Contains(text, "backup code"):
		return "Enter the code from your authentication app."
	case strings.Contains(text, "text message") || strings.Contains(text, "phone") || strings.Contains(text, "sms"):
		return "Enter the code sent to your phone number."
	case strings.Contains(text, "authentication code"):
		return "Enter the authentication code from X."
	case strings.Contains(text, "verification code"):
		return "Enter the verification code from X."
	default:
		return "X needs additional verification for this login."
	}
}

func (jfr jetfuelLoginResponse) isPhoneNumberChallenge() bool {
	if jfr.hasPath(endpoints.JETFUEL_FINISH_LOGIN_ACID_PATH) {
		return false
	}
	text := jfr.text()
	if strings.Contains(text, "verification code") || strings.Contains(text, "authentication code") ||
		strings.Contains(text, "backup code") || strings.Contains(text, "two-factor code") ||
		strings.Contains(text, "two factor code") || strings.Contains(text, "text message") ||
		strings.Contains(text, "sms") {
		return false
	}
	if isJetfuelPhoneNumberChallengeText(text) {
		return true
	}
	return jfr.hasField("phone_number") || jfr.hasField("phone") ||
		jfr.hasField("LoginAcid") || jfr.hasField("login_acid")
}

func isJetfuelPhoneNumberChallengeText(text string) bool {
	if !strings.Contains(text, "phone") {
		return false
	}
	return strings.Contains(text, "enter") || strings.Contains(text, "confirm") ||
		strings.Contains(text, "verify") || strings.Contains(text, "provide") ||
		strings.Contains(text, "associated")
}

func (jfr jetfuelLoginResponse) preludeSDKKey() string {
	for _, str := range jfr.strings {
		if key := jetfuelPreludeSDKKeyRegex.FindString(str); key != "" {
			return key
		}
	}
	return ""
}

func (jfr jetfuelLoginResponse) isComplete() bool {
	text := jfr.text()
	return strings.Contains(text, "/home") || strings.Contains(text, "open_account")
}

func (jfr jetfuelLoginResponse) loginError() error {
	text := jfr.text()
	switch {
	case strings.Contains(text, "official x apps") || strings.Contains(text, "use x.com"):
		return &WebLoginError{Code: 399, Message: "Please use X.com or official X apps to proceed with log in/sign up."}
	case strings.Contains(text, "temporarily limited") || strings.Contains(text, "try again later"):
		return &WebLoginError{Code: 399, Message: "We've temporarily limited your login. Please try again later."}
	case strings.Contains(text, "too many attempts") || strings.Contains(text, "try again in a few minutes"):
		return &WebLoginError{Code: 399, Message: "Too many attempts. Try again in a few minutes."}
	case strings.Contains(text, "missing_account") || strings.Contains(text, "not registered"):
		return &WebLoginError{Code: 32, Message: "This email or username is not registered yet."}
	case isJetfuelBadCredentialsText(text):
		return &WebLoginError{Code: 32, Message: "Wrong password"}
	case strings.Contains(text, "couldn't send you a text message"):
		return &WebLoginError{Message: "We couldn't send you a text message. Please check the number you entered."}
	case strings.Contains(text, "could not log you in") || strings.Contains(text, "couldn't log you in"):
		return &WebLoginError{Code: 399, Message: "Could not log you in now. Please try again later."}
	default:
		return nil
	}
}

func isJetfuelBadCredentialsText(text string) bool {
	return strings.Contains(text, "wrong password") ||
		strings.Contains(text, "incorrect password") ||
		strings.Contains(text, "invalid password") ||
		strings.Contains(text, "password you entered") ||
		strings.Contains(text, "password is incorrect") ||
		strings.Contains(text, "username and password") && strings.Contains(text, "did not match") ||
		strings.Contains(text, "invalid username or password") ||
		strings.Contains(text, "invalid credentials")
}
