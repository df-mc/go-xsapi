package mpsd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/df-mc/go-xsapi/v2/internal"
	"github.com/df-mc/go-xsapi/v2/rta"
	"github.com/df-mc/go-xsapi/v2/xal/xsts"
	"github.com/google/uuid"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestJoinWithoutRTAFailsBeforeRequest(t *testing.T) {
	requests := 0
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("unexpected request")
	})}
	client := New(httpClient, nil, xsts.UserInfo{XUID: "1"}, nil)

	_, err := client.Join(context.Background(), uuid.New(), JoinConfig{})
	if !errors.Is(err, rta.ErrUnavailable) {
		t.Fatalf("Join error = %v, want %v", err, rta.ErrUnavailable)
	}
	if requests != 0 {
		t.Fatalf("requests = %d, want 0", requests)
	}
}

func TestSessionConstantsReturnsDetachedCopy(t *testing.T) {
	session := testSessionWithCache()

	constants := session.Constants()
	constants.System.Initiators[0] = "mutated-initiator"
	constants.Custom[0] = 'X'

	if got := session.cache.Constants.System.Initiators[0]; got != "original-initiator" {
		t.Fatalf("cache initiators mutated: got %q", got)
	}
	if got := string(session.cache.Constants.Custom); got != `{"constant":"original"}` {
		t.Fatalf("cache constants custom mutated: got %s", got)
	}
}

func TestSessionPropertiesReturnsDetachedCopy(t *testing.T) {
	session := testSessionWithCache()

	properties := session.Properties()
	properties.System.Keywords[0] = "mutated-keyword"
	properties.Custom[0] = 'X'

	if got := session.cache.Properties.System.Keywords[0]; got != "original-keyword" {
		t.Fatalf("cache keywords mutated: got %q", got)
	}
	if got := string(session.cache.Properties.Custom); got != `{"property":"original"}` {
		t.Fatalf("cache properties custom mutated: got %s", got)
	}
}

func TestSessionMemberReturnsDetachedCopy(t *testing.T) {
	session := testSessionWithCache()

	member, ok := session.Member("me")
	if !ok {
		t.Fatal("expected member snapshot")
	}
	member.Properties.System.Subscription.ChangeTypes[0] = ChangeTypeHost
	member.Properties.System.SecureDeviceAddress[0] = 9

	gotMember := session.cache.Members["me"]
	if got := gotMember.Properties.System.Subscription.ChangeTypes[0]; got != ChangeTypeEverything {
		t.Fatalf("cache change types mutated: got %q", got)
	}
	if got := gotMember.Properties.System.SecureDeviceAddress[0]; got != 1 {
		t.Fatalf("cache secure device address mutated: got %d", got)
	}
}

func TestSessionMembersReturnsDetachedCopies(t *testing.T) {
	session := testSessionWithCache()

	for _, listed := range session.Members() {
		listed.Constants.System.XUID = "mutated-from-iterator"
		listed.Properties.Custom[0] = 'Y'
	}

	gotMember := session.cache.Members["me"]
	if got := gotMember.Constants.System.XUID; got != "original-xuid" {
		t.Fatalf("cache member xuid mutated: got %q", got)
	}
	if got := string(gotMember.Properties.Custom); got != `{"memberProperty":"original"}` {
		t.Fatalf("cache member properties custom mutated: got %s", got)
	}
}

func testSessionWithCache() *Session {
	return &Session{
		cache: SessionDescription{
			Constants: &SessionConstants{
				System: &SessionConstantsSystem{
					Visibility:   "open",
					Initiators:   []string{"original-initiator"},
					Capabilities: json.RawMessage(`{"capability":true}`),
				},
				Custom: json.RawMessage(`{"constant":"original"}`),
			},
			Properties: &SessionProperties{
				System: &SessionPropertiesSystem{
					Keywords:                         []string{"original-keyword"},
					Turn:                             []uint32{1},
					Matchmaking:                      json.RawMessage(`{"mode":"original"}`),
					ServerConnectionStringCandidates: json.RawMessage(`["original"]`),
				},
				Custom: json.RawMessage(`{"property":"original"}`),
			},
			Members: map[string]*MemberDescription{
				"me": {
					Constants: &MemberConstants{
						System: &MemberConstantsSystem{
							XUID:       "original-xuid",
							Initialize: true,
						},
						Custom: json.RawMessage(`{"memberConstant":"original"}`),
					},
					Properties: &MemberProperties{
						System: &MemberPropertiesSystem{
							Active:              true,
							Connection:          uuid.New(),
							Subscription:        &MemberPropertiesSystemSubscription{ID: "SUB", ChangeTypes: []string{ChangeTypeEverything}},
							SecureDeviceAddress: []byte{1, 2, 3},
						},
						Custom: json.RawMessage(`{"memberProperty":"original"}`),
					},
				},
			},
		},
	}
}

func TestSessionUpdateReturnsDeletedOnNoContent(t *testing.T) {
	ref := SessionReference{
		ServiceConfigID: uuid.New(),
		TemplateName:    "template",
		Name:            "SESSION",
	}
	oldState := SessionDescription{
		Properties: &SessionProperties{Custom: json.RawMessage(`{"property":"old"}`)},
	}

	requests := 0
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.Method != http.MethodPut {
			t.Fatalf("request method = %s, want PUT", req.Method)
		}
		return &http.Response{
			StatusCode: http.StatusNoContent,
			Status:     http.StatusText(http.StatusNoContent),
			Body:       io.NopCloser(bytes.NewReader(nil)),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})}

	session := &Session{
		client: &Client{client: httpClient},
		ref:    ref,
		etag:   `"old-etag"`,
		cache:  oldState,
		closed: make(chan struct{}),
	}

	deleted, err := session.update(context.Background(), SessionDescription{
		Properties: &SessionProperties{Custom: json.RawMessage(`{"property":"patched"}`)},
	}, nil)
	if err != nil {
		t.Fatalf("update returned error: %v", err)
	}
	if !deleted {
		t.Fatal("update did not report deleted on 204")
	}

	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
	if got := session.etag; got != `"old-etag"` {
		t.Fatalf("etag = %q, want unchanged", got)
	}
	if got := string(session.cache.Properties.Custom); got != `{"property":"old"}` {
		t.Fatalf("cache mutated during update: got %s", got)
	}
}

func TestSessionSyncWaitsForInFlightUpdate(t *testing.T) {
	ref := SessionReference{
		ServiceConfigID: uuid.New(),
		TemplateName:    "template",
		Name:            "SESSION",
	}

	updateStarted := make(chan struct{})
	releaseUpdate := make(chan struct{})
	syncStarted := make(chan struct{}, 1)
	var updateOnce sync.Once
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.Method {
		case http.MethodPut:
			updateOnce.Do(func() { close(updateStarted) })
			<-releaseUpdate

			header := make(http.Header)
			header.Set("ETag", `"updated-etag"`)
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     http.StatusText(http.StatusOK),
				Body:       io.NopCloser(bytes.NewReader([]byte(`{}`))),
				Header:     header,
				Request:    req,
			}, nil
		case http.MethodGet:
			syncStarted <- struct{}{}
			return &http.Response{
				StatusCode: http.StatusNotModified,
				Status:     http.StatusText(http.StatusNotModified),
				Body:       io.NopCloser(bytes.NewReader(nil)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		default:
			t.Fatalf("request method = %s, want PUT or GET", req.Method)
			return nil, nil
		}
	})}

	session := &Session{
		client: &Client{client: httpClient},
		ref:    ref,
		etag:   `"old-etag"`,
		closed: make(chan struct{}),
	}

	updateDone := make(chan error, 1)
	go func() {
		_, err := session.update(context.Background(), SessionDescription{}, nil)
		updateDone <- err
	}()
	<-updateStarted

	syncDone := make(chan error, 1)
	go func() {
		syncDone <- session.Sync(context.Background())
	}()

	select {
	case <-syncStarted:
		t.Fatal("Sync started an HTTP request while update was still in flight")
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseUpdate)
	if err := <-updateDone; err != nil {
		t.Fatalf("update returned error: %v", err)
	}
	if err := <-syncDone; err != nil {
		t.Fatalf("Sync returned error: %v", err)
	}
	select {
	case <-syncStarted:
	case <-time.After(time.Second):
		t.Fatal("Sync did not start after update finished")
	}
}

func TestSessionSetCustomPropertiesMarksDeletedOnNoContent(t *testing.T) {
	ref := SessionReference{
		ServiceConfigID: uuid.New(),
		TemplateName:    "template",
		Name:            "SESSION",
	}

	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNoContent,
			Status:     http.StatusText(http.StatusNoContent),
			Body:       io.NopCloser(bytes.NewReader(nil)),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})}

	session := &Session{
		client: &Client{client: httpClient},
		ref:    ref,
		etag:   `"old-etag"`,
		cache: SessionDescription{
			Properties: &SessionProperties{Custom: json.RawMessage(`{"property":"old"}`)},
		},
		closed: make(chan struct{}),
	}

	if err := session.SetCustomProperties(context.Background(), json.RawMessage(`{"property":"patched"}`)); err != nil {
		t.Fatalf("SetCustomProperties returned error: %v", err)
	}
	if session.cache.Properties != nil {
		t.Fatalf("cache properties not cleared: %+v", session.cache.Properties)
	}
	if session.cache.Constants != nil || session.cache.Members != nil || session.cache.RoleTypes != nil {
		t.Fatalf("cache not cleared after delete: %+v", session.cache)
	}
	if got := session.etag; got != "" {
		t.Fatalf("etag = %q, want empty", got)
	}
	if err := session.Context().Err(); err != context.Canceled {
		t.Fatalf("session context err = %v, want %v", err, context.Canceled)
	}
	if err := session.Sync(context.Background()); err != net.ErrClosed {
		t.Fatalf("Sync error = %v, want %v", err, net.ErrClosed)
	}
}

func TestSessionSyncMarksDeletedWhenMissing(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			ref := SessionReference{
				ServiceConfigID: uuid.New(),
				TemplateName:    "template",
				Name:            "SESSION",
			}

			httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet {
					t.Fatalf("request method = %s, want GET", req.Method)
				}
				return &http.Response{
					StatusCode: status,
					Status:     http.StatusText(status),
					Body:       io.NopCloser(bytes.NewReader(nil)),
					Header:     make(http.Header),
					Request:    req,
				}, nil
			})}

			client := &Client{
				client:   httpClient,
				sessions: map[string]*Session{},
			}
			session := &Session{
				client: client,
				ref:    ref,
				etag:   `"old-etag"`,
				cache: SessionDescription{
					Properties: &SessionProperties{Custom: json.RawMessage(`{"property":"old"}`)},
				},
				closed: make(chan struct{}),
			}
			client.sessions[ref.URL().String()] = session

			if err := session.Sync(context.Background()); !errors.Is(err, net.ErrClosed) {
				t.Fatalf("Sync error = %v, want wrapping %v", err, net.ErrClosed)
			}
			if err := session.Context().Err(); err != context.Canceled {
				t.Fatalf("session context err = %v, want %v", err, context.Canceled)
			}
			if session.cache.Properties != nil || session.etag != "" {
				t.Fatalf("cache not cleared after delete: etag=%q cache=%+v", session.etag, session.cache)
			}
			if _, ok := client.sessions[ref.URL().String()]; ok {
				t.Fatal("deleted session still registered for RTA updates")
			}
		})
	}
}

func TestSessionSyncNotFoundDuringCloseDoesNotDeadlock(t *testing.T) {
	ref := SessionReference{
		ServiceConfigID: uuid.New(),
		TemplateName:    "template",
		Name:            "SESSION",
	}

	getStarted := make(chan struct{})
	releaseGet := make(chan struct{})
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		status := http.StatusNotFound
		if req.Method == http.MethodGet {
			close(getStarted)
			<-releaseGet
		}
		return &http.Response{
			StatusCode: status,
			Status:     http.StatusText(status),
			Body:       io.NopCloser(bytes.NewReader(nil)),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})}

	session := &Session{
		client: &Client{
			client:   httpClient,
			sessions: map[string]*Session{},
		},
		ref:    ref,
		closed: make(chan struct{}),
	}

	syncDone := make(chan error, 1)
	go func() { syncDone <- session.Sync(context.Background()) }()
	<-getStarted

	// CloseContext takes closeMu and then waits for syncMu held by Sync.
	closeDone := make(chan error, 1)
	go func() { closeDone <- session.CloseContext(context.Background()) }()
	time.Sleep(20 * time.Millisecond)
	close(releaseGet)

	select {
	case <-syncDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Sync deadlocked with a concurrent CloseContext")
	}
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("CloseContext deadlocked with a concurrent Sync")
	}
	if err := session.Context().Err(); err != context.Canceled {
		t.Fatalf("session context err = %v, want %v", err, context.Canceled)
	}
}

func TestSessionSyncNotFoundPreventsLaterUpdate(t *testing.T) {
	ref := SessionReference{
		ServiceConfigID: uuid.New(),
		TemplateName:    "template",
		Name:            "SESSION",
	}

	getStarted := make(chan struct{})
	releaseGet := make(chan struct{})
	var puts atomic.Int32
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			close(getStarted)
			<-releaseGet
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Status:     http.StatusText(http.StatusNotFound),
				Body:       io.NopCloser(bytes.NewReader(nil)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		}
		puts.Add(1)
		return nil, fmt.Errorf("unexpected %s request", req.Method)
	})}

	client := &Client{
		client:   httpClient,
		sessions: map[string]*Session{},
	}
	session := &Session{
		client: client,
		ref:    ref,
		closed: make(chan struct{}),
	}
	client.sessions[ref.URL().String()] = session

	syncDone := make(chan error, 1)
	go func() { syncDone <- session.Sync(context.Background()) }()
	<-getStarted
	updateDone := make(chan error, 1)
	go func() {
		updateDone <- session.SetCustomProperties(context.Background(), json.RawMessage(`{"property":"new"}`))
	}()
	close(releaseGet)

	if err := <-syncDone; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Sync error = %v, want %v", err, net.ErrClosed)
	}
	if err := <-updateDone; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("SetCustomProperties error = %v, want %v", err, net.ErrClosed)
	}
	if got := puts.Load(); got != 0 {
		t.Fatalf("PUT requests after Not Found = %d, want 0", got)
	}
	if err := session.Context().Err(); err != context.Canceled {
		t.Fatalf("session context err = %v, want %v", err, context.Canceled)
	}
}

func TestSessionSyncNotFoundKeepsReplacementRegistered(t *testing.T) {
	ref := SessionReference{ServiceConfigID: uuid.New(), TemplateName: "template", Name: "SESSION"}
	client := &Client{sessions: map[string]*Session{}}
	client.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Status:     http.StatusText(http.StatusNotFound),
			Body:       http.NoBody,
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})}
	old := &Session{client: client, ref: ref, closed: make(chan struct{})}
	replacement := &Session{client: client, ref: ref, closed: make(chan struct{})}
	client.sessions[ref.URL().String()] = replacement

	if err := old.Sync(context.Background()); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("old Sync error = %v, want %v", err, net.ErrClosed)
	}
	if got := client.sessions[ref.URL().String()]; got != replacement {
		t.Fatalf("registered session = %p, want replacement %p", got, replacement)
	}
	if err := replacement.Context().Err(); err != nil {
		t.Fatalf("replacement closed with old handle: %v", err)
	}
}

func TestSessionCloseContextClosesHandleWithoutClearingSyncedState(t *testing.T) {
	ref := SessionReference{
		ServiceConfigID: uuid.New(),
		TemplateName:    "template",
		Name:            "SESSION",
	}

	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPut {
			t.Fatalf("request method = %s, want PUT", req.Method)
		}
		header := make(http.Header)
		header.Set("ETag", `"new-etag"`)
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     http.StatusText(http.StatusOK),
			Body: io.NopCloser(bytes.NewReader([]byte(`{
				"properties": {
					"custom": {"property":"patched"}
				}
			}`))),
			Header:  header,
			Request: req,
		}, nil
	})}

	client := &Client{
		client:   httpClient,
		sessions: map[string]*Session{},
	}
	session := &Session{
		client: client,
		ref:    ref,
		etag:   `"old-etag"`,
		cache: SessionDescription{
			Properties: &SessionProperties{Custom: json.RawMessage(`{"property":"old"}`)},
		},
		closed: make(chan struct{}),
	}
	client.sessions[ref.URL().String()] = session

	if err := session.CloseContext(context.Background()); err != nil {
		t.Fatalf("CloseContext returned error: %v", err)
	}
	if got := string(session.cache.Properties.Custom); got != `{"property":"patched"}` {
		t.Fatalf("cache custom = %s, want synced response", got)
	}
	if got := session.etag; got != `"new-etag"` {
		t.Fatalf("etag = %q, want %q", got, `"new-etag"`)
	}
	if _, ok := client.sessions[ref.URL().String()]; ok {
		t.Fatal("session still registered after close")
	}
	if err := session.Context().Err(); err != context.Canceled {
		t.Fatalf("session context err = %v, want %v", err, context.Canceled)
	}
	if err := session.Sync(context.Background()); err != net.ErrClosed {
		t.Fatalf("Sync error = %v, want %v", err, net.ErrClosed)
	}
}

func TestSessionCloseContextConcurrentCloseSendsSingleUpdate(t *testing.T) {
	ref := SessionReference{
		ServiceConfigID: uuid.New(),
		TemplateName:    "template",
		Name:            "SESSION",
	}

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var requests atomic.Int32
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPut {
			t.Fatalf("request method = %s, want PUT", req.Method)
		}
		if n := requests.Add(1); n == 1 {
			close(firstStarted)
			<-releaseFirst
		}
		header := make(http.Header)
		header.Set("ETag", `"etag"`)
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     http.StatusText(http.StatusOK),
			Body:       io.NopCloser(bytes.NewReader([]byte(`{}`))),
			Header:     header,
			Request:    req,
		}, nil
	})}

	session := &Session{
		client: &Client{
			client:   httpClient,
			sessions: map[string]*Session{},
		},
		ref:    ref,
		closed: make(chan struct{}),
	}
	session.client.sessions[ref.URL().String()] = session

	// Hold closeMu so both goroutines contend on the same critical section once
	// released, instead of relying on scheduler timing.
	session.closeMu.Lock()
	errCh := make(chan error, 2)
	ready := make(chan struct{}, 2)
	for range 2 {
		go func() {
			ready <- struct{}{}
			errCh <- session.CloseContext(context.Background())
		}()
	}
	<-ready
	<-ready
	session.closeMu.Unlock()
	<-firstStarted
	close(releaseFirst)

	for range 2 {
		if err := <-errCh; err != nil {
			t.Fatalf("CloseContext returned error: %v", err)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
	if err := session.Context().Err(); err != context.Canceled {
		t.Fatalf("session context err = %v, want %v", err, context.Canceled)
	}
}

func TestSubscriptionHandlerClosesSessionsOnUserUnsubscribe(t *testing.T) {
	ref := SessionReference{
		ServiceConfigID: uuid.New(),
		TemplateName:    "template",
		Name:            "SESSION",
	}

	requests := make(chan struct{}, 1)
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPut {
			t.Fatalf("request method = %s, want PUT", req.Method)
		}
		requests <- struct{}{}
		header := make(http.Header)
		header.Set("ETag", `"etag"`)
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     http.StatusText(http.StatusOK),
			Body:       io.NopCloser(bytes.NewReader([]byte(`{}`))),
			Header:     header,
			Request:    req,
		}, nil
	})}

	client := &Client{
		client:   httpClient,
		sessions: map[string]*Session{},
	}
	session := &Session{
		client: client,
		ref:    ref,
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		closed: make(chan struct{}),
	}
	client.sessions[ref.URL().String()] = session

	handler := &subscriptionHandler{Client: client}
	handler.HandleError(rta.ErrUnsubscribed)

	select {
	case <-requests:
	case <-time.After(time.Second):
		t.Fatal("subscription unsubscribe did not close session")
	}
	select {
	case <-session.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("session context was not canceled")
	}
	if _, ok := client.sessions[ref.URL().String()]; ok {
		t.Fatal("session still registered after subscription unsubscribe")
	}
}

func TestSubscribeSerializesInFlightSubscribe(t *testing.T) {
	subscriber := &blockingSubscriber{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	client := New(nil, rta.NewProvider(subscriber, nil), xsts.UserInfo{}, nil)

	firstDone := make(chan error, 1)
	go func() {
		_, err := client.subscribe(context.Background())
		firstDone <- err
	}()
	<-subscriber.started

	secondDone := make(chan error, 1)
	go func() {
		_, err := client.subscribe(context.Background())
		secondDone <- err
	}()
	select {
	case <-subscriber.secondStarted:
		t.Fatal("second subscribe entered while first subscribe was in flight")
	case <-time.After(50 * time.Millisecond):
	}

	close(subscriber.release)
	if err := <-firstDone; err == nil {
		t.Fatal("first subscribe returned nil error")
	}
	if err := <-secondDone; err == nil {
		t.Fatal("second subscribe returned nil error")
	}
}

func TestSessionConnectionReconcileSerializesWithReconnect(t *testing.T) {
	ref := SessionReference{
		ServiceConfigID: uuid.New(),
		TemplateName:    "template",
		Name:            "SESSION",
	}
	oldConnectionID := uuid.New()
	newConnectionID := uuid.New()

	updates := make(chan uuid.UUID, 2)
	releaseFirst := make(chan struct{})
	var requests atomic.Int32
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPut {
			return nil, fmt.Errorf("request method = %s, want PUT", req.Method)
		}
		var changes SessionDescription
		if err := json.NewDecoder(req.Body).Decode(&changes); err != nil {
			return nil, err
		}
		member := changes.Members["me"]
		if member == nil || member.Properties == nil || member.Properties.System == nil {
			return nil, errors.New("connection update missing me member system properties")
		}
		connectionID := member.Properties.System.Connection
		updates <- connectionID
		if n := requests.Add(1); n == 1 {
			<-releaseFirst
		}

		body, err := json.Marshal(SessionDescription{
			Members: map[string]*MemberDescription{
				"me": {
					Properties: &MemberProperties{
						System: &MemberPropertiesSystem{
							Connection: connectionID,
							Active:     true,
						},
					},
				},
			},
		})
		if err != nil {
			return nil, err
		}
		header := make(http.Header)
		header.Set("ETag", `"etag"`)
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     http.StatusText(http.StatusOK),
			Body:       io.NopCloser(bytes.NewReader(body)),
			Header:     header,
			Request:    req,
		}, nil
	})}

	client := &Client{
		client:       httpClient,
		rta:          rta.NewProvider(subscriberFunc(func(context.Context, *rta.Subscription) error { return nil }), nil),
		subscription: rta.NewSubscription(resourceURI, nil),
		sessions:     map[string]*Session{},
	}
	handler := &subscriptionHandler{
		Client: client,
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	client.subscriptionData.Store(&subscriptionData{ConnectionID: oldConnectionID})
	session := &Session{
		client: client,
		ref:    ref,
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		h:      NopHandler{},
		cache: SessionDescription{
			Members: map[string]*MemberDescription{
				"me": {
					Properties: &MemberProperties{
						System: &MemberPropertiesSystem{
							Connection: uuid.New(),
							Active:     true,
						},
					},
				},
			},
		},
		closed: make(chan struct{}),
	}
	client.sessions[ref.URL().String()] = session

	reconcileDone := make(chan error, 1)
	go func() {
		reconcileDone <- client.reconcileSessionConnection(context.Background(), session)
	}()
	select {
	case got := <-updates:
		if got != oldConnectionID {
			t.Fatalf("initial reconcile connection ID = %s, want %s", got, oldConnectionID)
		}
	case <-time.After(time.Second):
		t.Fatal("initial reconcile did not start")
	}

	subscribeDone := make(chan error, 1)
	custom, err := json.Marshal(subscriptionData{ConnectionID: newConnectionID})
	if err != nil {
		t.Fatalf("marshal subscription data: %v", err)
	}
	go func() {
		subscribeDone <- handler.HandleSubscribe(custom)
	}()
	select {
	case got := <-updates:
		t.Fatalf("reconnect wrote connection ID %s while initial reconcile was in flight", got)
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseFirst)
	if err := <-reconcileDone; err != nil {
		t.Fatalf("initial reconcile returned error: %v", err)
	}
	if err := <-subscribeDone; err != nil {
		t.Fatalf("HandleSubscribe returned error: %v", err)
	}
	select {
	case got := <-updates:
		if got != newConnectionID {
			t.Fatalf("reconnect connection ID = %s, want %s", got, newConnectionID)
		}
	case <-time.After(time.Second):
		t.Fatal("reconnect did not update session connection ID")
	}
}

func TestSubscriptionHandlerCallbackRunsAfterReconcileLock(t *testing.T) {
	ref := SessionReference{
		ServiceConfigID: uuid.New(),
		TemplateName:    "template",
		Name:            "SESSION",
	}
	connectionID := uuid.New()

	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.Method {
		case http.MethodGet:
			return &http.Response{
				StatusCode: http.StatusNotModified,
				Status:     http.StatusText(http.StatusNotModified),
				Body:       io.NopCloser(bytes.NewReader(nil)),
				Header:     make(http.Header),
				Request:    req,
			}, nil
		case http.MethodPut:
			body, err := json.Marshal(SessionDescription{
				Members: map[string]*MemberDescription{
					"me": {
						Properties: &MemberProperties{
							System: &MemberPropertiesSystem{
								Connection: connectionID,
								Active:     true,
							},
						},
					},
				},
			})
			if err != nil {
				return nil, err
			}
			header := make(http.Header)
			header.Set("ETag", `"etag"`)
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     http.StatusText(http.StatusOK),
				Body:       io.NopCloser(bytes.NewReader(body)),
				Header:     header,
				Request:    req,
			}, nil
		default:
			return nil, fmt.Errorf("request method = %s, want GET or PUT", req.Method)
		}
	})}

	client := &Client{
		client:       httpClient,
		rta:          rta.NewProvider(subscriberFunc(func(context.Context, *rta.Subscription) error { return nil }), nil),
		subscription: rta.NewSubscription(resourceURI, nil),
		sessions:     map[string]*Session{},
	}
	client.subscriptionData.Store(&subscriptionData{ConnectionID: connectionID})
	callbackErr := make(chan error, 1)
	session := &Session{
		client: client,
		ref:    ref,
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		h: sessionChangeFunc(func(session *Session) {
			callbackErr <- client.reconcileSessionConnection(context.Background(), session)
		}),
		cache: SessionDescription{
			Members: map[string]*MemberDescription{
				"me": {
					Properties: &MemberProperties{
						System: &MemberPropertiesSystem{
							Connection: uuid.New(),
							Active:     true,
						},
					},
				},
			},
		},
		closed: make(chan struct{}),
	}
	client.sessions[ref.URL().String()] = session

	done := make(chan struct{})
	handler := &subscriptionHandler{
		Client: client,
		log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	go func() {
		handler.HandleResync()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("HandleResync deadlocked while invoking session handler")
	}
	if err := <-callbackErr; err != nil {
		t.Fatalf("callback reconcile returned error: %v", err)
	}
}

// MPSD refuses an activity whose member has a dead connection ID, so Publish must renew the ID once.
func TestPublishRenewsConnectionWhenActivityRefused(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int  // handle response while the connection is refused
		persistent bool // the refusal has another cause, so renewing does not help
		reconnects int
		wantErr    bool
	}{
		{name: "dead connection", status: http.StatusForbidden, reconnects: 1},
		{name: "refused for another reason", status: http.StatusForbidden, persistent: true, reconnects: 1, wantErr: true},
		{name: "other failure", status: http.StatusInternalServerError, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dead := uuid.New()
			directory := &connectionDirectory{dead: dead, status: tc.status, persistent: tc.persistent, connections: map[string]uuid.UUID{}}
			provider := &reconnectingProvider{id: dead}
			client := New(&http.Client{Transport: directory}, provider, xsts.UserInfo{XUID: "1"}, slog.New(slog.DiscardHandler))
			provider.client = client

			ref := SessionReference{ServiceConfigID: uuid.New(), TemplateName: "template", Name: "OTHER"}
			other := &Session{client: client, ref: ref, log: client.log, h: NopHandler{}, closed: make(chan struct{})}
			client.sessions[ref.URL().String()] = other

			// The second call must not reconnect again for a refusal that renewing did not lift.
			var session *Session
			for range 2 {
				var err error
				session, err = client.Publish(context.Background(), SessionReference{ServiceConfigID: uuid.New(), TemplateName: "template", Name: "NEW"}, PublishConfig{})
				if (err != nil) != tc.wantErr {
					t.Fatalf("Publish error = %v, want error %v", err, tc.wantErr)
				}
			}
			if provider.reconnects != tc.reconnects {
				t.Fatalf("reconnects = %d, want %d", provider.reconnects, tc.reconnects)
			}
			if other.Context().Err() != nil {
				t.Fatal("renewing the connection closed another session")
			}
			if tc.wantErr {
				return
			}
			for _, s := range []*Session{session, other} {
				if got := directory.connections[s.ref.URL().String()]; got != provider.id {
					t.Fatalf("session %s has connection %s, want the renewed %s", s.ref.Name, got, provider.id)
				}
			}
		})
	}
}

// A refusal that arrives after another call renewed the ID must not replace the ID that call retries with.
func TestPublishKeepsConnectionRenewedByAnotherCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dead := uuid.New()
		directory := &connectionDirectory{dead: dead, status: http.StatusForbidden, connections: map[string]uuid.UUID{}}
		provider := &reconnectingProvider{id: dead}
		var attempts atomic.Int32
		transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/handles" {
				switch attempts.Add(1) {
				case 2: // the second call's refusal, received while the first call retries
					time.Sleep(time.Second)
				case 3: // the first call's retry
					time.Sleep(2 * time.Second)
				}
			}
			return directory.RoundTrip(req)
		})
		client := New(&http.Client{Transport: transport}, provider, xsts.UserInfo{XUID: "1"}, slog.New(slog.DiscardHandler))
		provider.client = client
		provider.renewed = func(id uuid.UUID) {
			directory.mu.Lock()
			defer directory.mu.Unlock()
			// Only the ID of the newest socket is alive.
			directory.alive = id
		}
		var wg sync.WaitGroup
		publish := func(name string) {
			if _, err := client.Publish(context.Background(), SessionReference{ServiceConfigID: uuid.New(), TemplateName: "template", Name: name}, PublishConfig{}); err != nil {
				t.Errorf("Publish %s returned error: %v", name, err)
			}
		}
		provider.reconnecting = func() {
			// Let the second call's activity reach MPSD before the first renewal.
			if provider.reconnects == 1 {
				wg.Go(func() { publish("SECOND") })
				synctest.Wait()
			}
		}
		wg.Go(func() { publish("FIRST") })
		wg.Wait()
		if provider.reconnects != 1 {
			t.Errorf("reconnects = %d, want 1", provider.reconnects)
		}
	})
}

// RTA redials for as long as an outage lasts, so a refused activity must not wait for it forever.
func TestPublishReturnsRefusalWhenReconnectNeverFinishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dead := uuid.New()
		directory := &connectionDirectory{dead: dead, status: http.StatusForbidden, connections: map[string]uuid.UUID{}}
		provider := &reconnectingProvider{id: dead}
		client := New(&http.Client{Transport: directory}, stuckReconnector{provider}, xsts.UserInfo{XUID: "1"}, slog.New(slog.DiscardHandler))
		provider.client = client

		_, err := client.Publish(context.Background(), SessionReference{ServiceConfigID: uuid.New(), TemplateName: "template"}, PublishConfig{})
		var status *internal.StatusError
		if !errors.As(err, &status) || status.StatusCode != http.StatusForbidden {
			t.Fatalf("Publish error = %v, want the refusal", err)
		}
	})
}

// stuckReconnector is a provider whose replacement dials keep failing.
type stuckReconnector struct{ *reconnectingProvider }

func (stuckReconnector) Reconnect(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// A failure that passes must not close an open session while it moves to a new connection ID.
func TestRenewalRetriesOtherSessions(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(*http.Request) (*http.Response, error)
	}{
		{"service unavailable", func(req *http.Request) (*http.Response, error) {
			status := http.StatusServiceUnavailable
			return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: http.NoBody, Request: req}, nil
		}},
		{"transport error", func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dead := uuid.New()
				directory := &connectionDirectory{dead: dead, status: http.StatusForbidden, connections: map[string]uuid.UUID{}}
				provider := &reconnectingProvider{id: dead}
				ref := SessionReference{ServiceConfigID: uuid.New(), TemplateName: "template", Name: "OTHER"}
				var failed atomic.Bool
				transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == ref.URL().String() && provider.reconnects > 0 && failed.CompareAndSwap(false, true) {
						return tc.fail(req)
					}
					return directory.RoundTrip(req)
				})
				client := New(&http.Client{Transport: transport}, provider, xsts.UserInfo{XUID: "1"}, slog.New(slog.DiscardHandler))
				provider.client = client

				other := &Session{client: client, ref: ref, log: client.log, h: NopHandler{}, closed: make(chan struct{})}
				client.sessions[ref.URL().String()] = other
				if _, err := client.Publish(context.Background(), SessionReference{ServiceConfigID: uuid.New(), TemplateName: "template", Name: "NEW"}, PublishConfig{}); err != nil {
					t.Fatalf("Publish returned error: %v", err)
				}
				if !failed.Load() {
					t.Fatal("no connection update failed")
				}
				if other.Context().Err() != nil {
					t.Fatal("a failure that passed closed another session")
				}
				if got := directory.connections[ref.URL().String()]; got != provider.id {
					t.Fatalf("other session has connection %s, want the renewed %s", got, provider.id)
				}
			})
		})
	}
}

// Overlapping calls on a dead connection ID must all succeed over a real RTA socket.
func TestRenewalOverRTA(t *testing.T) {
	directory := &connectionDirectory{status: http.StatusForbidden, connections: map[string]uuid.UUID{}}
	server := httptest.NewServer(http.HandlerFunc(directory.serveRTA))
	defer server.Close()
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "rta.xboxlive.com" {
			req = req.Clone(req.Context())
			req.URL.Scheme, req.URL.Host = "http", server.Listener.Addr().String()
			return http.DefaultTransport.RoundTrip(req)
		}
		return directory.RoundTrip(req)
	})}
	log := slog.New(slog.DiscardHandler)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := rta.Dial(ctx, httpClient, log)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := New(httpClient, conn, xsts.UserInfo{XUID: "1"}, log)

	template := SessionReference{ServiceConfigID: uuid.New(), TemplateName: "template"}
	open, err := client.Publish(ctx, template, PublishConfig{})
	if err != nil {
		t.Fatalf("Publish returned error: %v", err)
	}
	directory.mu.Lock()
	directory.alive = uuid.New() // MPSD drops the connection ID; the socket stays up
	directory.mu.Unlock()

	sessions := make([]*Session, 6)
	var wg sync.WaitGroup
	for i := range sessions {
		wg.Go(func() {
			var err error
			if i%2 == 0 {
				sessions[i], err = client.Publish(ctx, template, PublishConfig{})
			} else {
				sessions[i], err = client.Join(ctx, uuid.New(), JoinConfig{})
			}
			if err != nil {
				t.Errorf("call %d returned error: %v", i, err)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	directory.mu.Lock()
	defer directory.mu.Unlock()
	if directory.dials != 2 {
		t.Errorf("RTA dials = %d, want 2", directory.dials)
	}
	for _, s := range append(sessions, open) {
		if s.Context().Err() != nil {
			t.Errorf("session %s was closed", s.ref.Name)
		}
		if got := directory.connections[s.ref.URL().String()]; got != directory.alive {
			t.Errorf("session %s has connection %s, want the live %s", s.ref.Name, got, directory.alive)
		}
	}
}

// serveRTA gives each socket's subscription a new connection ID, the only live one from then on.
func (d *connectionDirectory) serveRTA(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"rta.xboxlive.com.V2"}})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	d.mu.Lock()
	d.dials++
	id := d.dials
	d.mu.Unlock()
	for {
		var message []json.RawMessage
		if err := wsjson.Read(r.Context(), conn, &message); err != nil {
			return
		}
		connectionID := uuid.New()
		d.mu.Lock()
		d.alive = connectionID
		d.mu.Unlock()
		if err := wsjson.Write(r.Context(), conn, []any{1, message[1], rta.StatusOK, id, subscriptionData{ConnectionID: connectionID}}); err != nil {
			return
		}
	}
}

// connectionDirectory is an MPSD that refuses activities of sessions on a dead connection ID.
type connectionDirectory struct {
	dead        uuid.UUID
	alive       uuid.UUID // if set, the only connection ID that is not dead
	status      int
	persistent  bool
	mu          sync.Mutex
	connections map[string]uuid.UUID // by session URL
	dials       int
}

func (d *connectionDirectory) RoundTrip(req *http.Request) (*http.Response, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	respond := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(bytes.NewBufferString(body)), Header: make(http.Header), Request: req}, nil
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	if handle, ok := strings.CutPrefix(req.URL.Path, "/handles/"); ok {
		// Joining through a handle writes the member to the session it points at.
		ref := SessionReference{TemplateName: "template", Name: strings.TrimSuffix(handle, "/session")}
		joined := req.Clone(req.Context())
		joined.URL = ref.URL()
		joined.Body = io.NopCloser(bytes.NewReader(body))
		d.mu.Unlock()
		defer d.mu.Lock()
		resp, err := d.RoundTrip(joined)
		if resp != nil {
			resp.Header.Set("Content-Location", ref.URL().String())
		}
		return resp, err
	}
	if req.URL.Path == "/handles" {
		var handle activityHandle
		if err := json.Unmarshal(body, &handle); err != nil {
			return nil, err
		}
		connection := d.connections[handle.SessionReference.URL().String()]
		if d.persistent || connection == d.dead || d.alive != uuid.Nil && connection != d.alive {
			return respond(d.status, "")
		}
		return respond(http.StatusCreated, "")
	}
	var changes SessionDescription
	if err := json.Unmarshal(body, &changes); err != nil {
		return nil, err
	}
	if member := changes.Members["me"]; member != nil {
		d.connections[req.URL.String()] = member.Properties.System.Connection
	}
	if req.Header.Get("If-None-Match") == "*" {
		return respond(http.StatusCreated, string(body))
	}
	return respond(http.StatusOK, string(body))
}

// reconnectingProvider gives the client a new connection ID on each Reconnect, as RTA does.
type reconnectingProvider struct {
	client     *Client
	id         uuid.UUID
	reconnects int

	reconnecting func()          // if set, runs before the ID changes
	renewed      func(uuid.UUID) // if set, runs with the new ID
}

func (p *reconnectingProvider) Subscribe(context.Context, *rta.Subscription) error {
	if p.client.subscriptionData.Load() != nil {
		return nil
	}
	return p.subscribed()
}

func (p *reconnectingProvider) Unsubscribe(context.Context, *rta.Subscription) error { return nil }

func (p *reconnectingProvider) Reconnect(context.Context) error {
	p.reconnects++
	if p.reconnecting != nil {
		p.reconnecting()
	}
	p.id = uuid.New()
	if p.renewed != nil {
		p.renewed(p.id)
	}
	return p.subscribed()
}

func (p *reconnectingProvider) subscribed() error {
	custom, err := json.Marshal(subscriptionData{ConnectionID: p.id})
	if err != nil {
		return err
	}
	return (&subscriptionHandler{Client: p.client, log: p.client.log}).HandleSubscribe(custom)
}

type sessionChangeFunc func(*Session)

func (f sessionChangeFunc) HandleSessionChange(session *Session) {
	f(session)
}

type blockingSubscriber struct {
	started       chan struct{}
	secondStarted chan struct{}
	release       chan struct{}
	calls         atomic.Int32
}

type subscriberFunc func(context.Context, *rta.Subscription) error

func (f subscriberFunc) Subscribe(ctx context.Context, sub *rta.Subscription) error {
	return f(ctx, sub)
}

func (s *blockingSubscriber) Subscribe(context.Context, *rta.Subscription) error {
	switch s.calls.Add(1) {
	case 1:
		s.secondStarted = make(chan struct{})
		close(s.started)
		<-s.release
	case 2:
		close(s.secondStarted)
	}
	return errors.New("subscribe failed")
}
