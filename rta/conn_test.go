package rta

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestSubscribeHandlerErrorDoesNotDeadlock(t *testing.T) {
	srv := newConnTestServer(t)
	defer srv.Close()

	conn := srv.Dial(t)
	defer conn.Close()

	wantErr := errors.New("bad custom payload")
	sub := NewSubscription("test-resource", failingSubscribeHandler{err: wantErr})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- conn.Subscribe(ctx, sub)
	}()

	select {
	case err := <-done:
		if !errors.Is(err, wantErr) {
			t.Fatalf("Subscribe error = %v, want %v", err, wantErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Subscribe deadlocked after HandleSubscribe error")
	}
	if got := srv.unsubscribeCount.Load(); got != 1 {
		t.Fatalf("unsubscribe count = %d, want 1", got)
	}
	if sub.Active() {
		t.Fatal("subscription is active after HandleSubscribe error")
	}
}

func TestSubscribeHandlerErrorWithInterruptedCleanupDoesNotRetry(t *testing.T) {
	srv := newConnTestServer(t)
	defer srv.Close()

	conn := srv.Dial(t)
	defer conn.Close()

	wantErr := errors.New("bad custom payload")
	sub := NewSubscription("test-resource", failingSubscribeHandler{err: wantErr})
	srv.closeUnsubscribeResponse()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := conn.Subscribe(ctx, sub)
	if !errors.Is(err, wantErr) {
		t.Fatalf("Subscribe error = %v, want %v", err, wantErr)
	}
	if got := srv.subscribeCount.Load(); got != 1 {
		t.Fatalf("subscribe count = %d, want 1", got)
	}
	if sub.Active() {
		t.Fatal("subscription is active after HandleSubscribe error")
	}
}

func TestUnsubscribeFailurePreservesTrackedSubscription(t *testing.T) {
	srv := newConnTestServer(t)
	defer srv.Close()

	conn := srv.Dial(t)
	defer conn.Close()

	sub := NewSubscription("test-resource", NopSubscriptionHandler{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := conn.Subscribe(ctx, sub); err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}

	srv.unsubscribeStatus.Store(StatusServiceUnavailable)
	if err := conn.Unsubscribe(ctx, sub); err == nil {
		t.Fatal("Unsubscribe returned nil error, want failure")
	}
	if !sub.Active() {
		t.Fatal("subscription became inactive after failed unsubscribe")
	}
	conn.subscriptionsMu.RLock()
	_, tracked := conn.subscriptions[sub.ID()]
	conn.subscriptionsMu.RUnlock()
	if !tracked {
		t.Fatal("subscription was untracked after failed unsubscribe")
	}

	srv.unsubscribeStatus.Store(StatusOK)
	if err := conn.Unsubscribe(ctx, sub); err != nil {
		t.Fatalf("retry Unsubscribe returned error: %v", err)
	}
	if sub.Active() {
		t.Fatal("subscription is still active after successful unsubscribe")
	}
}

// TestUnsubscribeLastSubscriptionKeepsSocketReusable verifies that removing the
// last subscription does not proactively close the WebSocket. The open socket
// remains available for a later Subscribe to avoid an unnecessary redial.
func TestUnsubscribeLastSubscriptionKeepsSocketReusable(t *testing.T) {
	srv := newConnTestServer(t)
	defer srv.Close()

	conn := srv.Dial(t)
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	sub := NewSubscription("test-resource", NopSubscriptionHandler{})
	if err := conn.Subscribe(ctx, sub); err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}
	if err := conn.Unsubscribe(ctx, sub); err != nil {
		t.Fatalf("Unsubscribe returned error: %v", err)
	}
	assertAtomicUint32Stays(t, &srv.closeCount, 0, "websocket close count")
	if err := context.Cause(conn.ctx); err != nil {
		t.Fatalf("connection cause = %v, want nil", err)
	}

	next := NewSubscription("next-resource", NopSubscriptionHandler{})
	if err := conn.Subscribe(ctx, next); err != nil {
		t.Fatalf("second Subscribe returned error: %v", err)
	}
	if got := srv.dialCount.Load(); got != 1 {
		t.Fatalf("dial count = %d, want 1", got)
	}
	if !next.Active() {
		t.Fatal("second subscription is inactive")
	}
}

// TestUnsubscribeWaitsForInFlightSubscribe verifies that unsubscribe cannot
// remove the last tracked subscription while another Subscribe is still running.
func TestUnsubscribeWaitsForInFlightSubscribe(t *testing.T) {
	srv := newConnTestServer(t)
	defer srv.Close()

	conn := srv.Dial(t)
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	sub := NewSubscription("test-resource", NopSubscriptionHandler{})
	if err := conn.Subscribe(ctx, sub); err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}

	blockingHandler := newBlockingSubscribeHandler(1)
	next := NewSubscription("next-resource", blockingHandler)
	subscribeErr := make(chan error, 1)
	go func() {
		subscribeErr <- conn.Subscribe(ctx, next)
	}()
	select {
	case <-blockingHandler.entered:
	case <-time.After(time.Second):
		t.Fatal("second Subscribe did not reach handler")
	}

	unsubscribeErr := make(chan error, 1)
	go func() {
		unsubscribeErr <- conn.Unsubscribe(ctx, sub)
	}()

	select {
	case err := <-unsubscribeErr:
		t.Fatalf("Unsubscribe completed while Subscribe was still in progress: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if got := srv.closeCount.Load(); got != 0 {
		t.Fatalf("websocket close count = %d, want 0 before second Subscribe completes", got)
	}

	close(blockingHandler.unblock)
	if err := <-subscribeErr; err != nil {
		t.Fatalf("second Subscribe returned error: %v", err)
	}
	if err := <-unsubscribeErr; err != nil {
		t.Fatalf("Unsubscribe returned error: %v", err)
	}
	if got := srv.closeCount.Load(); got != 0 {
		t.Fatalf("websocket close count = %d, want 0 while second subscription is active", got)
	}
	if !next.Active() {
		t.Fatal("second subscription is inactive")
	}
}

// TestReconnectWithNoSubscriptionsDoesNotDial verifies that reconnect returns
// before dialing when Xbox closes an idle WebSocket with no active subscriptions
// to restore.
func TestReconnectWithNoSubscriptionsDoesNotDial(t *testing.T) {
	srv := newConnTestServer(t)
	defer srv.Close()

	conn := srv.Dial(t)
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	sub := NewSubscription("test-resource", NopSubscriptionHandler{})
	if err := conn.Subscribe(ctx, sub); err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}
	srv.closeAfterUnsubscribeResponse()
	if err := conn.Unsubscribe(ctx, sub); err != nil {
		t.Fatalf("Unsubscribe returned error: %v", err)
	}
	waitAtomicUint32(t, &srv.closeCount, 1, "websocket close count")
	assertAtomicUint32Stays(t, &srv.dialCount, 1, "dial count")
	if got := srv.dialCount.Load(); got != 1 {
		t.Fatalf("dial count = %d, want 1", got)
	}
	if err := context.Cause(conn.ctx); err != nil {
		t.Fatalf("connection cause = %v, want nil", err)
	}
}

func TestConcurrentSubscribeCoalescesSingleHandshake(t *testing.T) {
	srv := newConnTestServer(t)
	defer srv.Close()

	conn := srv.Dial(t)
	defer conn.Close()

	sub := NewSubscription("test-resource", NopSubscriptionHandler{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Go(func() {
			errs <- conn.Subscribe(ctx, sub)
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Subscribe returned error: %v", err)
		}
	}
	if got := srv.subscribeCount.Load(); got != 1 {
		t.Fatalf("subscribe count = %d, want 1", got)
	}
}

// TestTakeSubscriptionsForReconnectSkipsUnsubscribing verifies that reconnect
// only takes subscriptions that still need to be restored on a new WebSocket.
func TestTakeSubscriptionsForReconnectSkipsUnsubscribing(t *testing.T) {
	conn := &Conn{
		subscriptions: make(map[uint32]*Subscription),
	}

	keep := NewSubscription("keep-resource", NopSubscriptionHandler{})
	keep.activate(1, nil)
	skip := NewSubscription("skip-resource", NopSubscriptionHandler{})
	skip.activate(2, nil)
	skip.setUnsubscribing(true)
	conn.subscriptions[keep.ID()] = keep
	conn.subscriptions[skip.ID()] = skip

	resubscribe := conn.takeSubscriptionsForReconnect()
	if got, want := len(resubscribe), 1; got != want {
		t.Fatalf("resubscribe count = %d, want %d", got, want)
	}
	if resubscribe[0] != keep {
		t.Fatal("resubscribe list did not contain keep subscription")
	}
	if len(conn.subscriptions) != 0 {
		t.Fatalf("subscriptions map length = %d, want 0", len(conn.subscriptions))
	}
}

func TestReconnectRetriesInterruptedResubscribe(t *testing.T) {
	srv := newConnTestServer(t)
	defer srv.Close()

	conn := srv.Dial(t)
	defer conn.Close()

	sub := NewSubscription("test-resource", NopSubscriptionHandler{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Subscribe(ctx, sub); err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}

	srv.closeSubscribe(2)
	done := make(chan struct{})
	go func() {
		conn.reconnect()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reconnect did not retry interrupted resubscribe")
	}
	if got := srv.subscribeCount.Load(); got != 3 {
		t.Fatalf("subscribe count = %d, want 3", got)
	}
	if !sub.Active() {
		t.Fatal("subscription became inactive after interrupted resubscribe")
	}
	conn.subscriptionsMu.RLock()
	_, tracked := conn.subscriptions[sub.ID()]
	conn.subscriptionsMu.RUnlock()
	if !tracked {
		t.Fatal("subscription was not tracked after retried resubscribe")
	}
}

// A socket that keeps dropping mid-handshake must not turn into a closed Conn;
// the reconnect keeps going until a handshake lands.
func TestReconnectOutlastsPersistentInterruptedResubscribe(t *testing.T) {
	shortBackoff(t)
	srv := newConnTestServer(t)
	defer srv.Close()

	conn := srv.Dial(t)
	defer conn.Close()

	sub := NewSubscription("test-resource", NopSubscriptionHandler{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Subscribe(ctx, sub); err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}

	srv.closeSubscribesFrom(2)
	done := make(chan struct{})
	go func() {
		conn.reconnect()
		close(done)
	}()

	// Well past the handful of rounds a bounded budget would allow.
	waitAtomicUint32(t, &srv.subscribeCount, 8, "subscribe count")
	if conn.ctx.Err() != nil {
		t.Fatalf("connection closed during interrupted resubscribes: %v", context.Cause(conn.ctx))
	}
	srv.closeSubscribesFrom(0)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reconnect did not finish once the handshake stopped being interrupted")
	}
	if !sub.Active() {
		t.Fatal("subscription is inactive after the reconnect finally landed")
	}
	conn.subscriptionsMu.RLock()
	_, tracked := conn.subscriptions[sub.ID()]
	conn.subscriptionsMu.RUnlock()
	if !tracked {
		t.Fatal("subscription was not tracked after the reconnect landed")
	}
}

// An outage longer than any fixed dial budget must be waited out, not turned
// into a closed Conn with dead subscriptions.
func TestReconnectKeepsDialingThroughOutage(t *testing.T) {
	shortBackoff(t)
	srv := newConnTestServer(t)
	defer srv.Close()

	conn := srv.Dial(t)
	defer conn.Close()

	sub := NewSubscription("test-resource", NopSubscriptionHandler{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Subscribe(ctx, sub); err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}

	srv.rejectDials.Store(true)
	done := make(chan struct{})
	go func() {
		conn.reconnect()
		close(done)
	}()

	waitAtomicUint32(t, &srv.rejectedDials, 10, "rejected dial count")
	if conn.ctx.Err() != nil {
		t.Fatalf("connection closed during the outage: %v", context.Cause(conn.ctx))
	}
	srv.rejectDials.Store(false)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reconnect did not finish once dials were accepted again")
	}
	if got := srv.subscribeCount.Load(); got != 2 {
		t.Fatalf("subscribe count = %d, want 2 (initial + one resubscribe)", got)
	}
	if !sub.Active() {
		t.Fatal("subscription is inactive after the outage ended")
	}
}

// Closing the Conn during an outage ends the retries and reports the close
// cause to the subscriptions the reconnect was holding.
func TestCloseDuringOutageStopsReconnectAndDeactivates(t *testing.T) {
	shortBackoff(t)
	srv := newConnTestServer(t)
	defer srv.Close()

	conn := srv.Dial(t)

	sub := NewSubscription("test-resource", NopSubscriptionHandler{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Subscribe(ctx, sub); err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}

	srv.rejectDials.Store(true)
	done := make(chan struct{})
	go func() {
		conn.reconnect()
		close(done)
	}()
	waitAtomicUint32(t, &srv.rejectedDials, 3, "rejected dial count")

	if err := conn.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reconnect kept running after Close")
	}
	if sub.Active() {
		t.Fatal("subscription is still active after Close")
	}
}

// A Close that lands while a resubscribe handshake is in flight must still
// end with the subscription deactivated, even though the handshake re-tracks
// it after Close's own deactivation loop has run.
func TestCloseDuringResubscribeHandshakeDeactivates(t *testing.T) {
	shortBackoff(t)
	srv := newConnTestServer(t)
	defer srv.Close()

	conn := srv.Dial(t)
	handler := newBlockingSubscribeHandler(2)
	sub := NewSubscription("test-resource", handler)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Subscribe(ctx, sub); err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}

	done := make(chan struct{})
	go func() {
		conn.reconnect()
		close(done)
	}()
	select {
	case <-handler.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("resubscribe handshake did not reach the handler")
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}
	close(handler.unblock)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reconnect did not finish after Close")
	}
	if sub.Active() {
		t.Fatal("subscription is still active on a closed Conn")
	}
	conn.subscriptionsMu.RLock()
	_, tracked := conn.subscriptions[sub.ID()]
	conn.subscriptionsMu.RUnlock()
	if tracked {
		t.Fatal("subscription is still tracked on a closed Conn")
	}
}

// Close racing a reconnect must never leave a freshly dialed socket open:
// every socket the server accepted is closed once Close has returned.
func TestCloseRacingReconnectLeavesNoOpenSocket(t *testing.T) {
	shortBackoff(t)
	srv := newConnTestServer(t)
	defer srv.Close()

	for range 50 {
		conn := srv.Dial(t)
		sub := NewSubscription("test-resource", NopSubscriptionHandler{})
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := conn.Subscribe(ctx, sub); err != nil {
			cancel()
			t.Fatalf("Subscribe returned error: %v", err)
		}
		cancel()
		done := make(chan struct{})
		go func() {
			conn.reconnect()
			close(done)
		}()
		if err := conn.Close(); err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("reconnect did not finish after Close")
		}
		if sub.Active() {
			t.Fatal("subscription is still active after Close")
		}
	}
	waitAtomicUint32(t, &srv.closeCount, srv.dialCount.Load(), "closed socket count")
}

// TestCloseCancelsLongReconnectBackoff checks that both retry loops allow a
// delay beyond backoff's default elapsed-time limit and stop promptly on Close.
func TestCloseCancelsLongReconnectBackoff(t *testing.T) {
	for _, duringResubscribe := range []bool{false, true} {
		name := "dial"
		if duringResubscribe {
			name = "resubscribe"
		}
		t.Run(name, func(t *testing.T) {
			old := reconnectBackoff
			reconnectBackoff = func() backoff.BackOff { return backoff.NewConstantBackOff(time.Hour) }
			t.Cleanup(func() { reconnectBackoff = old })
			srv := newConnTestServer(t)
			defer srv.Close()
			conn := srv.Dial(t)
			defer conn.Close()
			sub := NewSubscription("test-resource", NopSubscriptionHandler{})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := conn.Subscribe(ctx, sub); err != nil {
				t.Fatal(err)
			}
			if duringResubscribe {
				srv.closeSubscribe(2)
			} else {
				srv.rejectDials.Store(true)
			}
			done := make(chan struct{})
			go func() {
				conn.reconnect()
				close(done)
			}()
			if duringResubscribe {
				waitAtomicUint32(t, &srv.subscribeCount, 2, "subscribe count")
			} else {
				waitAtomicUint32(t, &srv.rejectedDials, 1, "rejected dial count")
			}
			select {
			case <-done:
				t.Fatal("reconnect stopped instead of waiting for Close")
			case <-time.After(100 * time.Millisecond):
			}
			if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("Close did not cancel the reconnect wait")
			}
			if sub.Active() {
				t.Fatal("subscription is active after Close")
			}
		})
	}
}

// A socket that stays open but goes silent must be replaced and its
// subscriptions restored, or MPSD keeps treating the stale connection ID as offline.
func TestSilentWebSocketIsReplaced(t *testing.T) {
	shortBackoff(t)
	srv := newConnTestServer(t)
	defer srv.Close()
	srv.silentDial.Store(1)

	conn := srv.Dial(t, shortPing)
	defer conn.Close()

	h := newBlockingSubscribeHandler(2)
	defer close(h.unblock)
	sub := NewSubscription("test-resource", h)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Subscribe(ctx, sub); err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}

	select {
	case <-h.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("silent socket was not replaced")
	}
	if !sub.Active() {
		t.Fatal("subscription is inactive after the silent socket was replaced")
	}
	if got := sub.ID(); got == 1 {
		t.Fatal("subscription still has its ID from the silent socket")
	}
}

// A replacement that stalls must be retried with its subscriptions, or they are stranded.
func TestStalledReplacementIsRetried(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stall func(srv *connTestServer)
		dials uint32
	}{
		{"upgrade never finishes", func(srv *connTestServer) { srv.stallNextDial.Store(true) }, 2},
		{"silent after upgrade", func(srv *connTestServer) { srv.silentDial.Store(2) }, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortBackoff(t)
			srv := newConnTestServer(t)
			defer srv.Close()

			conn := srv.Dial(t, func(d *dialer) {
				d.pingTimeout, d.redialTimeout = 250*time.Millisecond, 250*time.Millisecond
			})
			defer conn.Close()

			h := newBlockingSubscribeHandler(2)
			defer close(h.unblock)
			sub := NewSubscription("test-resource", h)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := conn.Subscribe(ctx, sub); err != nil {
				t.Fatalf("Subscribe returned error: %v", err)
			}

			tc.stall(srv)
			_ = conn.conn.CloseNow()
			select {
			case <-h.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("stalled replacement was not retried")
			}
			if got := srv.dialCount.Load(); got != tc.dials {
				t.Fatalf("dial count = %d, want %d", got, tc.dials)
			}
			if srv.stallNextDial.Load() {
				t.Fatal("no redial stalled")
			}
		})
	}
}

// A forced reconnect must move subscriptions to a new socket without reporting them lost.
func TestReconnectRenewsSubscriptions(t *testing.T) {
	srv := newConnTestServer(t)
	defer srv.Close()
	conn := srv.Dial(t)

	h := &errorCountingHandler{}
	sub := NewSubscription("test-resource", h)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Subscribe(ctx, sub); err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}
	old := sub.ID()

	if err := conn.Reconnect(ctx); err != nil {
		t.Fatalf("Reconnect returned error: %v", err)
	}
	if !sub.Active() || sub.ID() == old {
		t.Fatalf("subscription active = %v with ID %d, want a new ID after %d", sub.Active(), sub.ID(), old)
	}
	waitAtomicUint32(t, &srv.closeCount, 1, "closed sockets")
	assertAtomicUint32Stays(t, &srv.dialCount, 2, "dial count")
	if got := h.errors.Load(); got != 0 {
		t.Fatalf("subscription reported lost %d times", got)
	}

	_ = conn.Close()
	if err := conn.Reconnect(ctx); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Reconnect on a closed Conn = %v, want %v", err, net.ErrClosed)
	}
}

// A refusal that passes must not report a subscription lost during a reconnect.
func TestReconnectRetriesTemporaryRefusal(t *testing.T) {
	for name, status := range map[string]int32{"throttled": StatusThrottled, "service unavailable": StatusServiceUnavailable} {
		t.Run(name, func(t *testing.T) {
			shortBackoff(t)
			srv := newConnTestServer(t)
			defer srv.Close()
			conn := srv.Dial(t)
			defer conn.Close()

			lost := make(chan error, 1)
			sub := NewSubscription("test-resource", lostHandler{lost: lost})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := conn.Subscribe(ctx, sub); err != nil {
				t.Fatalf("Subscribe returned error: %v", err)
			}

			srv.refuseNextSubscribe.Store(status)
			if err := conn.Reconnect(ctx); err != nil {
				t.Fatalf("Reconnect returned error: %v", err)
			}
			if srv.refuseNextSubscribe.Load() != StatusOK {
				t.Fatal("no subscribe was refused")
			}
			if !sub.Active() {
				t.Fatalf("subscription reported lost: %v", <-lost)
			}
		})
	}
}

type lostHandler struct {
	NopSubscriptionHandler
	lost chan error
}

func (h lostHandler) HandleError(err error) { h.lost <- err }

// A Subscribe whose socket is replaced before it returns must end up on the new socket.
func TestReconnectDuringSubscribeRenewsSubscription(t *testing.T) {
	for _, tc := range []struct {
		name  string
		other bool // another subscription makes the reconnect dial
	}{{"alone", false}, {"with another subscription", true}} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newConnTestServer(t)
			defer srv.Close()
			conn := srv.Dial(t)
			defer conn.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if tc.other {
				if err := conn.Subscribe(ctx, NewSubscription("other-resource", nil)); err != nil {
					t.Fatalf("Subscribe returned error: %v", err)
				}
			}
			h := newBlockingSubscribeHandler(1)
			sub := NewSubscription("test-resource", h)
			done := make(chan error, 1)
			go func() { done <- conn.Subscribe(ctx, sub) }()
			<-h.entered
			old := sub.ID()
			if err := conn.Reconnect(ctx); err != nil {
				t.Fatalf("Reconnect returned error: %v", err)
			}
			close(h.unblock)
			if err := <-done; err != nil {
				t.Fatalf("Subscribe returned error: %v", err)
			}
			if !sub.Active() || sub.ID() == old {
				t.Fatalf("subscription active = %v with ID %d, want a new ID after %d", sub.Active(), sub.ID(), old)
			}
			assertAtomicUint32Stays(t, &srv.dialCount, 2, "dial count")
		})
	}
}

// A replacement lost while its subscriptions are being restored must be replaced
// too: its reader cannot start a reconnect while one is running.
func TestReconnectReplacesSocketLostDuringRestore(t *testing.T) {
	shortBackoff(t)
	srv := newConnTestServer(t)
	defer srv.Close()
	conn := srv.Dial(t)
	defer conn.Close()

	h := newBlockingSubscribeHandler(2)
	sub := NewSubscription("test-resource", h)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Subscribe(ctx, sub); err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- conn.Reconnect(ctx) }()
	<-h.entered
	_ = conn.currentConn().CloseNow()
	waitAtomicUint32(t, &srv.closeCount, 2, "closed sockets")
	time.Sleep(20 * time.Millisecond) // let the reader see the loss
	close(h.unblock)
	if err := <-done; err != nil {
		t.Fatalf("Reconnect returned error: %v", err)
	}
	if got := srv.dialCount.Load(); got != 3 {
		t.Fatalf("dial count = %d, want 3", got)
	}
	if err := conn.ping(ctx, conn.currentConn()); err != nil {
		t.Fatalf("current socket is dead: %v", err)
	}
}

// A caller that has already given up must not cost other users of the Conn their socket.
func TestReconnectWithCanceledContextKeepsSocket(t *testing.T) {
	srv := newConnTestServer(t)
	defer srv.Close()
	conn := srv.Dial(t)
	defer conn.Close()

	sub := NewSubscription("test-resource", nil)
	if err := conn.Subscribe(context.Background(), sub); err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := conn.Reconnect(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Reconnect = %v, want %v", err, context.Canceled)
	}
	assertAtomicUint32Stays(t, &srv.dialCount, 1, "dial count")
}

type errorCountingHandler struct {
	NopSubscriptionHandler
	errors atomic.Uint32
}

func (h *errorCountingHandler) HandleError(error) { h.errors.Add(1) }

// A socket that answers pings must stay in use.
func TestRespondingWebSocketIsKept(t *testing.T) {
	srv := newConnTestServer(t)
	defer srv.Close()

	conn := srv.Dial(t, shortPing)
	defer conn.Close()

	sub := NewSubscription("test-resource", NopSubscriptionHandler{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Subscribe(ctx, sub); err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}
	waitAtomicUint32(t, &srv.pingCount, 5, "ping count")
	if got := srv.dialCount.Load(); got != 1 {
		t.Fatalf("dial count = %d, want 1", got)
	}
}

// shortPing gives pongs room for scheduler delays, but replaces a socket that
// ignores pings before five of them arrive.
func shortPing(d *dialer) {
	d.pingInterval, d.pingTimeout = 5*time.Millisecond, 250*time.Millisecond
}

// shortBackoff makes reconnect attempts wait one millisecond for the test.
func shortBackoff(t *testing.T) {
	t.Helper()
	old := reconnectBackoff
	reconnectBackoff = func() backoff.BackOff { return backoff.NewConstantBackOff(time.Millisecond) }
	t.Cleanup(func() { reconnectBackoff = old })
}

func TestZeroValueSubscriptionUsesNopHandler(t *testing.T) {
	var sub Subscription

	handler := sub.handler()
	if err := handler.HandleSubscribe(json.RawMessage(`{"ok":true}`)); err != nil {
		t.Fatalf("HandleSubscribe returned error: %v", err)
	}
	handler.HandleEvent(json.RawMessage(`{"ok":true}`))
	handler.HandleResync()
	handler.HandleError(errors.New("lost"))
}

func TestSubscribeCanUseReconnectedConnDuringResubscribe(t *testing.T) {
	srv := newConnTestServer(t)
	defer srv.Close()

	conn := srv.Dial(t)
	defer conn.Close()

	handler := newBlockingSubscribeHandler(2)
	sub := NewSubscription("test-resource", handler)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := conn.Subscribe(ctx, sub); err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}

	reconnectDone := make(chan struct{})
	go func() {
		conn.reconnect()
		close(reconnectDone)
	}()
	select {
	case <-handler.entered:
	case <-time.After(time.Second):
		t.Fatal("resubscribe did not reach subscription handler")
	}

	newSub := NewSubscription("new-resource", NopSubscriptionHandler{})
	callDone := make(chan error, 1)
	go func() {
		callDone <- conn.Subscribe(ctx, newSub)
	}()

	select {
	case err := <-callDone:
		if err != nil {
			t.Fatalf("Subscribe returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Subscribe blocked behind in-progress resubscribe")
	}

	close(handler.unblock)
	select {
	case <-reconnectDone:
	case <-time.After(time.Second):
		t.Fatal("reconnect did not complete")
	}
	if !sub.Active() {
		t.Fatal("existing subscription became inactive after resubscribe")
	}
	if !newSub.Active() {
		t.Fatal("new subscription is inactive")
	}
}

type failingSubscribeHandler struct {
	NopSubscriptionHandler
	err error
}

func (h failingSubscribeHandler) HandleSubscribe(json.RawMessage) error {
	return h.err
}

type blockingSubscribeHandler struct {
	NopSubscriptionHandler
	blockAt int32
	calls   atomic.Int32
	entered chan struct{}
	unblock chan struct{}
}

func newBlockingSubscribeHandler(blockAt int32) *blockingSubscribeHandler {
	return &blockingSubscribeHandler{
		blockAt: blockAt,
		entered: make(chan struct{}),
		unblock: make(chan struct{}),
	}
}

func (h *blockingSubscribeHandler) HandleSubscribe(json.RawMessage) error {
	if h.calls.Add(1) == h.blockAt {
		close(h.entered)
		<-h.unblock
	}
	return nil
}

type connTestServer struct {
	server            *httptest.Server
	dialCount         atomic.Uint32
	closeCount        atomic.Uint32
	subscribeCount    atomic.Uint32
	unsubscribeCount  atomic.Uint32
	unsubscribeStatus atomic.Int32
	// refuseNextSubscribe is the status the next subscribe fails with, unless StatusOK.
	refuseNextSubscribe atomic.Int32
	closeSubscribeID    atomic.Uint32
	closeSubscribeMin   atomic.Uint32
	closeUnsubscribe    atomic.Bool
	closeAfterUnsub     atomic.Bool
	// rejectDials refuses WebSocket upgrades, simulating a service outage.
	rejectDials   atomic.Bool
	rejectedDials atomic.Uint32
	// silentDial is the dial number whose socket stays open but never answers pings.
	silentDial atomic.Uint32
	pingCount  atomic.Uint32
	// stallNextDial leaves the next WebSocket upgrade unanswered.
	stallNextDial atomic.Bool
}

func newConnTestServer(t *testing.T) *connTestServer {
	t.Helper()
	s := &connTestServer{}
	s.unsubscribeStatus.Store(StatusOK)
	s.server = httptest.NewServer(http.HandlerFunc(s.handle))

	u, err := url.Parse(s.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	connectURLMu.Lock()
	oldURL := connectURL
	connectURL = &url.URL{Scheme: "ws", Host: u.Host, Path: "/"}
	connectURLMu.Unlock()
	t.Cleanup(func() {
		connectURLMu.Lock()
		connectURL = oldURL
		connectURLMu.Unlock()
	})
	return s
}

func (s *connTestServer) Close() {
	s.server.Close()
}

func (s *connTestServer) Dial(t *testing.T, opts ...func(*dialer)) *Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := newDialer(http.DefaultClient, log)
	for _, opt := range opts {
		opt(d)
	}
	c, err := d.dial(ctx)
	if err != nil {
		t.Fatalf("dial returned error: %v", err)
	}
	return newConn(c, d)
}

func (s *connTestServer) closeSubscribe(id uint32) {
	s.closeSubscribeID.Store(id)
}

func (s *connTestServer) closeSubscribesFrom(id uint32) {
	s.closeSubscribeMin.Store(id)
}

func (s *connTestServer) closeUnsubscribeResponse() {
	s.closeUnsubscribe.Store(true)
}

func (s *connTestServer) closeAfterUnsubscribeResponse() {
	s.closeAfterUnsub.Store(true)
}

func (s *connTestServer) handle(w http.ResponseWriter, r *http.Request) {
	if s.rejectDials.Load() {
		s.rejectedDials.Add(1)
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	if s.stallNextDial.CompareAndSwap(true, false) {
		<-r.Context().Done()
		return
	}
	var dial uint32
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{subprotocol},
		OnPingReceived: func(context.Context, []byte) bool {
			s.pingCount.Add(1)
			return s.silentDial.Load() != dial
		},
	})
	if err != nil {
		return
	}
	dial = s.dialCount.Add(1)
	defer func() {
		s.closeCount.Add(1)
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()

	for {
		var payload []json.RawMessage
		if err := wsjson.Read(context.Background(), conn, &payload); err != nil {
			return
		}
		typ, err := readHeader(payload)
		if err != nil {
			return
		}
		if len(payload) < 2 {
			return
		}
		var seq uint32
		if err := json.Unmarshal(payload[1], &seq); err != nil {
			return
		}

		switch typ {
		case typeSubscribe:
			id := s.subscribeCount.Add(1)
			if minID := s.closeSubscribeMin.Load(); minID != 0 && id >= minID {
				_ = conn.Close(websocket.StatusGoingAway, "test close")
				return
			}
			if s.closeSubscribeID.Load() == id {
				_ = conn.Close(websocket.StatusGoingAway, "test close")
				return
			}
			if status := s.refuseNextSubscribe.Swap(StatusOK); status != StatusOK {
				if err := wsjson.Write(context.Background(), conn, []any{typeSubscribe, seq, status}); err != nil {
					return
				}
				continue
			}
			if err := wsjson.Write(context.Background(), conn, []any{
				typeSubscribe,
				seq,
				StatusOK,
				id,
				json.RawMessage(`{"ok":true}`),
			}); err != nil {
				return
			}
		case typeUnsubscribe:
			s.unsubscribeCount.Add(1)
			if s.closeUnsubscribe.Load() {
				_ = conn.Close(websocket.StatusGoingAway, "test close")
				return
			}
			if err := wsjson.Write(context.Background(), conn, []any{
				typeUnsubscribe,
				seq,
				s.unsubscribeStatus.Load(),
			}); err != nil {
				return
			}
			if s.closeAfterUnsub.Load() {
				_ = conn.Close(websocket.StatusGoingAway, "test close")
				return
			}
		default:
			return
		}
	}
}

// waitAtomicUint32 waits until counter reaches want or fails the test.
func waitAtomicUint32(t *testing.T, counter *atomic.Uint32, want uint32, name string) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		got := counter.Load()
		if got >= want {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("%s = %d, want at least %d", name, got, want)
		case <-tick.C:
		}
	}
}

// assertAtomicUint32Stays fails if counter changes from want before a short
// deadline. It is used for negative lifecycle assertions where the code should
// not close or redial a WebSocket.
func assertAtomicUint32Stays(t *testing.T, counter *atomic.Uint32, want uint32, name string) {
	t.Helper()
	deadline := time.After(100 * time.Millisecond)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		got := counter.Load()
		if got != want {
			t.Fatalf("%s = %d, want %d", name, got, want)
		}
		select {
		case <-deadline:
			return
		case <-tick.C:
		}
	}
}

// A nil *Conn passed through a Provider must fail with ErrUnavailable, not panic.
func TestNilConnReportsUnavailable(t *testing.T) {
	var conn *Conn
	p := NewProvider(conn, conn)
	sub := NewSubscription("test-resource", nil)
	if err := p.Subscribe(context.Background(), sub); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Subscribe error = %v, want %v", err, ErrUnavailable)
	}
	if err := p.Unsubscribe(context.Background(), sub); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Unsubscribe error = %v, want %v", err, ErrUnavailable)
	}
}
