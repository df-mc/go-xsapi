package mpsd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/df-mc/go-xsapi/v2/internal"
	"github.com/df-mc/go-xsapi/v2/rta"
	"github.com/google/uuid"
)

// subscribe subscribes with the RTA (Real-Time Activity) Services in Xbox Live.
// The subscription is used to associate with a multiplayer session to receive
// notifications for changes in the session.
func (c *Client) subscribe(ctx context.Context) (uuid.UUID, error) {
	c.subscribeMu.Lock()
	defer c.subscribeMu.Unlock()

	conn, subscription := c.link()
	err := conn.Subscribe(ctx, subscription)
	if err != nil {
		// A renewal may have closed conn after it was read.
		if renewedConn, renewed := c.link(); renewed != subscription {
			err = renewedConn.Subscribe(ctx, renewed)
		}
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("mpsd: subscribe to %q: %w", resourceURI, err)
	}
	if data := c.subscriptionData.Load(); data != nil && data.ConnectionID != uuid.Nil {
		return data.ConnectionID, nil
	}
	return uuid.Nil, errors.New("mpsd: missing RTA connection ID")
}

// renewedLink is an RTA connection that the Client dialed and its subscription.
type renewedLink struct {
	conn         *rta.Conn
	subscription *rta.Subscription
}

// link returns the RTA connection and subscription that sessions depend on.
func (c *Client) link() (rta.Provider, *rta.Subscription) {
	c.linkMu.RLock()
	defer c.linkMu.RUnlock()
	if c.renewed != nil {
		return c.renewed.conn, c.renewed.subscription
	}
	return c.rta, c.subscription
}

// renewConnection replaces a connection ID that MPSD has dropped and moves open
// sessions to the new one. It uses a new RTA connection, because the current one
// may be shared and still serve its other subscriptions. The caller must hold renewSlot.
func (c *Client) renewConnection(ctx context.Context) error {
	conn, err := c.dialRTA(ctx)
	if err != nil {
		return fmt.Errorf("dial RTA: %w", err)
	}
	handler := c.newSubscriptionHandler(c.handler)
	subscription := rta.NewSubscription(resourceURI, handler)
	if err := conn.Subscribe(ctx, subscription); err != nil {
		_ = conn.Close()
		return fmt.Errorf("subscribe to %q: %w", resourceURI, err)
	}

	_, replaced := c.link()
	c.handler = handler
	c.linkMu.Lock()
	old := c.renewed
	c.renewed = &renewedLink{conn: conn, subscription: subscription}
	c.linkMu.Unlock()

	moved := make(chan struct{})
	go func() {
		if !c.closed.Load() {
			// If conn drops from here on, its reconnect moves the sessions again.
			c.reconcileMu.Lock()
			handler.moveSessions(c.subscriptionData.Load().ConnectionID)
			c.reconcileMu.Unlock()
		}
		// Only now is the old subscription not needed. It stays on a shared connection
		// until the Client closes, as unsubscribing now could race with a reconnect.
		replaced.Handle(nil)
		close(moved)
		if old != nil {
			_ = old.conn.Close()
		}
	}()
	select {
	case <-moved:
	case <-ctx.Done():
		err = fmt.Errorf("move open sessions: %w", ctx.Err())
	}
	if c.closed.Load() {
		_ = conn.Close()
		return net.ErrClosed
	}
	return err
}

// resourceURI is the resource URI used to subscribe with RTA (Real-Time Activity) Services
// in Xbox Live. The subscription is then used to associate with a multiplayer session to
// get updates in a WebSocket connection.
const resourceURI = "https://sessiondirectory.xboxlive.com/connections/"

// Handler receives session events delivered over an RTA (Real-Time Activity)
// subscription. It is primarily used to react to changes made to a remote
// session in the Multiplayer Session Directory.
//
// A Handler can be registered on a session via [Session.Handle].
// NopHandler provides a no-op implementation of Handler.
type Handler interface {
	// HandleSessionChange is called when a change is made to a remote session
	// in the directory. This includes events such as a member joining the
	// session or a custom property being updated. For the full list of changes
	// that trigger this handler, refer to the ChangeType* constants defined in
	// this package.
	HandleSessionChange(session *Session)
}

// NopHandler is a no-op implementation of [Handler]. It is used as the default
// handler for a Session. A custom implementation can be registered at any time
// via [Session.Handle].
type NopHandler struct{}

// HandleSessionChange implements [Handler.HandleSessionChange].
func (NopHandler) HandleSessionChange(*Session) {}

// subscriptionData describes a wire representation of the custom payload
// included in the RTA subscription.
type subscriptionData struct {
	// ConnectionID is used to associate the RTA subscription with a multiplayer
	// session. It can be used as the [MemberPropertiesSystem.Connection] field.
	ConnectionID uuid.UUID `json:"ConnectionId"`
}

// subscriptionHandler handles events received over an RTA subscription
// associated with a multiplayer session.
//
// It decodes subscription events, interprets shoulder taps, and extracts
// session references from resource identifiers included in the notifications
// in order to synchronize the session properties with the latest state.
type subscriptionHandler struct {
	*Client
	log *slog.Logger

	replaces *subscriptionHandler // retired, and set to nil, once this handler's subscription starts
	retired  bool                 // guarded by reconcileMu

	rta.NopSubscriptionHandler
}

// newSubscriptionHandler returns a handler that takes over from replaces, if not nil.
func (c *Client) newSubscriptionHandler(replaces *subscriptionHandler) *subscriptionHandler {
	return &subscriptionHandler{Client: c, log: c.log.With("src", "subscription handler"), replaces: replaces}
}

func (h *subscriptionHandler) HandleSubscribe(custom json.RawMessage) error {
	h.reconcileMu.Lock()
	defer h.reconcileMu.Unlock()

	// The custom data includes a connection ID which can be used for the
	// Connection field in the member constants for receiving notifications for
	// the changes to its participating multiplayer session.
	var data subscriptionData
	if err := json.Unmarshal(custom, &data); err != nil {
		// If we return this error here, the Subscribe() call on rta.Conn will fail.
		return fmt.Errorf("parse subscription data: %w", err)
	}
	if data.ConnectionID == uuid.Nil {
		return errors.New("missing RTA connection ID in subscription data")
	}
	if h.retired {
		return nil // sessions have moved to another subscription
	}
	h.subscriptionData.Store(&data)

	h.log.Debug("received subscription data", "connectionID", data.ConnectionID)

	if h.replaces != nil {
		h.replaces.retired = true
		h.replaces = nil
		return nil // renewConnection moves the sessions once RTA tracks this subscription
	}
	h.moveSessions(data.ConnectionID)
	return nil
}

// moveTimeout bounds moving open sessions to a new connection ID; tests shorten it.
var moveTimeout = 15 * time.Second

// moveSessions moves open sessions to connectionID and closes those it cannot
// move. The caller must hold reconcileMu, so a session that is stuck in another
// update is left to its goroutine after moveTimeout.
func (h *subscriptionHandler) moveSessions(connectionID uuid.UUID) {
	ctx, cancel := context.WithTimeout(context.Background(), moveTimeout)
	sessions := h.sessionSnapshot()
	var wg sync.WaitGroup
	for _, session := range sessions {
		wg.Go(func() {
			move := func() error { return reconcileSessionConnection(ctx, session, connectionID) }
			if err := retryMove(ctx, session, move); err != nil {
				if session.Context().Err() != nil || h.closed.Load() {
					return
				}
				session.log.Error("error updating connection ID", "err", err)
				if closeErr := session.Close(); closeErr != nil {
					session.log.Error("error closing session after connection ID update failure", "err", closeErr)
					session.closeMu.Lock()
					session.closeLocked()
					session.closeMu.Unlock()
				}
				return
			}
		})
	}

	go func() {
		wg.Wait()
		cancel()
	}()
	<-ctx.Done()
}

// retryMove calls move, which writes a connection ID to session, until it succeeds,
// ctx is done, or session cannot be moved.
func retryMove(ctx context.Context, session *Session, move func() error) error {
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		err := move()
		if err != nil && (session.Context().Err() != nil || session.client.closed.Load() || !temporaryFailure(err)) {
			err = backoff.Permanent(err)
		}
		return struct{}{}, err
	})
	if retryErr := backoff.AsRetryError(err); retryErr != nil {
		return errors.Join(retryErr.LastErr, ctx.Err())
	}
	return err
}

// temporaryFailure reports whether a session may still exist after its update failed with err.
func temporaryFailure(err error) bool {
	var status *internal.StatusError
	if !errors.As(err, &status) {
		return true
	}
	return status.StatusCode == http.StatusRequestTimeout || status.StatusCode == http.StatusTooManyRequests ||
		status.StatusCode >= http.StatusInternalServerError
}

// HandleEvent handles an event received over the RTA subscription associated
// with the multiplayer session.
//
// The event payload describes changes to the session, such as members joining
// or leaving, or updates to session or member properties.
func (h *subscriptionHandler) HandleEvent(custom json.RawMessage) {
	var event subscriptionEvent
	if err := json.Unmarshal(custom, &event); err != nil {
		h.log.Error("error decoding subscription event",
			slog.Any("error", err),
			slog.String("data", string(custom)),
		)
		return
	}

	if len(event.ShoulderTaps) == 0 {
		h.log.Debug("subscription event does not include any shoulder taps",
			slog.String("data", string(custom)))
		return
	}

	refs := make([]SessionReference, 0, len(event.ShoulderTaps))
	for _, tap := range event.ShoulderTaps {
		ref, err := h.parseReference(tap.Resource)
		if err != nil {
			h.log.Error("error parsing resource identifier in subscription event as session reference",
				slog.Any("error", err), slog.String("resource", tap.Resource))
			continue
		}
		refs = append(refs, ref)
	}

	for _, session := range h.sessionSnapshot() {
		if slices.ContainsFunc(refs, func(reference SessionReference) bool {
			// Shoulder taps may deliver TemplateName and Name in lowercase,
			// so use Compare for case-insensitive matching.
			return reference.Equal(session.Reference())
		}) {
			go func() {
				ctx, cancel := context.WithTimeout(session.Context(), time.Second*15)
				defer cancel()

				if err := h.syncSession(ctx, session); err != nil {
					h.log.Error("error synchronizing multiplayer session",
						slog.Any("error", err))
					return
				}
				h.log.Debug("synchronized multiplayer session",
					slog.Group("session",
						slog.String("ref", session.Reference().URL().String()),
					),
				)
				session.handler().HandleSessionChange(session)
			}()
		}
	}
}

func (h *subscriptionHandler) HandleResync() {
	sessions := h.sessionSnapshot()
	var wg sync.WaitGroup
	for _, session := range sessions {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second*15)
			defer cancel()
			if err := h.syncSession(ctx, session); err != nil {
				h.log.Error("error resyncing multiplayer session", slog.Any("err", err))
				return
			}
			session.handler().HandleSessionChange(session)
		})
	}
	wg.Wait()
}

// syncSession synchronizes session while ordered against subscription
// reconciliation, but returns before user callbacks are invoked.
func (h *subscriptionHandler) syncSession(ctx context.Context, session *Session) error {
	h.reconcileMu.RLock()
	defer h.reconcileMu.RUnlock()
	return session.Sync(ctx)
}

func (h *subscriptionHandler) HandleError(err error) {
	for _, session := range h.sessionSnapshot() {
		// TODO: Cancel the background context of the session.
		go func() {
			h.reconcileMu.RLock()
			defer h.reconcileMu.RUnlock()

			if h.retired || h.replaces != nil {
				return // sessions depend on another subscription
			}
			session.log.Error("subscription lost", "err", err)
			if closeErr := session.Close(); closeErr != nil {
				session.log.Error("error closing session after subscription loss", "err", closeErr)
				session.closeMu.Lock()
				session.closeLocked()
				session.closeMu.Unlock()
			}
		}()
	}
}

// sessionSnapshot returns the currently tracked sessions without keeping
// sessionsMu held while callers perform network or close operations.
func (h *subscriptionHandler) sessionSnapshot() []*Session {
	h.sessionsMu.RLock()
	defer h.sessionsMu.RUnlock()

	sessions := make([]*Session, 0, len(h.sessions))
	for _, session := range h.sessions {
		sessions = append(sessions, session)
	}
	return sessions
}

// parseReference parses a SessionReference from a resource identifier included
// in a shoulder tap received over an RTA subscription.
//
// The input string is expected to be formatted as:
//
//	[ServiceConfigID]~[TemplateName]~[SessionName]
//
// where the segments correspond to fields of SessionReference.
func (h *subscriptionHandler) parseReference(s string) (ref SessionReference, err error) {
	segments := strings.Split(s, "~")
	if len(segments) != 3 {
		return ref, fmt.Errorf("badly formatted session reference, must consist of three parts separated with '~' character: %q", s)
	}
	ref.ServiceConfigID, err = uuid.Parse(segments[0])
	if err != nil {
		return ref, fmt.Errorf("parse service config ID: %w", err)
	}
	ref.TemplateName, ref.Name = segments[1], segments[2]
	return ref, nil
}

// subscriptionEvent represents a subscription event received from Xbox Live
// Real-Time Activity (RTA) services.
//
// A subscription event contains one or more shoulder taps that indicate
// changes to resources in the Multiplayer Session Directory (MPSD).
type subscriptionEvent struct {
	// ShoulderTaps contains lightweight notifications indicating changes to
	// resources associated with the subscription.
	//
	// Each shoulder tap references a specific resource that has changed and
	// provides the change number and branch identifying the version of that
	// resource. The shoulder tap does not contain the updated resource data;
	// clients are expected to sync the resource to the latest state separately if needed.
	ShoulderTaps []shoulderTap `json:"shoulderTaps"`
}

// shoulderTap is a lightweight notification included in an RTA subscription
// event to indicate that a specific resource in the Multiplayer Session
// Directory (MPSD) has changed.
type shoulderTap struct {
	// Resource identifies the resource referenced by this notification.
	//
	// The identifier may consist of multiple segments delimited by '~'. For example,
	// parseSessionReference can be used to parse the resource identifier as a
	// reference to a multiplayer session.
	Resource string `json:"resource"`

	// ChangeNumber identifies the change number of the resource to which this
	// notification applies.
	ChangeNumber uint64 `json:"changeNumber"`

	// Branch is a unique identifier for the current branch of the resource.
	Branch uuid.UUID `json:"branch"`
}
