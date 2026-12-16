package sisu

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/df-mc/go-xsapi/v2/xal"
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
	var statusErr *xal.StatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("error does not wrap xal.StatusError: %v", err)
	}
	if string(statusErr.Body) != string(retrieveError.Body) {
		t.Fatalf("StatusError.Body = %q, want %q", statusErr.Body, retrieveError.Body)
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

// The error keeps Xbox's reason code and body, leaves the body out of its message, and callers can still read the whole body after it.
func TestUnexpectedStatusKeepsReason(t *testing.T) {
	const body = `{"DeviceToken":"secret-device-token","XErr":2148916238}`
	resp := &http.Response{
		Status:     "400 Bad Request",
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"X-Err": []string{"2148916238"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    &http.Request{Method: http.MethodPost, URL: &url.URL{Scheme: "https", Host: "device.auth.xboxlive.com", Path: "/device/authenticate"}},
	}

	err := xal.UnexpectedStatus(resp)
	if err.XErr != 0x8015DC0E || string(err.Body) != body {
		t.Fatalf("XErr = %#x, Body = %q", err.XErr, err.Body)
	}
	want := "POST https://device.auth.xboxlive.com/device/authenticate: 400 Bad Request (X-Err 0x8015DC0E)"
	if got := err.Error(); got != want {
		t.Fatalf("Error() = %s\nwant      %s", got, want)
	}
	rest, readErr := io.ReadAll(resp.Body)
	if readErr != nil || string(rest) != body {
		t.Fatalf("body after UnexpectedStatus = %q, %v", rest, readErr)
	}
}

// Responses without X-Err or a body keep the old message.
func TestUnexpectedStatusWithoutReason(t *testing.T) {
	resp := &http.Response{
		Status:     "503 Service Unavailable",
		StatusCode: http.StatusServiceUnavailable,
		Header:     http.Header{},
		Body:       http.NoBody,
		Request:    &http.Request{Method: http.MethodGet, URL: &url.URL{Scheme: "https", Host: "example.com"}},
	}
	if got, want := xal.UnexpectedStatus(resp).Error(), "GET https://example.com: 503 Service Unavailable"; got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
}

// XSTS can name the reason only in the body's XErr field, even past the 1 KiB Body preview.
func TestUnexpectedStatusReadsReasonFromBody(t *testing.T) {
	for name, body := range map[string]string{
		"short":       `{"Identity":"0","XErr":2148916229,"Message":""}`,
		"longMessage": `{"Identity":"0","XErr":2148916229,"Message":"` + strings.Repeat("x", 2048) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			resp := &http.Response{
				Status:     "401 Unauthorized",
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    &http.Request{Method: http.MethodPost, URL: &url.URL{Scheme: "https", Host: "xsts.auth.xboxlive.com", Path: "/xsts/authorize"}},
			}
			err := xal.UnexpectedStatus(resp)
			if err.XErr != 0x8015DC05 || len(err.Body) != min(len(body), 1<<10) {
				t.Fatalf("XErr = %#x, len(Body) = %d", err.XErr, len(err.Body))
			}
			if rest, readErr := io.ReadAll(resp.Body); readErr != nil || string(rest) != body {
				t.Fatalf("body after UnexpectedStatus has %d bytes, %v", len(rest), readErr)
			}
		})
	}
}

// With X-Err in the header, a stalled body is read no further than the Body preview.
func TestUnexpectedStatusWithHeaderReadsOnlyPreview(t *testing.T) {
	preview := strings.Repeat("x", 1<<10)
	resp := &http.Response{
		Status:     "401 Unauthorized",
		StatusCode: http.StatusUnauthorized,
		Header:     http.Header{"X-Err": []string{"2148916229"}},
		Body:       io.NopCloser(io.MultiReader(strings.NewReader(preview), stallReader{t})),
		Request:    &http.Request{Method: http.MethodPost, URL: &url.URL{Scheme: "https", Host: "xsts.auth.xboxlive.com", Path: "/xsts/authorize"}},
	}
	if err := xal.UnexpectedStatus(resp); err.XErr != 0x8015DC05 || string(err.Body) != preview {
		t.Fatalf("XErr = %#x, len(Body) = %d", err.XErr, len(err.Body))
	}
}

// stallReader stands in for a body that never sends more.
type stallReader struct{ t *testing.T }

func (r stallReader) Read([]byte) (int, error) {
	r.t.Error("read past the Body preview")
	return 0, io.EOF
}
