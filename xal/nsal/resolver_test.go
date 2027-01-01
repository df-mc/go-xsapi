package nsal

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/df-mc/go-xsapi/v2/internal"
	"github.com/df-mc/go-xsapi/v2/xal"
	"github.com/df-mc/go-xsapi/v2/xal/xsts"
)

func TestResolverPrefersEarlierTitleData(t *testing.T) {
	index := 0
	resolver := ResolverConfig{
		TitleIDs: []string{},
		Titles: []*TitleData{
			{
				Endpoints: []Endpoint{{
					Protocol:             "https",
					Host:                 "*.playfabapi.com",
					HostType:             HostTypeWildcard,
					RelyingParty:         "current",
					SignaturePolicyIndex: &index,
				}},
				SignaturePolicies: []SignaturePolicy{{Version: 2}},
			},
			{
				Endpoints: []Endpoint{{
					Protocol:             "https",
					Host:                 "*.playfabapi.com",
					HostType:             HostTypeWildcard,
					RelyingParty:         "default",
					SignaturePolicyIndex: &index,
				}},
				SignaturePolicies: []SignaturePolicy{{Version: 1}},
			},
		},
	}.New(&transportTokenSource{})

	endpoint, policy, err := resolver.Resolve(context.Background(), mustParseURL(t, "https://20ca2.playfabapi.com/Client/LoginWithXbox"))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if endpoint.RelyingParty != "current" {
		t.Fatalf("RelyingParty = %q, want current", endpoint.RelyingParty)
	}
	if policy.Version != 2 {
		t.Fatalf("SignaturePolicy.Version = %d, want 2", policy.Version)
	}
}

func TestResolverFallsBackToLaterTitleData(t *testing.T) {
	resolver := ResolverConfig{
		TitleIDs: []string{},
		Titles: []*TitleData{
			{
				Endpoints: []Endpoint{{
					Protocol:     "https",
					Host:         "title.mgt.xboxlive.com",
					HostType:     HostTypeFQDN,
					RelyingParty: "current",
				}},
			},
			{
				Endpoints: []Endpoint{{
					Protocol:     "https",
					Host:         "*.xboxlive.com",
					HostType:     HostTypeWildcard,
					RelyingParty: "default",
				}},
			},
		},
	}.New(&transportTokenSource{})

	endpoint, _, err := resolver.Resolve(context.Background(), mustParseURL(t, "https://peoplehub.xboxlive.com/users/me/people"))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if endpoint.RelyingParty != "default" {
		t.Fatalf("RelyingParty = %q, want default", endpoint.RelyingParty)
	}
}

func TestResolverConfigNewDefaultsTitleIDs(t *testing.T) {
	resolver := NewResolver(&transportTokenSource{})
	if got, want := resolver.conf.TitleIDs, []string{"current", "default"}; !slices.Equal(got, want) {
		t.Fatalf("TitleIDs = %v, want %v", got, want)
	}
}

func TestResolverConfigNewPreservesEmptyTitleIDs(t *testing.T) {
	resolver := ResolverConfig{TitleIDs: []string{}}.New(&transportTokenSource{})
	if got := resolver.conf.TitleIDs; len(got) != 0 {
		t.Fatalf("TitleIDs = %v, want empty", got)
	}
}

func TestResolverTokenAndSignatureUsesResolvedRelyingParty(t *testing.T) {
	src := &transportTokenSource{token: authorizationToken("XBL3.0 x=uhs;token")}
	resolver := testResolver(src)

	token, _, err := resolver.TokenAndSignature(context.Background(), mustParseURL(t, "https://multiplayer.minecraft.net/authentication"))
	if err != nil {
		t.Fatalf("TokenAndSignature: %v", err)
	}
	if token != src.token {
		t.Fatalf("token = %v, want source token", token)
	}
	if got := src.relyingParty; got != "https://multiplayer.minecraft.net/" {
		t.Fatalf("relying party = %q, want https://multiplayer.minecraft.net/", got)
	}
}

func TestResolverDefaultTitleLoadBypassesNSALTransport(t *testing.T) {
	resetDefaultTitle(t)

	src := &transportTokenSource{token: authorizationToken("unexpected")}
	resolver := ResolverConfig{TitleIDs: []string{"default"}}.New(src)
	client := &http.Client{Transport: &Transport{
		Base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if got := req.URL.String(); got != "https://title.mgt.xboxlive.com/titles/default/endpoints?type=1" {
				t.Fatalf("request URL = %q, want default title endpoint", got)
			}
			if got := req.Header.Get("Authorization"); got != "" {
				t.Fatalf("Authorization = %q, want empty", got)
			}
			if got := req.Header.Get("Signature"); got != "" {
				t.Fatalf("Signature = %q, want empty", got)
			}
			return defaultTitleResponse(), nil
		}),
		Resolver: resolver,
	}}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), xal.HTTPClient, client), time.Second)
	defer cancel()

	endpoint, _, err := resolver.Resolve(ctx, mustParseURL(t, "https://sessiondirectory.xboxlive.com/handles"))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if endpoint.RelyingParty != internal.XBLRelyingParty {
		t.Fatalf("RelyingParty = %q, want %q", endpoint.RelyingParty, internal.XBLRelyingParty)
	}
	if src.called {
		t.Fatal("token source was called while loading default title data")
	}
}

func TestResolverFallsBackAfterTitleLoadError(t *testing.T) {
	resetDefaultTitle(t)

	currentErr := errors.New("current title unavailable")
	src := &transportTokenSource{err: currentErr}
	resolver := ResolverConfig{TitleIDs: []string{"current", "default"}}.New(src)
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return defaultTitleResponse(), nil
	})}
	ctx := context.WithValue(context.Background(), xal.HTTPClient, client)

	endpoint, _, err := resolver.Resolve(ctx, mustParseURL(t, "https://sessiondirectory.xboxlive.com/handles"))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if endpoint.RelyingParty != internal.XBLRelyingParty {
		t.Fatalf("RelyingParty = %q, want %q", endpoint.RelyingParty, internal.XBLRelyingParty)
	}
	if !src.called {
		t.Fatal("token source was not called for current title data")
	}
}

func TestResolverCachesTitleLoadFailureBeforeFallback(t *testing.T) {
	resetDefaultTitle(t)

	currentErr := errors.New("current title unavailable")
	src := &transportTokenSource{err: currentErr}
	resolver := ResolverConfig{TitleIDs: []string{"current", "default"}}.New(src)
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return defaultTitleResponse(), nil
	})}
	ctx := context.WithValue(context.Background(), xal.HTTPClient, client)
	u := mustParseURL(t, "https://sessiondirectory.xboxlive.com/handles")

	if _, _, err := resolver.Resolve(ctx, u); err != nil {
		t.Fatalf("first Resolve: %v", err)
	}
	if _, _, err := resolver.Resolve(ctx, u); err != nil {
		t.Fatalf("second Resolve: %v", err)
	}
	if got := src.calls; got != 1 {
		t.Fatalf("current title load attempts = %d, want 1", got)
	}
}

func TestResolverRejectsDefaultTitleServiceEndpointAfterCurrentLoadError(t *testing.T) {
	resetDefaultTitle(t)

	currentErr := errors.New("current title unavailable")
	src := &transportTokenSource{err: currentErr}
	resolver := ResolverConfig{TitleIDs: []string{"current", "default"}}.New(src)
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return titleDataResponse("*.playfabapi.com", "default"), nil
	})}
	ctx := context.WithValue(context.Background(), xal.HTTPClient, client)

	_, _, err := resolver.Resolve(ctx, mustParseURL(t, "https://20ca2.playfabapi.com/Client/LoginWithXbox"))
	if !errors.Is(err, currentErr) {
		t.Fatalf("Resolve error = %v, want %v", err, currentErr)
	}
}

func TestResolverRetriesExpiredTitleLoadFailure(t *testing.T) {
	resetDefaultTitle(t)

	src := &transportTokenSource{
		token:    authorizationToken("XBL3.0 x=uhs;token"),
		proofKey: mustGenerateKey(t),
		err:      errors.New("current title unavailable"),
	}
	resolver := ResolverConfig{TitleIDs: []string{"current"}}.New(src)
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return titleDataResponse("*.playfabapi.com", "current"), nil
	})}
	ctx := context.WithValue(context.Background(), xal.HTTPClient, client)
	u := mustParseURL(t, "https://20ca2.playfabapi.com/Client/LoginWithXbox")

	if _, _, err := resolver.Resolve(ctx, u); err == nil {
		t.Fatal("first Resolve returned nil error for failed current title load")
	}
	resolver.mu.Lock()
	failure := resolver.failed["current"]
	failure.retryTime = time.Now().Add(-time.Second)
	resolver.failed["current"] = failure
	resolver.mu.Unlock()
	src.err = nil
	if _, _, err := resolver.Resolve(ctx, u); err != nil {
		t.Fatalf("second Resolve: %v", err)
	}
	if got := src.calls; got != 2 {
		t.Fatalf("current title load attempts = %d, want 2", got)
	}
}

func TestResolverFallsBackAfterCurrentTitleRequestError(t *testing.T) {
	resetDefaultTitle(t)

	src := &transportTokenSource{
		token:    authorizationToken("XBL3.0 x=uhs;token"),
		proofKey: mustGenerateKey(t),
	}
	resolver := ResolverConfig{TitleIDs: []string{"current", "default"}}.New(src)
	var currentRequested bool
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://title.mgt.xboxlive.com/titles/current/endpoints":
			currentRequested = true
			if got := req.Header.Get("Authorization"); got == "" {
				t.Fatal("current title request missing Authorization header")
			}
			if got := req.Header.Get("Signature"); got == "" {
				t.Fatal("current title request missing Signature header")
			}
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Status:     "503 Service Unavailable",
				Body:       http.NoBody,
			}, nil
		case "https://title.mgt.xboxlive.com/titles/default/endpoints?type=1":
			return defaultTitleResponse(), nil
		default:
			t.Fatalf("unexpected request URL: %s", req.URL)
			return nil, nil
		}
	})}
	ctx := context.WithValue(context.Background(), xal.HTTPClient, client)

	endpoint, _, err := resolver.Resolve(ctx, mustParseURL(t, "https://sessiondirectory.xboxlive.com/handles"))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if endpoint.RelyingParty != internal.XBLRelyingParty {
		t.Fatalf("RelyingParty = %q, want %q", endpoint.RelyingParty, internal.XBLRelyingParty)
	}
	if !currentRequested {
		t.Fatal("current title endpoint was not requested")
	}
}

func TestResolverLoadsHigherPrecedenceTitleBeforeCachedDefault(t *testing.T) {
	src := &transportTokenSource{
		token:    authorizationToken("XBL3.0 x=uhs;token"),
		proofKey: mustGenerateKey(t),
	}
	resolver := ResolverConfig{TitleIDs: []string{"current", "default"}}.New(src)
	resolver.cached["default"] = titleData("*.playfabapi.com", "default")
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if got := req.URL.String(); got != "https://title.mgt.xboxlive.com/titles/current/endpoints" {
			t.Fatalf("request URL = %q, want current title endpoint", got)
		}
		return titleDataResponse("*.playfabapi.com", "current"), nil
	})}
	ctx := context.WithValue(context.Background(), xal.HTTPClient, client)

	endpoint, _, err := resolver.Resolve(ctx, mustParseURL(t, "https://20ca2.playfabapi.com/Client/LoginWithXbox"))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if endpoint.RelyingParty != "current" {
		t.Fatalf("RelyingParty = %q, want current", endpoint.RelyingParty)
	}
}

func TestResolverWaiterRetriesAfterSharedTitleLoadCancellation(t *testing.T) {
	src := &transportTokenSource{
		token:    authorizationToken("XBL3.0 x=uhs;token"),
		proofKey: mustGenerateKey(t),
	}
	resolver := ResolverConfig{TitleIDs: []string{"current"}}.New(src)
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if got := req.URL.String(); got != "https://title.mgt.xboxlive.com/titles/current/endpoints" {
			t.Fatalf("request URL = %q, want current title endpoint", got)
		}
		return titleDataResponse("*.playfabapi.com", "current"), nil
	})}
	ctx := context.WithValue(context.Background(), xal.HTTPClient, client)

	req := &titleRequest{done: make(chan struct{})}
	resolver.mu.Lock()
	resolver.loading["current"] = req
	resolver.mu.Unlock()

	type result struct {
		endpoint Endpoint
		err      error
	}
	resultCh := make(chan result, 1)
	go func() {
		endpoint, _, err := resolver.Resolve(ctx, mustParseURL(t, "https://20ca2.playfabapi.com/Client/LoginWithXbox"))
		resultCh <- result{endpoint: endpoint, err: err}
	}()
	select {
	case result := <-resultCh:
		t.Fatalf("Resolve returned before shared title load completed: %v", result.err)
	case <-time.After(20 * time.Millisecond):
	}

	resolver.mu.Lock()
	req.err = context.Canceled
	delete(resolver.loading, "current")
	close(req.done)
	resolver.mu.Unlock()

	select {
	case result := <-resultCh:
		if result.err != nil {
			t.Fatalf("Resolve: %v", result.err)
		}
		if result.endpoint.RelyingParty != "current" {
			t.Fatalf("RelyingParty = %q, want current", result.endpoint.RelyingParty)
		}
	case <-time.After(time.Second):
		t.Fatal("Resolve did not retry after shared title load cancellation")
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse URL: %v", err)
	}
	return u
}

func resetDefaultTitle(t *testing.T) {
	t.Helper()
	defaultTitleMu.Lock()
	previous := defaultTitle
	defaultTitle = nil
	defaultTitleMu.Unlock()
	t.Cleanup(func() {
		defaultTitleMu.Lock()
		defaultTitle = previous
		defaultTitleMu.Unlock()
	})
}

func defaultTitleResponse() *http.Response {
	return titleDataResponse("*.xboxlive.com", internal.XBLRelyingParty)
}

func titleDataResponse(host, relyingParty string) *http.Response {
	body := fmt.Sprintf(`{
		"EndPoints": [{
			"Protocol": "https",
			"Host": %q,
			"HostType": "wildcard",
			"RelyingParty": %q,
			"TokenType": "JWT"
		}]
	}`, host, relyingParty)
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func titleData(host, relyingParty string) *TitleData {
	return &TitleData{Endpoints: []Endpoint{{
		Protocol:     "https",
		Host:         host,
		HostType:     HostTypeWildcard,
		RelyingParty: relyingParty,
		TokenType:    "JWT",
	}}}
}

// A 401 token_expired on lazy title resolution must invalidate the XSTS token and retry once instead of caching a 15s failure.
func TestResolverLoadTitleInvalidatesAndRetriesExpiredXSTS(t *testing.T) {
	stale := authorizationToken("stale")
	fresh := authorizationToken("fresh")
	src := &retryingTitleTokenSource{
		tokens:   []*xsts.Token{stale, fresh},
		proofKey: mustGenerateKey(t),
	}
	var calls int
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Www-Authenticate": {`Token error="token_expired"`}},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}
		return titleDataResponse("*.playfabapi.com", "https://playfabapi.com"), nil
	})}
	ctx := context.WithValue(context.Background(), xal.HTTPClient, client)
	resolver := ResolverConfig{TitleIDs: []string{"current"}}.New(src)
	ep, _, err := resolver.Resolve(ctx, mustParseURL(t, "https://20ca2.playfabapi.com/Client/LoginWithXbox"))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if ep.RelyingParty != "https://playfabapi.com" || calls != 2 || src.invalidated != stale {
		t.Fatalf("rp=%q calls=%d invalidated=%v", ep.RelyingParty, calls, src.invalidated)
	}
}

type retryingTitleTokenSource struct {
	tokens      []*xsts.Token
	index       int
	proofKey    *ecdsa.PrivateKey
	invalidated *xsts.Token
}

func (s *retryingTitleTokenSource) XSTSToken(context.Context, string) (*xsts.Token, error) {
	tok := s.tokens[min(s.index, len(s.tokens)-1)]
	s.index++
	return tok, nil
}

func (s *retryingTitleTokenSource) ProofKey() *ecdsa.PrivateKey { return s.proofKey }

func (s *retryingTitleTokenSource) InvalidateXSTSToken(_ string, rejected *xsts.Token) {
	s.invalidated = rejected
}
