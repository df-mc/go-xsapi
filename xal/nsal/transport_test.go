package nsal

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/df-mc/go-xsapi/v2/xal/internal/timestamp"
	"github.com/df-mc/go-xsapi/v2/xal/xasu"
	"github.com/df-mc/go-xsapi/v2/xal/xsts"
)

func TestTransportRoundTripSignsRequest(t *testing.T) {
	key := mustGenerateKey(t)
	src := &transportTokenSource{
		token:    authorizationToken("token"),
		proofKey: key,
	}
	body := &trackingBody{ReadCloser: io.NopCloser(strings.NewReader("payload"))}
	var baseCalled bool

	transport := &Transport{
		Base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			baseCalled = true
			if src.relyingParty != "https://multiplayer.minecraft.net/" {
				t.Fatalf("relying party = %q, want https://multiplayer.minecraft.net/", src.relyingParty)
			}
			if got := req.Header.Get("Authorization"); got != "XBL3.0 x=uhs;token" {
				t.Fatalf("Authorization = %q, want token header", got)
			}
			if got := req.Header.Get("Signature"); got == "" {
				t.Fatal("Signature header was not set")
			}
			data, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatalf("read cloned body: %v", err)
			}
			if string(data) != "payload" {
				t.Fatalf("body = %q, want payload", data)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}),
		Resolver: testResolver(src),
	}

	req, err := http.NewRequest(http.MethodPost, "https://multiplayer.minecraft.net/authentication", body)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer resp.Body.Close()
	if !baseCalled {
		t.Fatal("base transport was not called")
	}
	if !body.closed {
		t.Fatal("original request body was not closed")
	}
	if got := req.Header.Get("Authorization"); got != "" {
		t.Fatalf("original Authorization header was mutated to %q", got)
	}
	if got := req.Header.Get("Signature"); got != "" {
		t.Fatalf("original Signature header was mutated to %q", got)
	}
}

func TestTransportRoundTripWithNilResolverReturnsError(t *testing.T) {
	transport := &Transport{}
	req, err := http.NewRequest(http.MethodGet, "https://multiplayer.minecraft.net/authentication", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}

	_, err = transport.RoundTrip(req)
	if err == nil || !strings.Contains(err.Error(), "xal/nsal: Transport.RoundTrip: nil Resolver") {
		t.Fatalf("RoundTrip error = %v, want nil Resolver error", err)
	}
}

func TestTransportRoundTripInvalidatesExpiredXSTSToken(t *testing.T) {
	key := mustGenerateKey(t)
	stale := authorizationToken("stale")
	src := &invalidatingTransportTokenSource{
		transportTokenSource: transportTokenSource{token: stale, proofKey: key},
	}
	responseBody := &trackingBody{ReadCloser: http.NoBody}
	var requests int
	transport := &Transport{
		Base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requests++
			if requests > 1 {
				t.Fatalf("unexpected request %d", requests)
			}
			body, err := io.ReadAll(req.Body)
			if err != nil || string(body) != "payload" {
				t.Fatalf("request %d body = %q, err = %v", requests, body, err)
			}
			if got := req.Header.Get("Authorization"); got != "XBL3.0 x=uhs;stale" {
				t.Fatalf("Authorization = %q, want stale token", got)
			}
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Www-Authenticate": {"Token error='token_expired'"}},
				Body:       responseBody,
			}, nil
		}),
		Resolver: testResolver(src),
	}

	req, err := http.NewRequest(http.MethodPut, "https://multiplayer.minecraft.net/authentication", strings.NewReader("payload"))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.GetBody = nil
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusUnauthorized)
	}
	if src.invalidated != stale {
		t.Fatal("invalidated token was not the rejected token")
	}
	if src.invalidationRelyingParty != "https://multiplayer.minecraft.net/" {
		t.Fatalf("invalidation relying party = %q, want https://multiplayer.minecraft.net/", src.invalidationRelyingParty)
	}
	if src.calls != 1 {
		t.Fatalf("XSTSToken calls = %d, want 1", src.calls)
	}
	if src.invalidationCalls != 1 {
		t.Fatalf("InvalidateXSTSToken calls = %d, want 1", src.invalidationCalls)
	}
	if responseBody.closed {
		t.Fatal("response body was closed before being returned")
	}
}

func TestTransportRoundTripDoesNotRetryWithoutTokenInvalidator(t *testing.T) {
	src := &nonInvalidatingTransportTokenSource{
		token:    authorizationToken("stale"),
		proofKey: mustGenerateKey(t),
	}
	var requests int
	transport := &Transport{
		Base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			requests++
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Www-Authenticate": {"Token error='token_expired'"}},
				Body:       http.NoBody,
			}, nil
		}),
		Resolver: testResolver(src),
	}

	req, err := http.NewRequest(http.MethodGet, "https://multiplayer.minecraft.net/authentication", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer resp.Body.Close()
	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
}

func TestTokenExpired(t *testing.T) {
	for name, tc := range map[string]struct {
		headers []string
		want    bool
	}{
		"first parameter": {[]string{"Token error='token_expired'"}, true},
		"double quoted":   {[]string{`Token error="token_expired"`}, true},
		"spaced equals":   {[]string{`Token error = "token_expired"`}, true},
		"no comma space":  {[]string{"Token realm='xboxlive.com',error='token_expired'"}, true},
		"later header":    {[]string{"Token error='token_required'", "Token error='token_expired'"}, true},
		"other error":     {[]string{"Token error='token_required'"}, false},
		"provider error":  {[]string{"Token provider_error='token_expired'"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			resp := &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{"Www-Authenticate": tc.headers}}
			if got := tokenExpired(resp); got != tc.want {
				t.Fatalf("tokenExpired = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestTransportRoundTripUsesExistingAuthorization(t *testing.T) {
	src := &transportTokenSource{token: authorizationToken("unexpected")}
	transport := &Transport{
		Base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if got := req.Header.Get("Authorization"); got != "Bearer existing" {
				t.Fatalf("Authorization = %q, want existing header", got)
			}
			if got := req.Header.Get("Signature"); got != "" {
				t.Fatalf("Signature = %q, want empty", got)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}),
		Resolver: testResolver(src),
	}

	req, err := http.NewRequest(http.MethodGet, "https://multiplayer.minecraft.net/authentication", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer existing")
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer resp.Body.Close()
	if src.called {
		t.Fatal("token source was called despite existing Authorization header")
	}
}

func TestTransportRoundTripWithoutSignature(t *testing.T) {
	key := mustGenerateKey(t)
	src := &transportTokenSource{
		token:    authorizationToken("token"),
		proofKey: key,
	}
	transport := &Transport{
		Base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if got := req.Header.Get("Authorization"); got != "XBL3.0 x=uhs;token" {
				t.Fatalf("Authorization = %q, want token header", got)
			}
			if got := req.Header.Get("Signature"); got != "" {
				t.Fatalf("Signature = %q, want empty", got)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}),
		Resolver: testResolver(src),
	}

	req, err := http.NewRequest(http.MethodGet, "https://multiplayer.minecraft.net/authentication", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := transport.RoundTrip(WithoutAuthHeaders(req, "Signature"))
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer resp.Body.Close()
}

func TestTransportRoundTripWithoutAuthHeaders(t *testing.T) {
	src := &transportTokenSource{token: authorizationToken("unexpected")}
	transport := &Transport{
		Base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if got := req.Header.Get("Authorization"); got != "" {
				t.Fatalf("Authorization = %q, want empty", got)
			}
			if got := req.Header.Get("Signature"); got != "" {
				t.Fatalf("Signature = %q, want empty", got)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}),
		Resolver: testResolver(src),
	}

	req, err := http.NewRequest(http.MethodGet, "https://multiplayer.minecraft.net/authentication", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := transport.RoundTrip(WithoutAuthHeaders(req))
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer resp.Body.Close()
	if src.called {
		t.Fatal("token source was called despite WithoutAuthHeaders")
	}
}

func TestTransportTokenAndSignatureRejectsUnknownEndpoint(t *testing.T) {
	transport := &Transport{
		Resolver: testResolver(&transportTokenSource{token: authorizationToken("token")}),
	}
	u := mustParseURL(t, "https://example.com")
	if _, _, err := transport.TokenAndSignature(context.Background(), u); err == nil {
		t.Fatal("TokenAndSignature returned nil error for unknown endpoint")
	}
}

func authorizationToken(s string) *xsts.Token {
	return &xsts.Token{
		DisplayClaims: xsts.DisplayClaims{
			UserInfo: []xsts.UserInfo{
				{
					UserInfo: xasu.UserInfo{
						UserHash: "uhs",
					},
				},
			},
		},
		Token: s,
	}
}

type transportTokenSource struct {
	called       bool
	calls        int
	relyingParty string
	token        *xsts.Token
	proofKey     *ecdsa.PrivateKey
	err          error
}

type nonInvalidatingTransportTokenSource struct {
	token    *xsts.Token
	proofKey *ecdsa.PrivateKey
}

// XSTSToken returns the static token without supporting invalidation.
func (src *nonInvalidatingTransportTokenSource) XSTSToken(context.Context, string) (*xsts.Token, error) {
	return src.token, nil
}

// ProofKey returns the static source proof key.
func (src *nonInvalidatingTransportTokenSource) ProofKey() *ecdsa.PrivateKey {
	return src.proofKey
}

type invalidatingTransportTokenSource struct {
	transportTokenSource
	invalidated              *xsts.Token
	invalidationRelyingParty string
	invalidationCalls        int
}

func (src *invalidatingTransportTokenSource) InvalidateXSTSToken(relyingParty string, rejected *xsts.Token) {
	src.invalidated = rejected
	src.invalidationRelyingParty = relyingParty
	src.invalidationCalls++
}

func (src *transportTokenSource) XSTSToken(_ context.Context, relyingParty string) (*xsts.Token, error) {
	src.called = true
	src.calls++
	src.relyingParty = relyingParty
	if src.err != nil {
		return nil, src.err
	}
	return src.token, nil
}

func (src *transportTokenSource) ProofKey() *ecdsa.PrivateKey {
	return src.proofKey
}

func testResolver(src TokenSource) *Resolver {
	return ResolverConfig{TitleIDs: []string{}, Titles: []*TitleData{{
		Endpoints: []Endpoint{{
			Protocol:     "https",
			Host:         "multiplayer.minecraft.net",
			HostType:     HostTypeFQDN,
			RelyingParty: "https://multiplayer.minecraft.net/",
		}},
	}}}.New(src)
}

func mustGenerateKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return key
}

type trackingBody struct {
	io.ReadCloser
	closed     bool
	closeCount int
}

func (b *trackingBody) Close() error {
	b.closed = true
	b.closeCount++
	return b.ReadCloser.Close()
}

// Transport must not close req.Body twice when Signature is excluded and req.Body passes through to Base.
func TestTransportRoundTripWithoutSignatureClosesBodyOnce(t *testing.T) {
	key := mustGenerateKey(t)
	src := &transportTokenSource{token: authorizationToken("token"), proofKey: key}
	body := &trackingBody{ReadCloser: io.NopCloser(strings.NewReader("payload"))}
	transport := &Transport{
		Base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			_ = req.Body.Close()
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}),
		Resolver: testResolver(src),
	}
	req, err := http.NewRequest(http.MethodPost, "https://multiplayer.minecraft.net/authentication", body)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := transport.RoundTrip(WithoutAuthHeaders(req, "Signature"))
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	_ = resp.Body.Close()
	if body.closeCount != 1 {
		t.Fatalf("body close count = %d, want 1", body.closeCount)
	}
}

// sliceBody is an io.ReadCloser whose dynamic type is not comparable.
type sliceBody []io.ReadCloser

func (b sliceBody) Read(p []byte) (int, error) { return b[0].Read(p) }
func (b sliceBody) Close() error               { return b[0].Close() }

// Transport must not compare body interfaces, which panics for uncomparable dynamic types.
func TestTransportRoundTripUncomparableBody(t *testing.T) {
	for name, exclude := range map[string]bool{"signed": false, "signature excluded": true} {
		t.Run(name, func(t *testing.T) {
			src := &transportTokenSource{token: authorizationToken("token"), proofKey: mustGenerateKey(t)}
			tracked := &trackingBody{ReadCloser: io.NopCloser(strings.NewReader("payload"))}
			transport := &Transport{
				Base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					data, err := io.ReadAll(req.Body)
					if err != nil || string(data) != "payload" {
						t.Errorf("body = %q, err = %v, want payload", data, err)
					}
					_ = req.Body.Close()
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				}),
				Resolver: testResolver(src),
			}
			req, err := http.NewRequest(http.MethodPost, "https://multiplayer.minecraft.net/authentication", sliceBody{tracked})
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			if exclude {
				req = WithoutAuthHeaders(req, "Signature")
			}
			resp, err := transport.RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip: %v", err)
			}
			_ = resp.Body.Close()
			if tracked.closeCount != 1 {
				t.Fatalf("body close count = %d, want 1", tracked.closeCount)
			}
		})
	}
}

// A stale Date from a title service must not shift the clock used to expire Xbox tokens.
func TestTransportRoundTripIgnoresServiceDate(t *testing.T) {
	syncClock := func() {
		timestamp.Update(http.Header{"Date": {time.Now().UTC().Format(http.TimeFormat)}})
	}
	syncClock()
	t.Cleanup(syncClock)

	expired := authorizationToken("expired")
	expired.NotAfter = time.Now().Add(-time.Hour)
	transport := &Transport{
		Base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Date": {time.Now().UTC().Add(-3 * time.Hour).Format(http.TimeFormat)}},
				Body:       http.NoBody,
			}, nil
		}),
		Resolver: testResolver(&transportTokenSource{token: authorizationToken("token"), proofKey: mustGenerateKey(t)}),
	}
	req, err := http.NewRequest(http.MethodGet, "https://multiplayer.minecraft.net/authentication", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	_ = resp.Body.Close()
	if expired.Valid() {
		t.Fatal("expired token became valid after a stale title service Date")
	}
}
