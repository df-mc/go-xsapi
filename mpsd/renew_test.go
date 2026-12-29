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

// Overlapping calls on a dropped connection ID must all succeed after one renewal, without
// disturbing open sessions or other subscriptions on the shared RTA connection.
func TestRefusedActivityRenewsConnection(t *testing.T) {
	xbox := newFakeXbox(t)
	client, shared := xbox.client(t)
	losses := &lossCounter{}
	other := rta.NewSubscription("other-resource", losses)
	if err := shared.Subscribe(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	otherID := other.ID()
	sessions := make([]*Session, 7)
	sessions[0] = mustPublish(t, client, "OPEN")
	xbox.dropConnections()

	var wg sync.WaitGroup
	for i := 1; i < len(sessions); i++ {
		wg.Go(func() {
			var err error
			if i%2 == 0 {
				sessions[i], err = publish(t, client, uuid.NewString())
			} else {
				sessions[i], err = client.Join(t.Context(), uuid.New(), JoinConfig{})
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
	for _, s := range sessions {
		if s.Context().Err() != nil || !xbox.onLiveConnection(s) {
			t.Errorf("session %s is closed or not on a live connection ID", s.ref.Name)
		}
	}
	if got := xbox.dials.Load(); got != 2 {
		t.Errorf("RTA dials = %d, want 2", got)
	}
	if !other.Active() || other.ID() != otherID || losses.Load() != 0 {
		t.Error("the renewal disturbed another subscription on the shared connection")
	}
}

// A refusal that arrives after another call renewed the ID must not replace the ID that call retries with.
func TestLateRefusalKeepsRenewedConnection(t *testing.T) {
	xbox := newFakeXbox(t)
	client, _ := xbox.client(t)
	mustPublish(t, client, "OPEN")
	xbox.dropConnections()

	secondWaiting, firstRetrying := make(chan struct{}), make(chan struct{})
	xbox.beforeHandle = func(name string, attempt int) {
		switch fmt.Sprint(name, attempt) {
		case "FIRST1":
			<-secondWaiting // the second session is written with the dropped ID as well
		case "SECOND1":
			close(secondWaiting)
			<-firstRetrying
		case "FIRST2":
			close(firstRetrying)
			time.Sleep(50 * time.Millisecond) // let the second call act on its refusal
		}
	}
	var wg sync.WaitGroup
	for _, name := range []string{"FIRST", "SECOND"} {
		wg.Go(func() {
			if _, err := publish(t, client, name); err != nil {
				t.Errorf("Publish %s returned error: %v", name, err)
			}
		})
	}
	wg.Wait()
	if got := xbox.dials.Load(); got != 2 {
		t.Errorf("RTA dials = %d, want 2", got)
	}
}

// A refusal with another cause must not renew on every call, or stop a later renewal that would help.
func TestLastingRefusalPausesRenewal(t *testing.T) {
	xbox := newFakeXbox(t)
	client, _ := xbox.client(t)
	xbox.refused = "REFUSED"
	for range 2 {
		var status *internal.StatusError
		if _, err := publish(t, client, "REFUSED"); !errors.As(err, &status) || status.StatusCode != http.StatusForbidden {
			t.Fatalf("Publish error = %v, want the refusal", err)
		}
	}
	if got := xbox.dials.Load(); got != 2 {
		t.Fatalf("RTA dials = %d, want 2", got)
	}

	xbox.dropConnections()
	client.uselessRenewal = client.uselessRenewal.Add(-renewPause)
	if s := mustPublish(t, client, "LATER"); !xbox.onLiveConnection(s) {
		t.Fatal("session is not on a live connection ID")
	}
}

// The refused session must survive a temporary failure while it moves to the new ID.
func TestRenewalRetriesMovingRefusedSession(t *testing.T) {
	xbox := newFakeXbox(t)
	client, _ := xbox.client(t)
	mustPublish(t, client, "OPEN")
	xbox.dropConnections()
	xbox.failMove.Store(true)
	if s := mustPublish(t, client, "NEW"); !xbox.onLiveConnection(s) || xbox.failMove.Load() {
		t.Fatal("session did not move after a temporary failure")
	}
}

// A stuck update of an open session must not hold a refused call past its deadline, block
// later calls, or keep a replaced connection open.
func TestStuckSessionDoesNotBlockRenewal(t *testing.T) {
	defer func(old time.Duration) { moveTimeout = old }(moveTimeout)
	moveTimeout = 500 * time.Millisecond
	xbox := newFakeXbox(t)
	client, _ := xbox.client(t)
	open := mustPublish(t, client, "OPEN")
	xbox.dropConnections()
	mustPublish(t, client, "FIRST RENEWAL") // so that the next renewal replaces a connection the client owns
	xbox.dropConnections()
	open.syncMu.Lock()
	defer open.syncMu.Unlock()

	publishWithin := func(timeout time.Duration, name string) error {
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := client.Publish(ctx, SessionReference{TemplateName: "template", Name: name}, PublishConfig{})
			done <- err
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(3 * time.Second):
			t.Fatalf("Publish %s is still waiting for the stuck session", name)
			return nil
		}
	}
	if err := publishWithin(200*time.Millisecond, "NEW"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Publish error = %v, want the deadline", err)
	}
	if err := publishWithin(2*time.Second, "LATER"); err != nil {
		t.Fatalf("Publish after the stuck renewal returned error: %v", err)
	}
	waitFor(t, "the replaced connection to close", func() bool { return xbox.open.Load() == 2 })
}

// A move that runs out of time must report that as well as the failure it was retrying.
func TestRetryMoveReportsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		s := &Session{client: &Client{}, closed: make(chan struct{})}
		err := retryMove(ctx, s, func() error { return &internal.StatusError{StatusCode: http.StatusServiceUnavailable} })
		var status *internal.StatusError
		if !errors.As(err, &status) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want the refusal and the deadline", err)
		}
	})
}

// A renewed socket that drops while sessions move must be replaced, and the sessions moved again.
func TestRenewedSocketLostDuringMove(t *testing.T) {
	xbox := newFakeXbox(t)
	client, _ := xbox.client(t)
	open := mustPublish(t, client, "OPEN")
	xbox.dropConnections()
	var once sync.Once
	xbox.beforeWrite = func(name string) {
		if name == "OPEN" {
			once.Do(func() {
				xbox.closeLastSocket()
				time.Sleep(50 * time.Millisecond) // let the client see the loss
			})
		}
	}
	_, _ = publish(t, client, "NEW") // may fail, as its connection ID is lost
	waitFor(t, "the open session to reach a live connection ID", func() bool { return xbox.onLiveConnection(open) })
}

// A renewal that RTA answers without a connection ID must leave open sessions alone.
func TestMalformedRenewalKeepsSessions(t *testing.T) {
	xbox := newFakeXbox(t)
	client, _ := xbox.client(t)
	open := mustPublish(t, client, "OPEN")
	xbox.dropConnections()
	xbox.malformed.Store(true)
	if _, err := publish(t, client, "NEW"); err == nil {
		t.Fatal("Publish succeeded, want an error")
	}
	select {
	case <-open.Context().Done():
		t.Error("the open session was closed")
	case <-time.After(50 * time.Millisecond):
	}
}

// A refusal after the ID changed by itself says nothing about renewing, so it must not pause it.
func TestRefusalWithoutRenewalDoesNotPause(t *testing.T) {
	xbox := newFakeXbox(t)
	client, _ := xbox.client(t)
	xbox.refused = "REFUSED"
	xbox.beforeHandle = func(name string, attempt int) {
		if name == "REFUSED" && attempt == 1 {
			_ = client.handler.HandleSubscribe(fmt.Appendf(nil, `{"ConnectionId":%q}`, uuid.New()))
		}
	}
	if _, err := publish(t, client, "REFUSED"); err == nil || xbox.dials.Load() != 1 {
		t.Fatalf("Publish error = %v after %d dials, want an error after 1", err, xbox.dials.Load())
	}
	mustPublish(t, client, "NEXT") // the ID above is not live, so this must renew
}

func TestOtherFailureDoesNotRenew(t *testing.T) {
	xbox := newFakeXbox(t)
	client, _ := xbox.client(t)
	xbox.refused, xbox.refusal = "FAILED", http.StatusInternalServerError
	if _, err := publish(t, client, "FAILED"); err == nil {
		t.Fatal("Publish succeeded, want an error")
	}
	if got := xbox.dials.Load(); got != 1 {
		t.Fatalf("RTA dials = %d, want 1", got)
	}
}

// A caller without a deadline must get its refusal back when RTA cannot be reached.
func TestRenewalIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newJoinTestClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/handles" {
				return testResponse(req, http.StatusForbidden, "")
			}
			return testResponse(req, http.StatusCreated, "{}")
		})}, uuid.New())
		client.dialRTA = func(ctx context.Context) (*rta.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		_, err := client.Publish(context.Background(), SessionReference{ServiceConfigID: uuid.New(), TemplateName: "template"}, PublishConfig{})
		var status *internal.StatusError
		if !errors.As(err, &status) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Publish error = %v, want the refusal and the deadline", err)
		}
	})
}

// A failure that passes must not close an open session while it moves to a new connection ID.
func TestMovingSessionRetriesTemporaryFailure(t *testing.T) {
	for name, fail := range map[string]func(*http.Request) (*http.Response, error){
		"service unavailable": func(req *http.Request) (*http.Response, error) {
			return testResponse(req, http.StatusServiceUnavailable, "")
		},
		"request timeout": func(req *http.Request) (*http.Response, error) {
			return testResponse(req, http.StatusRequestTimeout, "")
		},
		"transport error":    func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF },
		"closed connection":  func(*http.Request) (*http.Response, error) { return nil, net.ErrClosed },
		"truncated response": func(req *http.Request) (*http.Response, error) { return testResponse(req, http.StatusOK, "{") },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var requests int
				client := newJoinTestClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if requests++; requests == 1 {
						return fail(req)
					}
					return testResponse(req, http.StatusOK, "{}")
				})}, uuid.New())
				ref := SessionReference{ServiceConfigID: uuid.New(), TemplateName: "template", Name: "OPEN"}
				open := &Session{client: client, ref: ref, log: client.log, h: NopHandler{}, closed: make(chan struct{})}
				client.sessions[ref.URL().String()] = open
				if err := client.handler.HandleSubscribe(fmt.Appendf(nil, `{"ConnectionId":%q}`, uuid.New())); err != nil {
					t.Fatal(err)
				}
				if open.Context().Err() != nil || requests != 2 {
					t.Fatalf("session closed = %v after %d requests, want it open after 2", open.Context().Err() != nil, requests)
				}
			})
		})
	}
}

// A replaced subscription can live on and reconnect, but it must no longer move or close sessions.
func TestReplacedSubscriptionKeepsSessions(t *testing.T) {
	xbox := newFakeXbox(t)
	client, _ := xbox.client(t)
	mustPublish(t, client, "OPEN")
	replaced := client.handler
	xbox.dropConnections()
	s := mustPublish(t, client, "NEW")
	renewed := client.subscriptionData.Load().ConnectionID

	if err := replaced.HandleSubscribe(fmt.Appendf(nil, `{"ConnectionId":%q}`, uuid.New())); err != nil {
		t.Fatal(err)
	}
	if client.subscriptionData.Load().ConnectionID != renewed || xbox.connection(s) != renewed {
		t.Error("session left the renewed connection ID")
	}
	replaced.HandleError(net.ErrClosed)
	xbox.resync(t)
	select {
	case <-s.Context().Done():
		t.Error("session was closed")
	case <-time.After(50 * time.Millisecond):
	}
	if got := xbox.reads.Load(); got != 0 {
		t.Errorf("a resync of the shared connection read %d sessions, want 0", got)
	}
}

// A call that picked up the old connection just before a renewal closed it must use the new one.
func TestSubscribeDuringRenewalUsesNewConnection(t *testing.T) {
	xbox := newFakeXbox(t)
	client, conn := xbox.client(t)
	client.rta = rta.NewProvider(subscriberFunc(func(context.Context, *rta.Subscription) error {
		client.linkMu.Lock()
		defer client.linkMu.Unlock()
		client.renewed = &renewedLink{conn: conn, subscription: rta.NewSubscription(resourceURI, client.handler)}
		return net.ErrClosed
	}), nil)
	if _, err := client.subscribe(t.Context()); err != nil {
		t.Fatalf("subscribe returned error: %v", err)
	}
}

// A renewal for a refusal with another cause must keep the working connection until sessions have left it.
func TestReplacedConnectionServesSessionsUntilTheyMove(t *testing.T) {
	xbox := newFakeXbox(t)
	client, _ := xbox.client(t)
	open := mustPublish(t, client, "OPEN")
	xbox.dropConnections()
	mustPublish(t, client, "NEW") // the open session is now on a connection the client owns
	changes := make(chan struct{}, 8)
	open.Handle(sessionChangeFunc(func(*Session) { changes <- struct{}{} }))

	xbox.refused = "REFUSED"
	var once sync.Once
	xbox.beforeWrite = func(name string) {
		if name != "OPEN" {
			return
		}
		once.Do(func() {
			xbox.tap(t, open)
			time.Sleep(50 * time.Millisecond) // let the change, or a closed socket, arrive
			if !xbox.onLiveConnection(open) {
				t.Error("the replaced connection closed before the session moved")
			}
		})
	}
	if _, err := publish(t, client, "REFUSED"); err == nil {
		t.Fatal("Publish of the refused session succeeded")
	}
	select {
	case <-changes:
	case <-time.After(time.Second):
		t.Error("a change that arrived before the session moved was lost")
	}
}

// A renewal must close the connection of the one before, and closing the client the last one.
func TestCloseClosesRenewedConnection(t *testing.T) {
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("during renewal %v", during), func(t *testing.T) {
			xbox := newFakeXbox(t)
			client, _ := xbox.client(t)
			original := client.subscription
			for _, name := range []string{"OPEN", "FIRST RENEWAL"} {
				mustPublish(t, client, name)
				xbox.dropConnections()
			}
			dial := client.dialRTA
			client.dialRTA = func(ctx context.Context) (*rta.Conn, error) {
				conn, err := dial(ctx)
				if during {
					_ = client.CloseContext(ctx)
				}
				return conn, err
			}
			if _, err := publish(t, client, "NEW"); during != (err != nil) {
				t.Fatalf("Publish error = %v, want error %v", err, during)
			}
			if err := client.CloseContext(t.Context()); err != nil {
				t.Fatalf("CloseContext returned error: %v", err)
			}
			waitFor(t, "only the shared socket to stay open", func() bool { return xbox.open.Load() == 1 })
			if original.Active() {
				t.Error("the shared connection still has the client's subscription")
			}
		})
	}
}

// fakeXbox serves RTA over real WebSockets, and an MPSD that refuses activities of
// sessions whose connection ID is not live.
type fakeXbox struct {
	server       *httptest.Server
	refused      string                         // name of a session that is always refused
	refusal      int                            // status of a refusal
	beforeHandle func(name string, attempt int) // runs before an activity is judged

	beforeWrite func(name string) // runs before a session is written
	failMove    atomic.Bool       // refuse the next update of session NEW with 503
	malformed   atomic.Bool       // leave the connection ID out of subscribe replies

	dials, open, reads atomic.Int32

	mu                    sync.Mutex
	live                  map[uuid.UUID]bool
	connections           map[string]uuid.UUID // by session name
	attempts              map[string]int       // by session name
	first, previous, last *websocket.Conn      // the oldest and the two newest sockets
}

func newFakeXbox(t *testing.T) *fakeXbox {
	x := &fakeXbox{refusal: http.StatusForbidden, live: map[uuid.UUID]bool{}, connections: map[string]uuid.UUID{}, attempts: map[string]int{}}
	x.server = httptest.NewServer(http.HandlerFunc(x.serveRTA))
	t.Cleanup(x.server.Close)
	return x
}

// client returns a Client on an RTA connection that the caller shares with it.
func (x *fakeXbox) client(t *testing.T) (*Client, *rta.Conn) {
	log := slog.New(slog.DiscardHandler)
	httpClient := &http.Client{Transport: x}
	shared, err := rta.Dial(t.Context(), httpClient, log)
	if err != nil {
		t.Fatal(err)
	}
	client := New(httpClient, shared, xsts.UserInfo{XUID: "1"}, log)
	t.Cleanup(func() {
		_ = client.Close()
		_ = shared.Close()
	})
	return client, shared
}

func (x *fakeXbox) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "rta.xboxlive.com" {
		req = req.Clone(req.Context())
		req.URL.Scheme, req.URL.Host = "http", x.server.Listener.Addr().String()
		return http.DefaultTransport.RoundTrip(req)
	}
	if req.Method == http.MethodGet {
		x.reads.Add(1)
		return testResponse(req, http.StatusNotModified, "")
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	if req.URL.Path == "/handles" {
		var handle activityHandle
		if err := json.Unmarshal(body, &handle); err != nil {
			return nil, err
		}
		name := handle.SessionReference.Name
		x.mu.Lock()
		x.attempts[name]++
		attempt := x.attempts[name]
		x.mu.Unlock()
		if x.beforeHandle != nil {
			x.beforeHandle(name, attempt)
		}
		x.mu.Lock()
		defer x.mu.Unlock()
		if name == x.refused || !x.live[x.connections[name]] {
			return testResponse(req, x.refusal, "")
		}
		return testResponse(req, http.StatusCreated, "")
	}

	// The rest writes a session, by reference or through a handle that points at one.
	ref := SessionReference{TemplateName: "template", Name: req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]}
	if handle, ok := strings.CutPrefix(req.URL.Path, "/handles/"); ok {
		ref.Name = strings.TrimSuffix(handle, "/session")
	}
	var changes SessionDescription
	if err := json.Unmarshal(body, &changes); err != nil {
		return nil, err
	}
	if x.beforeWrite != nil {
		x.beforeWrite(ref.Name)
	}
	if ref.Name == "NEW" && req.Header.Get("If-None-Match") == "" && x.failMove.CompareAndSwap(true, false) {
		return testResponse(req, http.StatusServiceUnavailable, "")
	}
	if member := changes.Members["me"]; member != nil {
		x.mu.Lock()
		x.connections[ref.Name] = member.Properties.System.Connection
		x.mu.Unlock()
	}
	status := http.StatusOK
	if req.Header.Get("If-None-Match") == "*" {
		status = http.StatusCreated
	}
	resp, err := testResponse(req, status, string(body))
	resp.Header.Set("Content-Location", ref.URL().String())
	return resp, err
}

// serveRTA gives each sessiondirectory subscription a connection ID that lives as long as its socket.
func (x *fakeXbox) serveRTA(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"rta.xboxlive.com.V2"}})
	if err != nil {
		return
	}
	x.dials.Add(1)
	x.open.Add(1)
	x.mu.Lock()
	x.previous, x.last = x.last, conn
	if x.first == nil {
		x.first = conn
	}
	x.mu.Unlock()
	var ids []uuid.UUID
	defer func() {
		_ = conn.CloseNow()
		x.mu.Lock()
		for _, id := range ids {
			delete(x.live, id)
		}
		x.mu.Unlock()
		x.open.Add(-1)
	}()
	for id := uint32(0); ; id++ {
		var message []json.RawMessage
		if err := wsjson.Read(context.Background(), conn, &message); err != nil {
			return
		}
		reply := []any{message[0], message[1], rta.StatusOK}
		if string(message[0]) == "1" { // subscribe
			reply = []any{message[0], message[1], rta.StatusOK, id, struct{}{}}
			if string(message[2]) == fmt.Sprintf("%q", resourceURI) && !x.malformed.Load() {
				connectionID := uuid.New()
				ids = append(ids, connectionID)
				x.mu.Lock()
				x.live[connectionID] = true
				x.mu.Unlock()
				reply[4] = subscriptionData{ConnectionID: connectionID}
			}
		}
		if err := wsjson.Write(context.Background(), conn, reply); err != nil {
			return
		}
	}
}

// dropConnections makes MPSD forget every connection ID while the sockets stay up.
func (x *fakeXbox) dropConnections() {
	x.mu.Lock()
	defer x.mu.Unlock()
	clear(x.live)
}

// resync tells the shared connection that it may have missed events.
func (x *fakeXbox) resync(t *testing.T) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if err := wsjson.Write(t.Context(), x.first, []any{4}); err != nil {
		t.Fatal(err)
	}
}

// tap tells the newest socket but one, which serves s until it moves, that s has changed.
func (x *fakeXbox) tap(t *testing.T, s *Session) {
	x.mu.Lock()
	defer x.mu.Unlock()
	event := map[string]any{"shoulderTaps": []any{map[string]any{"resource": s.ref.ServiceConfigID.String() + "~" + s.ref.TemplateName + "~" + s.ref.Name}}}
	if err := wsjson.Write(t.Context(), x.previous, []any{3, 0, event}); err != nil {
		t.Errorf("tap: %v", err)
	}
}

func (x *fakeXbox) closeLastSocket() {
	x.mu.Lock()
	defer x.mu.Unlock()
	_ = x.last.CloseNow()
}

func (x *fakeXbox) connection(s *Session) uuid.UUID {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.connections[s.ref.Name]
}

func (x *fakeXbox) onLiveConnection(s *Session) bool {
	id := x.connection(s)
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.live[id]
}

type lossCounter struct {
	rta.NopSubscriptionHandler
	atomic.Int32
}

func (l *lossCounter) HandleError(error) { l.Add(1) }

func publish(t *testing.T, client *Client, name string) (*Session, error) {
	return client.Publish(t.Context(), SessionReference{TemplateName: "template", Name: name}, PublishConfig{})
}

func mustPublish(t *testing.T, client *Client, name string) *Session {
	t.Helper()
	s, err := publish(t, client, name)
	if err != nil {
		t.Fatalf("Publish %s returned error: %v", name, err)
	}
	return s
}

func testResponse(req *http.Request, status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(bytes.NewBufferString(body)), Header: make(http.Header), Request: req}, nil
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}
