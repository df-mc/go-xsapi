package sisu

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"sync"

	"github.com/df-mc/go-xsapi/v2/xal"
	"github.com/df-mc/go-xsapi/v2/xal/internal"
	"github.com/df-mc/go-xsapi/v2/xal/internal/timestamp"
	"github.com/df-mc/go-xsapi/v2/xal/nsal"
	"github.com/df-mc/go-xsapi/v2/xal/xasd"
	"github.com/df-mc/go-xsapi/v2/xal/xast"
	"github.com/df-mc/go-xsapi/v2/xal/xasu"
	"github.com/df-mc/go-xsapi/v2/xal/xsts"
	"github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"
)

// New creates a new Session using src as the [oauth2.TokenSource] that provides Microsoft
// Account (MSA) access tokens. If sc is non nil, it will be used to customize session behavior,
// including resuming from a previous Session using a Snapshot.
func (conf Config) New(src oauth2.TokenSource, sc *SessionConfig) *Session {
	if sc == nil {
		sc = &SessionConfig{}
	}

	s := &Session{
		config:           conf,
		msa:              src,
		device:           sc.DeviceTokenSource,
		client:           sc.HTTPClient,
		clientConfigured: sc.HTTPClient != nil,
	}
	if c := sc.Snapshot; c != nil {
		if sc.DeviceTokenSource == nil {
			panic("xal/sisu: DeviceTokenSource must be present in SessionConfig for re-using a Snapshot")
		}
		s.title = c.TitleToken
		s.user = c.UserToken
		s.xsts = maps.Clone(c.XSTSTokens) // will be filled if nil
	}
	if s.device == nil {
		s.device = xasd.ReuseTokenSource(conf.Config, nil, nil)
	}

	if s.client == nil {
		s.client = xal.ContextClient(context.Background())
	}
	if s.xsts == nil {
		s.xsts = make(map[string]*xsts.Token)
	}
	s.xstsGenerations = make(map[string]uint64)
	return s
}

// SessionConfig configures optional behavior when creating a Session.
type SessionConfig struct {
	// Snapshot contains previously issued tokens that may be reused.
	// When provided, the Session attempts to reuse contained tokens while
	// they remain valid.
	//
	// When reusing a Snapshot, the same DeviceTokenSource (and therefore
	// the same proof key) must also be provided. Otherwise, signed requests
	// will fail.
	Snapshot *Snapshot

	// DeviceTokenSource provides device tokens and exposes the private key
	// used to sign requests. If nil, a default token source is created from
	// [xasd.ReuseTokenSource].
	DeviceTokenSource xasd.TokenSource

	// HTTPClient is the HTTP client used to make requests.
	// It takes priority over a client stored in the context under [xal.HTTPClient].
	// If not present, a default client with a request timeout will be used instead.
	HTTPClient *http.Client
}

// Snapshot contains restorable authentication state for a Session.
//
// A Snapshot may be persisted and later supplied to SessionConfig
// to resume a previous session without repeating the full SISU flow.
//
// The proof key is not stored in Snapshot. The caller must reuse the
// same DeviceTokenSource when restoring.
type Snapshot struct {
	// TitleToken is the XAST token used to authenticate the title.
	TitleToken *xast.Token

	// UserToken is the XASU token used to authenticate the user.
	UserToken *xasu.Token

	// XSTSTokens is a map whose keys are relying parties and whose values are the corresponding XSTS tokens.
	// Each XSTS token is scoped to a relying party. A relying party is typically a URI (for example, "http"
	// or "rp" URI) that identifies the Xbox Live service the token is intended for.
	XSTSTokens map[string]*xsts.Token
}

// Session implements an authentication session for Xbox Live using SISU endpoints.
//
// A Session coordinates the complete Xbox authentication chain:
// - XASD (Xbox Authentication Services for Devices)
// - XAST (Xbox Authentication Services for Titles)
// - XASU (Xbox Authentication Services for Users)
// - XSTS (Xbox Secure Token Service)
//
// Tokens are acquired lazily and cached in memory. Expired tokens
// are refreshed automatically on demand.
//
// A Session may be resumed by persisting the result of [Session.Snapshot] and
// providing it through SessionConfig when creating a new Session.
// When restoring, the same [xasd.TokenSource] (and proof key) must be reused
// to ensure request signatures remain valid.
//
// Session is safe for concurrent use.
type Session struct {
	// config is the configuration for the application used to authenticate with
	// Xbox Live services. Most of them are constants and specific to the title.
	config Config

	// msa is the [oauth2.TokenSource] that supplies user's Microsoft Account
	// access tokens to authenticate with XASU.
	msa oauth2.TokenSource
	// device is the [xasd.TokenSource] that provides the device token and the
	// proof key used for identifying a device used for authentication and signing
	// the requests.
	device xasd.TokenSource

	// title is the last XAST token acquired for authenticating a title.
	title *xast.Token
	// userToken is the last known XASU token acquired for authenticating
	// a user.
	user *xasu.Token
	// tokenMu guards title and user tokens from concurrent read-write access.
	// It must be held when token acquisition is happening to avoid duplicate
	// requests.
	tokenMu sync.Mutex

	// xsts is the map whose keys are relying parties and whose values are the
	// corresponding XSTS tokens.
	xsts map[string]*xsts.Token
	// xstsMu guards xsts tokens from concurrent read-write access.
	xstsMu sync.Mutex
	// xstsGenerations tracks invalidations by relying party so an overlapping
	// acquisition cannot restore a rejected token.
	xstsGenerations map[string]uint64

	// resp is the last known response for SISU authorization request.
	// It contains title, user, and an XSTS token that relies on the
	// party "http://xboxlive.com" (aka. Authorization Token).
	resp *authorizationResponse
	// respMu guards SISU resp from concurrent read-write access.
	// It must be held while [authorize] is called to avoid duplicate
	// inflight requests.
	respMu sync.Mutex

	// client is the HTTP client used to make authentication requests.
	client *http.Client
	// clientConfigured reports whether client came from SessionConfig.HTTPClient.
	clientConfigured bool
}

// clientContext attaches the session client for token and NSAL requests. A context
// client only wins over the default: xsapi.Client always injects its own.
func (s *Session) clientContext(ctx context.Context) context.Context {
	if s.client == nil {
		return ctx
	}
	if existing, _ := ctx.Value(xal.HTTPClient).(*http.Client); existing != nil && !s.clientConfigured {
		return ctx
	}
	return context.WithValue(ctx, xal.HTTPClient, s.client)
}

// DeviceToken returns an XASD (Xbox Authentication Services for Device) token.
// The underlying token source is responsible for caching and refreshing the
// device token. Since device tokens are long-lived rate-limited, reusing a
// Snapshot together with the same DeviceTokenSource is recommended.
func (s *Session) DeviceToken(ctx context.Context) (*xasd.Token, error) {
	return s.device.DeviceToken(s.clientContext(ctx))
}

// TitleToken returns an XAST (Xbox Authentication Services for Title) token
// obtained via the SISU flow.
//
// The token is cached and reused while valid. If expired or missing,
// a new authorization request is performed.
//
// THe provided context controls request cancellation and deadlines.
func (s *Session) TitleToken(ctx context.Context) (*xast.Token, error) {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	if s.title != nil && s.title.Valid() {
		return s.title, nil
	}

	resp, err := s.authorize(ctx)
	if err != nil {
		return nil, fmt.Errorf("sisu: authorize: %w", err)
	}
	// The title token in SISU authorization response has already been validated.
	s.title = resp.TitleToken
	return s.title, nil
}

// UserToken returns an XASU (Xbox Authentication Services for User) token
// obtained via the SISU flow.
//
// The token is cached and reused while valid. If expired or missing,
// a new authorization request is performed.
//
// The provided context controls request cancellation and deadlines.
func (s *Session) UserToken(ctx context.Context) (*xasu.Token, error) {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	if s.user != nil && s.user.Valid() {
		return s.user, nil
	}

	resp, err := s.authorize(ctx)
	if err != nil {
		return nil, fmt.Errorf("sisu: authorize: %w", err)
	}
	// The user token in SISU authorization response has already been validated.
	s.user = resp.UserToken
	return s.user, nil
}

// Snapshot returns a copy of the current authentication state.
//
// The returned Snapshot may be persisted and later supplied via
// SessionConfig to resume the session.
func (s *Session) Snapshot() *Snapshot {
	// Lock/unlock mutexes in correct order (xstsMu -> tokenMu -> respMu) to avoid ABBA deadlocks.
	s.xstsMu.Lock()
	defer s.xstsMu.Unlock()

	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()

	s.respMu.Lock()
	title, user := s.title, s.user
	if s.resp != nil {
		// A default XSTS refresh renews resp without touching the cached title and user tokens.
		if !title.Valid() {
			title = s.resp.TitleToken
		}
		if !user.Valid() {
			user = s.resp.UserToken
		}
	}
	s.respMu.Unlock()

	return &Snapshot{
		TitleToken: title,
		UserToken:  user,
		XSTSTokens: maps.Clone(s.xsts),
	}
}

// XSTSToken requests an XSTS (Xbox Secure Token Service) token for
// the specified relying party.
//
// The relying party identifies the Xbox Live service for which the token
// is valid and determines the claims included in the token.
//
// XSTS tokens are cached per relying party and reused until expiration.
func (s *Session) XSTSToken(ctx context.Context, relyingParty string) (*xsts.Token, error) {
	return s.xstsToken(ctx, relyingParty, s.requestXSTS)
}

// xstsToken avoids caching an acquisition that overlaps an invalidation for the
// same relying party.
func (s *Session) xstsToken(ctx context.Context, relyingParty string, request func(context.Context, string) (*xsts.Token, error)) (*xsts.Token, error) {
	for {
		s.xstsMu.Lock()
		if token := s.xsts[relyingParty]; token.Valid() {
			// Re-use the cached XSTS token as possible.
			s.xstsMu.Unlock()
			return token, nil
		}
		generation := s.xstsGenerations[relyingParty]
		s.xstsMu.Unlock()

		token, err := request(ctx, relyingParty)
		if err != nil {
			return nil, err
		}
		if !token.Valid() {
			return nil, errors.New("xal/sisu: invalid XSTS token data")
		}

		s.xstsMu.Lock()
		if cached := s.xsts[relyingParty]; cached.Valid() {
			s.xstsMu.Unlock()
			return cached, nil
		}
		if s.xstsGenerations[relyingParty] != generation {
			s.xstsMu.Unlock()
			continue
		}
		s.xsts[relyingParty] = token
		s.xstsMu.Unlock()
		return token, nil
	}
}

// InvalidateXSTSToken removes rejected from the caches for relyingParty if it
// has not already been replaced. A subsequent XSTSToken call acquires a new
// token through the normal cache path.
func (s *Session) InvalidateXSTSToken(relyingParty string, rejected *xsts.Token) {
	if rejected == nil || rejected.Token == "" {
		return
	}

	// Keep both caches behind one invalidation boundary so a default-RP
	// acquisition cannot observe the new generation while still reusing s.resp.
	s.xstsMu.Lock()
	s.respMu.Lock()
	s.xstsGenerations[relyingParty]++
	if sameXSTSToken(s.xsts[relyingParty], rejected) {
		delete(s.xsts, relyingParty)
	}
	if s.resp != nil && sameXSTSToken(s.resp.AuthorizationToken, rejected) {
		s.resp = nil
	}
	s.respMu.Unlock()
	s.xstsMu.Unlock()
}

// sameXSTSToken reports whether a and b contain the same serialized token.
func sameXSTSToken(a, b *xsts.Token) bool {
	return a != nil && b != nil && a.Token == b.Token
}

// requestXSTS obtains a new XSTS token for the relying party.
//
// If relyingParty is the default relying party ("http://xboxlive.com"),
// it may be reused from cached SISU authorization response.
//
// Otherwise, it calls [xsts.Authorize] using the current XASD/XAST/XASU
// tokens, acquiring or refreshing them as necessary.
func (s *Session) requestXSTS(ctx context.Context, relyingParty string) (*xsts.Token, error) {
	if relyingParty == defaultRelyingParty {
		resp, err := s.authorize(ctx)
		if err != nil {
			return nil, fmt.Errorf("authorize: %w", err)
		}
		if resp.AuthorizationToken.Valid() {
			return resp.AuthorizationToken, nil
		}
	}

	device, err := s.DeviceToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("xal/sisu: request device token for XSTS token request: %w", err)
	}
	title, err := s.TitleToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("xal/sisu: request title token for XSTS token request: %w", err)
	}
	user, err := s.UserToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("xal/sisu: request user token for XSTS token request: %w", err)
	}

	return xsts.Authorize(s.clientContext(ctx), s.config.Config, s.ProofKey(), relyingParty, []xsts.UnderlyingToken{
		device,
		title,
		user,
	})
}

// ProofKey returns the ECDSA private key as the proof key of the token. It is used to sign
// requests for various Xbox Live services.
func (s *Session) ProofKey() *ecdsa.PrivateKey {
	return s.device.ProofKey()
}

// authorize performs the SISU authorization request.
//
// It exchanges Microsoft Account (MSA) access token and XASD token with
// XAST/XASU and an XSTS token that relies on the party ("http://xboxlive.com").
//
// The response is cached while valid.
func (s *Session) authorize(ctx context.Context) (*authorizationResponse, error) {
	s.respMu.Lock()
	defer s.respMu.Unlock()

	if s.resp != nil && s.resp.Valid() {
		return s.resp, nil
	}

	device, err := s.DeviceToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("xal/sisu: request device token for authorization: %w", err)
	}
	if device == nil || !device.Valid() {
		return nil, errors.New("xal/sisu: device token is invalid")
	}
	token, err := s.msa.Token()
	if err != nil {
		return nil, fmt.Errorf("xal/sisu: request access token for authorization: %w", err)
	}
	proofKey := s.ProofKey()
	if proofKey == nil {
		return nil, errors.New("xal/sisu: proof key is absent")
	}

	td, err := nsal.Default(s.clientContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("xal/sisu: resolve NSAL default title endpoints: %w", err)
	}

	buf := &bytes.Buffer{}
	defer buf.Reset()
	if err := json.NewEncoder(buf).Encode(&authorizationRequest{
		AccessToken:       "t=" + token.AccessToken,
		ClientID:          s.config.ClientID,
		DeviceToken:       device.Token,
		Sandbox:           s.config.Sandbox,
		UseModernGamerTag: true,
		SiteName:          "user.auth.xboxlive.com",
		RelyingParty:      defaultRelyingParty,
		ProofKey:          internal.ProofKey(proofKey),
	}); err != nil {
		return nil, fmt.Errorf("encode request body: %w", err)
	}

	requestURL := endpoint.JoinPath("authorize").String()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, buf)
	if err != nil {
		return nil, fmt.Errorf("make request: %w", err)
	}
	req.Header.Set("User-Agent", s.config.UserAgent)
	_, policy, ok := td.Match(req.URL)
	if !ok {
		return nil, fmt.Errorf("xal/sisu: NSAL title endpoint not found for %q", req.URL)
	}
	if err := policy.Sign(req, buf.Bytes(), proofKey, timestamp.Now()); err != nil {
		return nil, fmt.Errorf("xal/sisu: sign request: %w", err)
	}

	resp, err := xal.ContextClient(s.clientContext(ctx)).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	timestamp.Update(resp.Header)

	switch resp.StatusCode {
	case http.StatusOK:
		var r *authorizationResponse
		if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
			return nil, fmt.Errorf("decode response body: %w", err)
		}
		if !r.Valid() {
			return nil, errors.New("xal/sisu: invalid authorization response")
		}
		s.resp = r
		return r, nil
	default:
		errs := []error{
			xal.UnexpectedStatus(resp),
			wwwAuthenticate(resp.Header),
		}
		xerr := resp.Header.Get("X-Err")
		if xerr != "" {
			n, err := strconv.ParseUint(xerr, 10, 32)
			if err != nil {
				errs = append(errs, fmt.Errorf("parse X-Err header as numerical error code: %w", err))
			} else {
				code := ErrorCode(n)
				//noinspection GoDirectComparisonOfErrors
				if code == ErrorCodeAccountCreationRequired {
					acct, err := accountCreationRequired(resp, device, proofKey, "")
					if err != nil {
						errs = append(errs, fmt.Errorf("generate account creation URL: %w", err))
					} else {
						errs = append(errs, acct, code)
						return nil, errors.Join(errs...)
					}
				} else if resp.Header.Get("X-SessionId") != "" {
					if u, err := signedWebPageURL(resp, device, proofKey, ""); err == nil {
						errs = append(errs, &WebPageError{Code: code, URL: u})
					}
				}
				errs = append(errs, code)
			}
		}
		return nil, errors.Join(errs...)
	}
}

// wwwAuthenticate returns an error wrapping the value fo the 'WWW-Authenticate' response header,
// or nil if the header is absent.
func wwwAuthenticate(header http.Header) error {
	value := header.Get("WWW-Authenticate")
	if value == "" {
		return nil
	}
	return fmt.Errorf("WWW-Authenticate: %s", value)
}

const defaultSISURedirectURI = "https://sisu.xboxlive.com/sisu_desktop.srf"

// accountCreationRequired generates a URL that the user can visit to create a new Xbox Live
// account and link it their Microsoft Account. The device token and proof key is used to sign
// the WebPage field contained in the response so that the user is automatically authenticated
// regardless of which browser session opens the link.
func accountCreationRequired(resp *http.Response, device *xasd.Token, proofKey *ecdsa.PrivateKey, redirectURI string) (*AccountCreationRequiredError, error) {
	u, err := signedWebPageURL(resp, device, proofKey, redirectURI)
	if err != nil {
		return nil, err
	}
	return &AccountCreationRequiredError{
		SignupURL: u,
	}, nil
}

// signedWebPageURL builds a device-signed SISU web page URL from an authorization error response.
func signedWebPageURL(resp *http.Response, device *xasd.Token, proofKey *ecdsa.PrivateKey, redirectURI string) (*url.URL, error) {
	sessionID := resp.Header.Get("X-SessionId")
	if sessionID == "" {
		return nil, errors.New("xal/sisu: X-SessionId header is absent from authorization response")
	}
	if device == nil || device.DisplayClaims.DeviceInfo.DeviceID == "" {
		return nil, errors.New("xal/sisu: device ID is absent from device token")
	}

	var r *authorizationResponse
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, fmt.Errorf("decode response body: %w", err)
	}
	if r == nil || r.WebPage == "" {
		return nil, errors.New("xal/sisu: web page URL is absent from authorization response")
	}

	reqURL := endpoint.JoinPath("proxy")
	reqURL.RawQuery = url.Values{
		"sessionid": []string{sessionID},
	}.Encode()
	signingRequest, err := http.NewRequest(http.MethodPost, reqURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("make request for computing signature: %w", err)
	}
	signature, err := nsal.AuthPolicy.Generate(signingRequest, nil, proofKey, timestamp.Now())
	if err != nil {
		return nil, fmt.Errorf("generate signature: %w", err)
	}

	u, err := url.Parse(r.WebPage)
	if err != nil {
		return nil, fmt.Errorf("xal/sisu: parse web page URL: %w", err)
	}
	if redirectURI == "" {
		redirectURI = defaultSISURedirectURI
	}
	q := u.Query()
	q.Set("sig", base64.StdEncoding.EncodeToString(signature))
	q.Set("did", "0x"+device.DisplayClaims.DeviceInfo.DeviceID)
	q.Set("redirect", redirectURI)
	q.Set("sid", sessionID)
	u.RawQuery = q.Encode()
	return u, nil
}

// ErrorCode represents a numeric error code returned by SISU and other Xbox Live services.
// Wire values arrive as unsigned decimal (for example 2148916227 for 0x8015DC03), while the
// constants below use the documented Xbox hex HRESULT values.
// An error returned by this package may wrap an ErrorCode alongside other errors.
// Use [errors.As] to extract it:
//
//	var code sisu.ErrorCode
//	if errors.As(err, &code) {
//	    // handle code
//	}
type ErrorCode uint32

// String returns a human-readable description of the error code suitable for display to users.
func (c ErrorCode) String() (s string) {
	switch c {
	case ErrorCodeAccountSuspended:
		s = "Your account has been suspended from Xbox Live due to a violation of the Community Standards. Visit https://enforcement.xbox.com for details"
	case ErrorCodeParentallyRestricted:
		s = "Online features have been disabled for this account by a guardian. A guardian can manage their family settings at https://accounts.microsoft.com/family"
	case ErrorCodeTermsOfUseNotAccepted:
		s = "You must accept Terms of Use on your Microsoft Account before signing in"
	case ErrorCodeCountryNotAuthorized:
		s = "Xbox Live is not available in your country"
	case ErrorCodeAgeVerificationRequired:
		s = "You must complete age verification on this Microsoft Account before signing in to Xbox Live"
	case ErrorCodeScreenTimeExceeded:
		s = "You have reached the screen time limit set by a guardian. A guardian can adjust the limit at https://accounts.microsoft.com/family"
	case ErrorCodeChildNotInFamily:
		s = "This account belongs to a user under 18 who has not been added to a family group. A guardian must add the account at https://accounts.microsoft.com/family"
	case ErrorCodeAccountCreationRequired:
		s = "No Xbox Live account is linked to this Microsoft Account. Please create one to continue"
	case ErrorCodeAccountNameChangeRequired:
		s = "Your gamertag is no longer valid. Please follow the steps at https://support.xbox.com/en-us/help/account-profile/profile/change-xbox-live-gamertag and choose a new one to continue"
	case ErrorCodeSignInCountByDeviceTypeExceeded:
		s = "You are already signed in on the maximum number of devices of this type. Sign out from another device and try again"
	case ErrorCodeTitleSinglePointOfPresenceViolated:
		s = "You are already signed in to this title on another device. Sign out from another device and try again"
	default:
		return fmt.Sprintf("unknown error code: 0x%X", uint32(c))
	}
	// We can't use %#X because it also capitalizes the X letter like 0X23EEB3
	return fmt.Sprintf("%s (error code 0x%X)", s, uint32(c))
}

// Error implements the error interface so it can be wrapped alongside other related errors.
func (c ErrorCode) Error() string {
	return fmt.Sprintf("xal/sisu: %s", c.String())
}

const (
	// ErrorCodeAccountSuspended indicates that the user has been banned from Xbox Live for
	// violating one or more [Community Standards](https://www.xbox.com/en-US/legal/community-standards).
	// Refer to https://enforcement.xbox.com for details.
	ErrorCodeAccountSuspended ErrorCode = 0x8015DC03

	// ErrorCodeParentallyRestricted indicates that the user has been restricted from
	// accessing online features by parental controls.
	ErrorCodeParentallyRestricted ErrorCode = 0x8015DC05

	// ErrorCodeTermsOfUseNotAccepted indicates that the user must accept Microsoft's
	// Terms of Use before signing in.
	ErrorCodeTermsOfUseNotAccepted ErrorCode = 0x8015DC0A

	// ErrorCodeCountryNotAuthorized indicates that Xbox Live is not available in the
	// user's region.
	ErrorCodeCountryNotAuthorized ErrorCode = 0x8015DC0B

	// ErrorCodeAgeVerificationRequired indicates that the user must complete age
	// verification on their Microsoft Account before signing in to Xbox Live.
	ErrorCodeAgeVerificationRequired ErrorCode = 0x8015DC0C

	// ErrorCodeScreenTimeExceeded indicates that the user has exceeded the daily
	// screen time limit configured by a parent. The limit can be adjusted at
	// https://account.microsoft.com/family.
	ErrorCodeScreenTimeExceeded ErrorCode = 0x8015DC0D

	// ErrorCodeChildNotInFamily indicates that the user is under 18 has not yet been
	// added to a family group. A parent must add the child account at
	// https://accounts.microsoft.com/family before signing in to Xbox Live.
	ErrorCodeChildNotInFamily ErrorCode = 0x8015DC0E

	// ErrorCodeAccountCreationRequired indicates that no Xbox Live account is linked to
	// the user's Microsoft Account. When this error occurs, the response body typically contains
	// a partial authorization response that includes a WebPage field. Adding the required
	// authentication query parameters to that URL allows the user to visit it and create
	// a new Xbox Live account in any browser session.
	ErrorCodeAccountCreationRequired ErrorCode = 0x8015DC09

	// ErrorCodeAccountNameChangeRequired indicates that the user must update their
	// gamertag before sign-in can proceed. This might be caused when using an inappropriate gamertag.
	ErrorCodeAccountNameChangeRequired ErrorCode = 0x8015DC13

	// ErrorCodeSignInCountByDeviceTypeExceeded indicates that the user is already signed
	// in on the maximum number of allowed devices of this type and must sign out elsewhere
	// before signing in.
	ErrorCodeSignInCountByDeviceTypeExceeded ErrorCode = 0x8015DC16

	// ErrorCodeTitleSinglePointOfPresenceViolated indicates that the user is already
	// signed in to the same title on another device. They must sign out from that session
	// before signing in on this device. This restriction may apply only to certain titles.
	ErrorCodeTitleSinglePointOfPresenceViolated ErrorCode = 0x8015DC1E
)

// AccountCreationRequiredError is returned when the Microsoft Account has no linked Xbox Live
// account. Callers should unwrap this error and direct the user to [AccountCreationRequiredError.SignupURL]
// to complete account creation.
type AccountCreationRequiredError struct {
	// SignupURL is the Xbox Live account creation page derived from the SISU authorization
	// response. Query parameters embedded in the URL authenticate the user automatically,
	// ensuring the newly created Xbox Live account is linked to the correct Microsoft Account
	// regardless of which browser opens the link.
	//
	// Because of the reason described above, it carries a signature in the query and must not be
	// shared publicly.
	//
	// An optional 'redirect' query parameter may be appended to the URL. After the user
	// completes account creation, they will be redirected to that destination. No sensitive
	// data is included in the redirect.
	SignupURL *url.URL
}

// Error implements the error interface.
func (e *AccountCreationRequiredError) Error() string {
	return "xal/sisu: Xbox Live account not linked to Microsoft Account; inspect AccountCreationRequiredError.SignupURL to continue account creation"
}

// Unwrap exposes AccountCreationRequiredError as a WebPageError so callers handling
// interactive SISU remediation pages can inspect all signed web pages through one type.
func (e *AccountCreationRequiredError) Unwrap() error {
	if e == nil || e.SignupURL == nil {
		return nil
	}
	return &WebPageError{Code: ErrorCodeAccountCreationRequired, URL: e.SignupURL}
}

// SignupURLFor returns a copy of SignupURL with custom redirect and optional state query parameters.
// The embedded signature only covers the SISU proxy session ID, so changing redirect or state keeps it valid.
func (e *AccountCreationRequiredError) SignupURLFor(redirectURI, state string) *url.URL {
	if e == nil || e.SignupURL == nil {
		return nil
	}
	return cloneSignedURL(e.SignupURL, redirectURI, state)
}

// WebPageError is returned when SISU responds with a signed remediation web page for an error code
// other than account creation (such as terms acceptance, age verification, or gamertag change).
type WebPageError struct {
	Code ErrorCode
	URL  *url.URL
}

// Error implements the error interface without exposing the signed URL.
func (e *WebPageError) Error() string {
	return fmt.Sprintf("xal/sisu: interactive remediation required (error code 0x%X)", uint32(e.Code))
}

// URLFor returns a copy of URL with custom redirect and optional state query parameters.
func (e *WebPageError) URLFor(redirectURI, state string) *url.URL {
	if e == nil || e.URL == nil {
		return nil
	}
	return cloneSignedURL(e.URL, redirectURI, state)
}

func cloneSignedURL(base *url.URL, redirectURI, state string) *url.URL {
	cloned := *base
	q := cloned.Query()
	if redirectURI != "" {
		q.Set("redirect", redirectURI)
	}
	if state != "" {
		q.Set("state", state)
	}
	cloned.RawQuery = q.Encode()
	return &cloned
}

// defaultRelyingParty is the default relying party desired on the Authorization Token present in
// SISU authorization response.
const defaultRelyingParty = "http://xboxlive.com"

// authorizationRequest describes the JSON payload used to authorize with SISU.
//
// The request must be signed using the proof key associated with the XASD token.
// The public key is embedded in this payload via the ProofKey field.
type authorizationRequest struct {
	// AccessToken is the OAuth2 access token for the user's Microsoft Account (MSA).
	//
	// The value is typically prefixed with "t=" or "d=" when sent to SISU.
	// It is typically obtained via the Authorization Code Flow (interactive login),
	// or the Device Authorization Flow (device code flow).
	//
	// The access token identifies the Microsoft Account being linked to Xbox
	// services and is exchanged for an XASU token.
	AccessToken string

	// ClientID is the OAuth2 Client ID associated with the title.
	// It must match the client ID used to obtain the Microsoft Account
	// access token.
	ClientID string `json:"AppId"`

	// DeviceToken is the XASD token associated with the user.
	// It represents the device initiating the authentication flow and is
	// bound to the proof key.
	DeviceToken string

	// ProofKey is the JSON Web Key representation of the ECDSA public
	// key corresponding to the device's private proof key.
	//
	// The corresponding private key must be used to sign the request. SISU
	// verifies the signature using this public key to ensure that request
	// originates from the device that owns the XASD token.
	ProofKey jose.JSONWebKey

	// RelyingParty specifies the party for which the returned Authorization Token
	// should be valid. It is typically "http://xboxlive.com". Additional XSTS tokens
	// targeting other relying parties must be requested separately via [xsts.Authorize].
	RelyingParty string

	// Sandbox is the sandbox ID in the configuration used for SISU authorization.
	// It is typically 'RETAIL' for most retail titles.
	Sandbox string

	// SessionID is the ID used for SISU authentication flow.
	// It is only used for devices that use SISU webviews, mainly Android and iOS devices.
	SessionID string `json:"SessionId,omitempty"`

	// SiteName is unknown, seemingly the site used for authorization.
	// It is always "user.auth.xboxlive.com".
	SiteName string `json:"SiteName,omitempty"`

	// UseModernGamerTag indicates whether the authentication flow should
	// use the modern gamertag when signing in. This should generally be set
	// to true for modern titles.
	UseModernGamerTag bool `json:"UseModernGamertag"`
}

// authorizationResponse represents the JSON payload returned by a
// successful JSON authorization request.
//
// A successful response contains XAST/XASU/XSTS tokens.
// These tokens together establish the authenticated Xbox Live
// session for the device, title, and user.
type authorizationResponse struct {
	// TitleToken is the XAST token bound to the title ID associated with
	// the specified OAuth2 ClientID used in the authorization request.
	TitleToken *xast.Token

	// UserToken is the XASU token that represented the authenticated
	// Microsoft Account (MSA) as an Xbox user identity. This token is
	// required when requesting XSTS tokens for Xbox Live services.
	UserToken *xasu.Token

	// AuthorizationToken is the XSTS token issued for the relying party
	// specified in the corresponding authorizationRequest.
	//
	// For SISU authorization, this is typically scoped to the default
	// relying party ("http://xboxlive.com"). Additional XSTS tokens for
	// other relying parties must be obtained separately via [xsts.Authorize].
	AuthorizationToken *xsts.Token

	// WebPage is the URL locating to the SISU's login page.
	// It may be a web page that indicates the user must complete additional
	// steps in a browser (for example, account creation or consent).
	WebPage string
}

// Valid returns whether the authorizationResponse is valid.
func (resp *authorizationResponse) Valid() bool {
	return resp != nil && resp.TitleToken.Valid() && resp.UserToken.Valid() && resp.AuthorizationToken.Valid()
}

// endpoint is the base URL for the SISU.
var endpoint = &url.URL{
	Scheme: "https",
	Host:   "sisu.xboxlive.com",
}
