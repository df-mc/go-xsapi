package nsal

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/df-mc/go-xsapi/v2/xal"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type testToken struct{}

func (testToken) SetAuthHeader(req *http.Request) {}

func TestTitleReturnsSignErrorBeforeSendingRequest(t *testing.T) {
	usedTransport := false
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		usedTransport = true
		return nil, errors.New("unexpected request")
	})}
	ctx := context.WithValue(context.Background(), xal.HTTPClient, client)

	_, err := Title(ctx, testToken{}, nil, "current")
	if err == nil || !strings.Contains(err.Error(), "sign request") {
		t.Fatalf("Title error = %v, want sign request failure", err)
	}
	if usedTransport {
		t.Fatal("Title sent request despite local signing failure")
	}
}

// A shared cold-load failure from one caller's HTTP client must not fail a waiter with a healthy client.
func TestDefaultWaiterRetriesWithOwnClientAfterSharedFailure(t *testing.T) {
	for name, fail := range map[string]func() (*http.Response, error){
		"transport error": func() (*http.Response, error) { return nil, errors.New("proxy unreachable") },
		"HTTP error": func() (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusBadGateway, Body: http.NoBody}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			resetDefaultTitle(t)
			synctest.Test(t, func(t *testing.T) {
				load := func(rt roundTripFunc) <-chan error {
					ctx := context.WithValue(t.Context(), xal.HTTPClient, &http.Client{Transport: rt})
					done := make(chan error, 1)
					go func() {
						_, err := Default(ctx)
						done <- err
					}()
					synctest.Wait()
					return done
				}

				release := make(chan struct{})
				broken := load(func(*http.Request) (*http.Response, error) {
					<-release
					return fail()
				})
				healthyCalls := 0
				healthy := load(func(*http.Request) (*http.Response, error) {
					healthyCalls++
					return defaultTitleResponse(), nil
				})
				if healthyCalls != 0 {
					t.Fatal("second caller did not join the in-flight load")
				}
				close(release)
				if err := <-broken; err == nil {
					t.Fatal("Default with broken client succeeded")
				}
				if err := <-healthy; err != nil {
					t.Fatalf("Default with healthy client: %v", err)
				}
				if healthyCalls != 1 {
					t.Fatalf("healthy client calls = %d, want 1", healthyCalls)
				}
			})
		})
	}
}
