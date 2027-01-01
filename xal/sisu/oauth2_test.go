package sisu

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/df-mc/go-xsapi/v2/xal"
	"github.com/df-mc/go-xsapi/v2/xal/xasd"
	"golang.org/x/oauth2"
)

func TestOAuth2ClientUsesXALClient(t *testing.T) {
	base := &http.Client{}
	ctx := context.WithValue(context.Background(), xal.HTTPClient, base)
	got := oauth2Client(ctx)
	if got == base {
		t.Fatal("client was not cloned")
	}
	if got.Timeout != oauth2RequestTimeout {
		t.Fatalf("client timeout = %v, want %v", got.Timeout, oauth2RequestTimeout)
	}
}

func TestOAuth2ClientPreservesConfiguredTimeout(t *testing.T) {
	base := &http.Client{Timeout: time.Minute}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, base)
	if got := oauth2Client(ctx); got != base {
		t.Fatalf("client = %p, want original client %p", got, base)
	}
}

func TestDeviceAccessTokenPollsOncePerInterval(t *testing.T) {
	var calls int
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return response(http.StatusBadRequest, `{"error":"authorization_pending"}`), nil
	})}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), oauth2.HTTPClient, client), 1500*time.Millisecond)
	defer cancel()

	_, err := (Config{ClientID: "client"}).DeviceAccessToken(ctx, &oauth2.DeviceAuthResponse{
		DeviceCode: "device-code",
		Interval:   1,
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DeviceAccessToken() error = %v, want context deadline exceeded", err)
	}
	if calls != 1 {
		t.Fatalf("token requests = %d, want one request per polling interval", calls)
	}
}

func TestTokenSourceRefreshErrorIncludesOAuthBody(t *testing.T) {
	base := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return response(http.StatusBadRequest, `{"error":"invalid_grant","error_description":"refresh expired"}`), nil
	})}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, base)
	src := (Config{ClientID: "client"}).TokenSource(ctx, &oauth2.Token{
		AccessToken:  "expired",
		RefreshToken: "refresh",
		TokenType:    "bearer",
		Expiry:       time.Now().Add(-time.Hour),
	})

	_, err := src.Token()
	if err == nil {
		t.Fatal("Token succeeded, want error")
	}
	var retrieveError *oauth2.RetrieveError
	if !errors.As(err, &retrieveError) {
		t.Fatalf("error = %q, want oauth2.RetrieveError", err)
	}
}

func TestExchangeUsesXALContextClient(t *testing.T) {
	defaultTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("default transport used")
	})
	defer func() {
		http.DefaultTransport = defaultTransport
	}()

	var calls int
	base := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return response(http.StatusOK, `{"access_token":"access","token_type":"bearer","refresh_token":"refresh","expires_in":3600}`), nil
	})}
	ctx := context.WithValue(context.Background(), xal.HTTPClient, base)

	token, err := (Config{ClientID: "client"}).Exchange(ctx, "code")
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
	if token.AccessToken != "access" {
		t.Fatalf("access token = %q, want access", token.AccessToken)
	}
}

func response(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestTokenSourceRefreshErrorIncludesStatusError(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Status:     "401 Unauthorized",
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	})}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, client)
	src := (Config{ClientID: "client"}).TokenSource(ctx, &oauth2.Token{
		AccessToken:  "expired",
		RefreshToken: "refresh",
		TokenType:    "bearer",
		Expiry:       time.Now().Add(-time.Minute),
	})

	_, err := src.Token()
	if err == nil {
		t.Fatal("Token() error = nil")
	}
	var statusErr *xal.StatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("Token() error = %T %[1]v, want xal.StatusError", err)
	}
	if statusErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("StatusCode = %v, want %v", statusErr.StatusCode, http.StatusUnauthorized)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// A refresh reply omitting refresh_token must retain the existing refresh token for later refreshes.
func TestTokenSourcePreservesOmittedRefreshToken(t *testing.T) {
	var seenRefresh []string
	base := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		vals, _ := url.ParseQuery(string(body))
		seenRefresh = append(seenRefresh, vals.Get("refresh_token"))
		return response(http.StatusOK, `{"access_token":"new-access","token_type":"bearer","expires_in":3600}`), nil
	})}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, base)
	tf := &tokenRefresher{ctx: ctx, conf: &Config{ClientID: "client"}, refreshToken: "orig-refresh"}

	tok, err := tf.Token()
	if err != nil {
		t.Fatalf("first Token(): %v", err)
	}
	if tok.RefreshToken != "orig-refresh" || tf.refreshToken != "orig-refresh" {
		t.Fatalf("refresh token lost: tok=%q tf=%q", tok.RefreshToken, tf.refreshToken)
	}
	if _, err := tf.Token(); err != nil {
		t.Fatalf("second Token(): %v", err)
	}
	if len(seenRefresh) != 2 || seenRefresh[0] != "orig-refresh" || seenRefresh[1] != "orig-refresh" {
		t.Fatalf("refresh tokens sent = %v", seenRefresh)
	}
}

// Exchange must send conf.RedirectURI by default and let caller options override it without mutating the caller slice.
func TestExchangeSendsRedirectURIAndRespectsOverride(t *testing.T) {
	var gotRedirect []string
	base := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		vals, _ := url.ParseQuery(string(body))
		gotRedirect = append(gotRedirect, vals.Get("redirect_uri"))
		return response(http.StatusOK, `{"access_token":"access","token_type":"bearer","refresh_token":"refresh","expires_in":3600}`), nil
	})}
	ctx := context.WithValue(context.Background(), xal.HTTPClient, base)
	cfg := Config{ClientID: "client", RedirectURI: "ms-xal-client://auth"}

	if _, err := cfg.Exchange(ctx, "code1"); err != nil {
		t.Fatalf("Exchange default redirect: %v", err)
	}
	opts := make([]oauth2.AuthCodeOption, 1, 4)
	opts[0] = oauth2.SetAuthURLParam("redirect_uri", "https://login.live.com/oauth20_desktop.srf")
	if _, err := cfg.Exchange(ctx, "code2", opts...); err != nil {
		t.Fatalf("Exchange override redirect: %v", err)
	}
	if len(gotRedirect) != 2 || gotRedirect[0] != "ms-xal-client://auth" || gotRedirect[1] != "https://login.live.com/oauth20_desktop.srf" {
		t.Fatalf("redirect_uri sent = %v", gotRedirect)
	}
}

// AuthCodeURL must not duplicate client_id/response_type in Query and must choose display from device type.
func TestAuthCodeURLQueryParamsAndDisplay(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	dev := staticDeviceTokenSource{
		token:    &xasd.Token{Token: "dev-tok", NotAfter: time.Now().Add(time.Hour)},
		proofKey: key,
	}
	for name, tc := range map[string]struct {
		deviceType  string
		wantDisplay string
	}{
		"android": {xal.DeviceTypeAndroid, "android_phone"},
		"ios":     {xal.DeviceTypeIOS, "ios_phone"},
		"win32":   {xal.DeviceTypeWin32, "touch"},
	} {
		t.Run(name, func(t *testing.T) {
			var captured authCodeRequest
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if err := json.NewDecoder(req.Body).Decode(&captured); err != nil {
					return nil, err
				}
				return response(http.StatusOK, `{"MsaOauthRedirect":"https://login.live.com/ok"}`), nil
			})}
			ctx := context.WithValue(context.Background(), xal.HTTPClient, client)
			cfg := Config{
				Config:      xal.Config{Device: xal.Device{Type: tc.deviceType}, TitleID: 123, Sandbox: "RETAIL"},
				ClientID:    "cid",
				RedirectURI: "ms-xal-cid://auth",
			}
			if _, err := cfg.AuthCodeURL(ctx, dev, "st1"); err != nil {
				t.Fatalf("AuthCodeURL: %v", err)
			}
			if _, dup := captured.Query["client_id"]; dup {
				t.Fatal("Query unexpectedly duplicated client_id")
			}
			if _, dup := captured.Query["response_type"]; dup {
				t.Fatal("Query unexpectedly duplicated response_type")
			}
			if got := captured.Query["display"]; got != tc.wantDisplay {
				t.Fatalf("display = %q, want %q", got, tc.wantDisplay)
			}
		})
	}
}
