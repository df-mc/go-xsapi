package xal

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// The error keeps Xbox's reason code and body, and callers can still read the whole body after it.
func TestUnexpectedStatusKeepsReason(t *testing.T) {
	const body = `{"XErr":2148916238,"Message":""}`
	resp := &http.Response{
		Status:     "400 Bad Request",
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"X-Err": []string{"2148916238"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    &http.Request{Method: http.MethodPost, URL: &url.URL{Scheme: "https", Host: "device.auth.xboxlive.com", Path: "/device/authenticate"}},
	}

	err := UnexpectedStatus(resp)
	if err.XErr != 0x8015DC0E || string(err.Body) != body {
		t.Fatalf("XErr = %#x, Body = %q", err.XErr, err.Body)
	}
	want := `POST https://device.auth.xboxlive.com/device/authenticate: 400 Bad Request (X-Err 0X8015DC0E): "{\"XErr\":2148916238,\"Message\":\"\"}"`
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
	if got, want := UnexpectedStatus(resp).Error(), "GET https://example.com: 503 Service Unavailable"; got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
}
