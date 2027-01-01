package sisu

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/df-mc/go-xsapi/v2/xal"
	"github.com/df-mc/go-xsapi/v2/xal/xasd"
	"github.com/df-mc/go-xsapi/v2/xal/xast"
	"github.com/df-mc/go-xsapi/v2/xal/xasu"
	"github.com/df-mc/go-xsapi/v2/xal/xsts"
	"golang.org/x/oauth2"
)

func TestErrorCodeWireValues(t *testing.T) {
	t.Parallel()

	cases := []struct {
		wire string
		want ErrorCode
	}{
		{wire: "2148916227", want: ErrorCodeAccountSuspended},
		{wire: "2148916233", want: ErrorCodeAccountCreationRequired},
		{wire: "2148916236", want: ErrorCodeAgeVerificationRequired},
	}
	for _, tc := range cases {
		t.Run(tc.wire, func(t *testing.T) {
			t.Parallel()
			n, err := strconv.ParseUint(tc.wire, 10, 32)
			if err != nil {
				t.Fatalf("ParseUint(%q): %v", tc.wire, err)
			}
			if got := ErrorCode(n); got != tc.want {
				t.Fatalf("ErrorCode(%d) = %#x, want %#x", n, got, tc.want)
			}
		})
	}

	var code ErrorCode
	if !errors.As(ErrorCodeAccountSuspended, &code) {
		t.Fatal("errors.As failed for ErrorCodeAccountSuspended")
	}
	if code != ErrorCodeAccountSuspended {
		t.Fatalf("errors.As code = %#x, want %#x", code, ErrorCodeAccountSuspended)
	}
}

func TestAccountCreationRequiredErrorDoesNotExposeSignupURL(t *testing.T) {
	signupURL, err := url.Parse("https://sisu.xboxlive.com/create?sig=sensitive")
	if err != nil {
		t.Fatalf("parse signup URL: %v", err)
	}
	errText := (&AccountCreationRequiredError{SignupURL: signupURL}).Error()
	if strings.Contains(errText, "sensitive") || strings.Contains(errText, signupURL.String()) {
		t.Fatalf("AccountCreationRequiredError.Error() leaked signup URL: %q", errText)
	}
}

func TestAuthorizeRejectsNilDeviceToken(t *testing.T) {
	session := (Config{}).New(staticMSATokenSource{}, &SessionConfig{
		DeviceTokenSource: staticDeviceTokenSource{},
	})

	_, err := session.authorize(context.Background())
	if err == nil || !strings.Contains(err.Error(), "device token is invalid") {
		t.Fatalf("authorize error = %v, want invalid device token", err)
	}
}

func TestAuthorizeRejectsNilProofKey(t *testing.T) {
	session := (Config{}).New(staticMSATokenSource{}, &SessionConfig{
		DeviceTokenSource: staticDeviceTokenSource{token: &xasd.Token{
			Token:    "device-token",
			NotAfter: time.Now().Add(time.Hour),
		}},
	})

	_, err := session.authorize(context.Background())
	if err == nil || !strings.Contains(err.Error(), "proof key is absent") {
		t.Fatalf("authorize error = %v, want absent proof key", err)
	}
}

func TestSessionDefaultHTTPClientHasTimeout(t *testing.T) {
	session := (Config{}).New(staticMSATokenSource{}, nil)
	if session.client != xal.ContextClient(context.Background()) {
		t.Fatalf("session client = %p, want XAL default client %p", session.client, xal.ContextClient(context.Background()))
	}
}

func TestXSTSTokenDoesNotHoldCacheLockDuringTokenRequest(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate proof key: %v", err)
	}
	validUntil := time.Now().Add(time.Hour)
	var session *Session
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://xsts.auth.xboxlive.com/xsts/authorize" {
			return nil, errors.New("unexpected request URL: " + req.URL.String())
		}
		if _, err := session.XSTSToken(req.Context(), defaultRelyingParty); err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body: io.NopCloser(strings.NewReader(`{
				"IssueInstant":"2026-01-01T00:00:00Z",
				"NotAfter":"` + validUntil.Format(time.RFC3339) + `",
				"Token":"playfab-xsts",
				"DisplayClaims":{"xui":[{"uhs":"user"}]}
			}`)),
			Request: req,
		}, nil
	})}
	session = (Config{}).New(staticMSATokenSource{}, &SessionConfig{
		DeviceTokenSource: staticDeviceTokenSource{
			token: &xasd.Token{
				Token:    "device-token",
				NotAfter: validUntil,
			},
			proofKey: key,
		},
		HTTPClient: client,
	})
	session.title = &xast.Token{
		Token:    "title-token",
		NotAfter: validUntil,
	}
	session.user = &xasu.Token{
		Token:    "user-token",
		NotAfter: validUntil,
	}
	session.xsts[defaultRelyingParty] = &xsts.Token{
		Token:    "default-xsts",
		NotAfter: validUntil,
		DisplayClaims: xsts.DisplayClaims{UserInfo: []xsts.UserInfo{{
			UserInfo: xasu.UserInfo{UserHash: "user"},
		}}},
	}

	ctx := context.WithValue(context.Background(), xal.HTTPClient, client)
	done := make(chan error, 1)
	go func() {
		_, err := session.XSTSToken(ctx, "https://b980a380.minecraft.playfabapi.com/")
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("XSTSToken: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("XSTSToken deadlocked while requesting a non-default relying party")
	}
}

func TestSessionInvalidatesOnlyRejectedRelyingParty(t *testing.T) {
	rejected := validXSTSToken("rejected")
	replacement := validXSTSToken("replacement")
	other := validXSTSToken("other")
	session := (Config{}).New(staticMSATokenSource{}, nil)
	session.xsts[defaultRelyingParty] = rejected
	session.xsts["https://example.com/"] = other
	session.resp = &authorizationResponse{AuthorizationToken: rejected}

	session.InvalidateXSTSToken(defaultRelyingParty, rejected)
	if _, ok := session.xsts[defaultRelyingParty]; ok {
		t.Fatal("rejected token remained cached")
	}
	if session.resp != nil {
		t.Fatal("SISU response containing rejected token remained cached")
	}
	if session.xsts["https://example.com/"] != other {
		t.Fatal("token for another relying party was invalidated")
	}

	session.xsts[defaultRelyingParty] = replacement
	session.resp = &authorizationResponse{AuthorizationToken: replacement}
	session.InvalidateXSTSToken(defaultRelyingParty, rejected)
	if session.xsts[defaultRelyingParty] != replacement || session.resp.AuthorizationToken != replacement {
		t.Fatal("late rejection removed the replacement token")
	}
}

func TestSessionDoesNotCacheTokenFetchedDuringSameRelyingPartyInvalidation(t *testing.T) {
	rejected := validXSTSToken("rejected")
	replacement := validXSTSToken("replacement")
	session := (Config{}).New(staticMSATokenSource{}, nil)
	fetchStarted, allowFetch := make(chan struct{}), make(chan struct{})
	var calls int
	request := func(context.Context, string) (*xsts.Token, error) {
		calls++
		if calls == 1 {
			close(fetchStarted)
			<-allowFetch
			return rejected, nil
		}
		return replacement, nil
	}

	type result struct {
		token *xsts.Token
		err   error
	}
	done := make(chan result, 1)
	go func() {
		token, err := session.xstsToken(context.Background(), defaultRelyingParty, request)
		done <- result{token: token, err: err}
	}()

	<-fetchStarted
	session.InvalidateXSTSToken(defaultRelyingParty, rejected)
	close(allowFetch)
	got := <-done
	if got.err != nil {
		t.Fatalf("XSTSToken: %v", got.err)
	}
	if got.token != replacement {
		t.Fatal("XSTSToken returned the token fetched before invalidation")
	}
	if calls != 2 {
		t.Fatalf("token requests = %d, want 2", calls)
	}
	if cached := session.xsts[defaultRelyingParty]; cached != replacement {
		t.Fatal("token fetched before invalidation was restored to the cache")
	}
}

func TestSessionOtherRelyingPartyInvalidationDoesNotRestartAcquisition(t *testing.T) {
	const acquiringRelyingParty = "https://example.com/acquiring"
	const invalidatedRelyingParty = "https://example.com/invalidated"
	acquired := validXSTSToken("acquired")
	rejected := validXSTSToken("rejected")
	session := (Config{}).New(staticMSATokenSource{}, nil)
	session.xsts[invalidatedRelyingParty] = rejected
	fetchStarted, allowFetch := make(chan struct{}), make(chan struct{})
	var calls int
	request := func(context.Context, string) (*xsts.Token, error) {
		calls++
		close(fetchStarted)
		<-allowFetch
		return acquired, nil
	}

	done := make(chan struct {
		token *xsts.Token
		err   error
	}, 1)
	go func() {
		token, err := session.xstsToken(context.Background(), acquiringRelyingParty, request)
		done <- struct {
			token *xsts.Token
			err   error
		}{token: token, err: err}
	}()

	<-fetchStarted
	session.InvalidateXSTSToken(invalidatedRelyingParty, rejected)
	close(allowFetch)
	got := <-done
	if got.err != nil {
		t.Fatalf("XSTSToken: %v", got.err)
	}
	if got.token != acquired {
		t.Fatal("unrelated invalidation changed the acquired token")
	}
	if calls != 1 {
		t.Fatalf("token requests = %d, want 1", calls)
	}
}

func validXSTSToken(value string) *xsts.Token {
	return &xsts.Token{
		Token:         value,
		NotAfter:      time.Now().Add(time.Hour),
		DisplayClaims: xsts.DisplayClaims{UserInfo: []xsts.UserInfo{{}}},
	}
}

type staticMSATokenSource struct{}

func (staticMSATokenSource) Token() (*oauth2.Token, error) {
	return &oauth2.Token{AccessToken: "msa-token"}, nil
}

type staticDeviceTokenSource struct {
	token    *xasd.Token
	proofKey *ecdsa.PrivateKey
}

func (s staticDeviceTokenSource) DeviceToken(context.Context) (*xasd.Token, error) {
	return s.token, nil
}

func (s staticDeviceTokenSource) ProofKey() *ecdsa.PrivateKey {
	return s.proofKey
}

// Reusing one Snapshot across two Sessions must not alias their mutable XSTSTokens maps.
func TestSnapshotRestorationClonesXSTSTokensMap(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	dev := staticDeviceTokenSource{
		token:    &xasd.Token{Token: "dev", NotAfter: time.Now().Add(time.Hour)},
		proofKey: key,
	}
	snap := &Snapshot{
		XSTSTokens: map[string]*xsts.Token{defaultRelyingParty: validXSTSToken("initial")},
	}
	s1 := (Config{}).New(staticMSATokenSource{}, &SessionConfig{DeviceTokenSource: dev, Snapshot: snap})
	s2 := (Config{}).New(staticMSATokenSource{}, &SessionConfig{DeviceTokenSource: dev, Snapshot: snap})
	s1.xsts["https://other.example/"] = validXSTSToken("other")
	if _, leaked := s2.xsts["https://other.example/"]; leaked {
		t.Fatal("mutating s1.xsts mutated s2.xsts via shared Snapshot map")
	}
}

// accountCreationRequired must reject JSON null without panicking, honor RedirectURI, and allow custom redirect/state.
func TestAccountCreationRequiredNilAndRedirect(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	dev := &xasd.Token{
		Token:         "dev",
		NotAfter:      time.Now().Add(time.Hour),
		DisplayClaims: xasd.DisplayClaims{DeviceInfo: xasd.DeviceInfo{DeviceID: "abcd"}},
	}

	nullResp := &http.Response{
		StatusCode: http.StatusUnauthorized,
		Header:     http.Header{"X-Sessionid": {"sess-1"}},
		Body:       io.NopCloser(strings.NewReader("null")),
	}
	if _, err := accountCreationRequired(nullResp, dev, key, "ms-xal-1://auth"); err == nil {
		t.Fatal("expected error for JSON null body")
	}

	okResp := &http.Response{
		StatusCode: http.StatusUnauthorized,
		Header:     http.Header{"X-Sessionid": {"sess-1"}},
		Body:       io.NopCloser(strings.NewReader(`{"WebPage":"https://sisu.xboxlive.com/client/v68/create"}`)),
	}
	acct, err := accountCreationRequired(okResp, dev, key, "")
	if err != nil {
		t.Fatalf("accountCreationRequired: %v", err)
	}
	if got := acct.SignupURL.Query().Get("redirect"); got != defaultSISURedirectURI {
		t.Fatalf("redirect = %q, want %q", got, defaultSISURedirectURI)
	}
	var wp *WebPageError
	if !errors.As(acct, &wp) || wp.Code != ErrorCodeAccountCreationRequired || wp.URL != acct.SignupURL {
		t.Fatalf("AccountCreationRequiredError did not unwrap to WebPageError: %+v", wp)
	}
	custom := acct.SignupURLFor("ms-xal-2://auth", "st-42")
	if custom.Query().Get("redirect") != "ms-xal-2://auth" || custom.Query().Get("state") != "st-42" {
		t.Fatalf("SignupURLFor query = %q", custom.RawQuery)
	}
	if acct.SignupURL.Query().Get("state") != "" {
		t.Fatal("SignupURLFor mutated original SignupURL")
	}
}

// WebPageError.Error must never leak the signed URL.
func TestWebPageErrorDoesNotExposeURL(t *testing.T) {
	u, _ := url.Parse("https://sisu.xboxlive.com/remediate?sig=topsecret")
	got := (&WebPageError{Code: ErrorCodeTermsOfUseNotAccepted, URL: u}).Error()
	if strings.Contains(got, "topsecret") {
		t.Fatalf("WebPageError.Error() leaked URL: %q", got)
	}
}

// A context client, which xsapi.Client always injects, must only replace the session's default client.
func TestSessionConfiguredHTTPClientOverridesContextClient(t *testing.T) {
	validUntil := time.Now().Add(time.Hour)
	recordingClient := func(hosts *[]string) *http.Client {
		return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			*hosts = append(*hosts, req.URL.Host)
			body := `{"NotAfter":"` + validUntil.Format(time.RFC3339) + `","Token":"token","DisplayClaims":`
			switch req.URL.Host {
			case "device.auth.xboxlive.com":
				body += `{"xdi":{"did":"device"}}}`
			case "xsts.auth.xboxlive.com":
				body += `{"xui":[{"uhs":"user"}]}}`
			default:
				return nil, errors.New("unexpected request URL: " + req.URL.String())
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		})}
	}
	authHosts := []string{"device.auth.xboxlive.com", "xsts.auth.xboxlive.com"}

	for name, tc := range map[string]struct {
		configured                  bool
		wantConfigured, wantContext []string
	}{
		"configured client wins":      {configured: true, wantConfigured: authHosts},
		"context client over default": {wantContext: authHosts},
	} {
		t.Run(name, func(t *testing.T) {
			var configuredHosts, contextHosts []string
			sc := &SessionConfig{}
			if tc.configured {
				sc.HTTPClient = recordingClient(&configuredHosts)
			}
			session := (Config{Config: xal.Config{Device: xal.Device{Type: xal.DeviceTypeAndroid}}}).New(staticMSATokenSource{}, sc)
			session.title = &xast.Token{Token: "title-token", NotAfter: validUntil}
			session.user = &xasu.Token{Token: "user-token", NotAfter: validUntil}

			ctx := context.WithValue(context.Background(), xal.HTTPClient, recordingClient(&contextHosts))
			if _, err := session.XSTSToken(ctx, "https://example.com/"); err != nil {
				t.Errorf("XSTSToken: %v", err)
			}
			if !slices.Equal(configuredHosts, tc.wantConfigured) {
				t.Errorf("configured client hosts = %v, want %v", configuredHosts, tc.wantConfigured)
			}
			if !slices.Equal(contextHosts, tc.wantContext) {
				t.Errorf("context client hosts = %v, want %v", contextHosts, tc.wantContext)
			}
		})
	}
}

// Session.authorize must honor a context xal.HTTPClient when SessionConfig.HTTPClient is unset,
// and Session.Snapshot must preserve TitleToken and UserToken populated by authorize().
func TestSessionAuthorizeUsesContextHTTPClientAndSnapshotPreservesTokens(t *testing.T) {
	validUntil := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	var authorizeCalls, xstsCalls int
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.Host {
		case "device.auth.xboxlive.com":
			body = `{"NotAfter":"` + validUntil + `","Token":"dev-tok","DisplayClaims":{"xdi":{"did":"D1"}}}`
		case "title.mgt.xboxlive.com":
			body = `{"EndPoints":[{"Protocol":"https","Host":"*.xboxlive.com","HostType":"wildcard","RelyingParty":"http://xboxlive.com"}]}`
		case "sisu.xboxlive.com":
			authorizeCalls++
			body = `{"DeviceToken":"dev-tok","TitleToken":{"NotAfter":"` + validUntil + `","Token":"title-tok","DisplayClaims":{"xti":{"tid":"1"}}},"UserToken":{"NotAfter":"` + validUntil + `","Token":"user-tok","DisplayClaims":{"xui":[{"uhs":"u1"}]}},"AuthorizationToken":{"NotAfter":"` + validUntil + `","Token":"xsts-default","DisplayClaims":{"xui":[{"uhs":"u1","gtg":"P","xid":"1"}]}}}`
		case "xsts.auth.xboxlive.com":
			xstsCalls++
			body = `{"NotAfter":"` + validUntil + `","Token":"xsts-other","DisplayClaims":{"xui":[{"uhs":"u1"}]}}`
		default:
			return nil, errors.New("unexpected URL: " + req.URL.String())
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}

	ctx := context.WithValue(context.Background(), xal.HTTPClient, client)
	conf := Config{Config: xal.Config{Device: xal.Device{Type: xal.DeviceTypeAndroid}}}
	s1 := conf.New(staticMSATokenSource{}, &SessionConfig{})
	if _, err := s1.XSTSToken(ctx, defaultRelyingParty); err != nil {
		t.Fatalf("s1.XSTSToken(default): %v", err)
	}
	if authorizeCalls != 1 {
		t.Fatalf("authorizeCalls = %d, want 1", authorizeCalls)
	}

	snap := s1.Snapshot()
	if snap.TitleToken == nil || snap.UserToken == nil {
		t.Fatalf("Snapshot dropped TitleToken/UserToken from authorize response: %+v", snap)
	}

	// A restored session requesting another relying party must use XSTS directly without a second /authorize.
	s2 := conf.New(staticMSATokenSource{}, &SessionConfig{DeviceTokenSource: s1, Snapshot: snap})
	if _, err := s2.XSTSToken(ctx, "https://pocket.realms.minecraft.net/"); err != nil {
		t.Fatalf("s2.XSTSToken(other): %v", err)
	}
	if authorizeCalls != 1 || xstsCalls != 1 {
		t.Fatalf("authorizeCalls=%d xstsCalls=%d, want 1 and 1", authorizeCalls, xstsCalls)
	}
}

// A default XSTS refresh must replace a restored session's expired title and user tokens in the next Snapshot.
func TestSnapshotReplacesExpiredTokensAfterDefaultXSTSRefresh(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	validUntil := time.Now().Add(time.Hour)
	expired := time.Now().Add(-time.Hour)
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.Host {
		case "title.mgt.xboxlive.com":
			body = `{"EndPoints":[{"Protocol":"https","Host":"*.xboxlive.com","HostType":"wildcard","RelyingParty":"http://xboxlive.com"}]}`
		case "sisu.xboxlive.com":
			until := validUntil.UTC().Format(time.RFC3339Nano)
			body = `{"TitleToken":{"NotAfter":"` + until + `","Token":"title-new"},"UserToken":{"NotAfter":"` + until + `","Token":"user-new"},"AuthorizationToken":{"NotAfter":"` + until + `","Token":"xsts-new","DisplayClaims":{"xui":[{"uhs":"u1"}]}}}`
		default:
			return nil, errors.New("unexpected URL: " + req.URL.String())
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}

	for _, tt := range []struct {
		name                string
		titleUntil          time.Time
		wantTitle, wantUser string
	}{
		{name: "both expired", titleUntil: expired, wantTitle: "title-new", wantUser: "user-new"},
		{name: "valid title kept", titleUntil: validUntil, wantTitle: "title-old", wantUser: "user-new"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := (Config{}).New(staticMSATokenSource{}, &SessionConfig{
				DeviceTokenSource: staticDeviceTokenSource{token: &xasd.Token{Token: "dev", NotAfter: validUntil}, proofKey: key},
				HTTPClient:        client,
				Snapshot: &Snapshot{
					TitleToken: &xast.Token{Token: "title-old", NotAfter: tt.titleUntil},
					UserToken:  &xasu.Token{Token: "user-old", NotAfter: expired},
				},
			})
			if _, err := s.XSTSToken(t.Context(), defaultRelyingParty); err != nil {
				t.Fatalf("XSTSToken: %v", err)
			}
			snap := s.Snapshot()
			if snap.TitleToken.Token != tt.wantTitle || snap.UserToken.Token != tt.wantUser {
				t.Fatalf("Snapshot title=%q user=%q, want %q and %q", snap.TitleToken.Token, snap.UserToken.Token, tt.wantTitle, tt.wantUser)
			}
		})
	}
}
