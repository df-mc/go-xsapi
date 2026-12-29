package mpsd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/df-mc/go-xsapi/v2/internal"
	"github.com/google/uuid"
)

// PublishConfig describes a configuration for publishing a multiplayer session
// in the directory. It can be passed to [Client.Publish] to customize the session's
// initial contents.
type PublishConfig struct {
	// CustomProperties holds mutable properties to be associated with the multiplayer session
	// when publishing.
	//
	// The format and semantics of this field are defined by the title. It is
	// commonly used to expose session metadata such as display names or
	// server details.
	CustomProperties json.RawMessage
	// CustomConstants holds immutable constants to be associated with the multiplayer session
	// when publishing. Once published, it cannot be changed during for the lifetime of the session.
	//
	// The format and semantics of this field are defined by the title.
	CustomConstants json.RawMessage

	// CustomMemberProperties holds mutable properties associated with the host.
	// Unlike [JoinConfig.CustomMemberConstants], these can be updated at any time
	// during the session via [Session.SetMemberCustomProperties].
	//
	// The format and semantics of this field are defined by the title.
	CustomMemberProperties json.RawMessage
	// CustomMemberConstants holds immutable constants associated with the host.
	// These are set when publishing and cannot be changed for the lifetime of the ownership.
	//
	// The format and semantics of this field are defined by the title.
	CustomMemberConstants json.RawMessage

	// JoinRestriction and ReadRestriction specify who may join or read an open session.
	// If JoinRestriction or ReadRestriction are empty, it will default to [SessionRestrictionFollowed].
	JoinRestriction, ReadRestriction string
}

// Publish publishes a new multiplayer session in the directory using the
// provided [SessionReference]. The provided [PublishConfig] is applied to the
// session's initial contents.
//
// If [SessionReference.Name] is empty, a randomly-generated GUID will be used.
// Make sure to call [Session.Close] to close the session when it is no longer needed.
func (c *Client) Publish(ctx context.Context, ref SessionReference, config PublishConfig, opts ...internal.RequestOption) (*Session, error) {
	if ref.Name == "" {
		ref.Name = strings.ToUpper(uuid.NewString())
	}
	if config.JoinRestriction == "" {
		config.JoinRestriction = SessionRestrictionFollowed
	}
	if config.ReadRestriction == "" {
		config.ReadRestriction = SessionRestrictionFollowed
	}
	connectionID, err := c.subscribe(ctx)
	if err != nil {
		return nil, err
	}

	d := SessionDescription{
		Properties: &SessionProperties{
			System: &SessionPropertiesSystem{
				JoinRestriction: config.JoinRestriction,
				ReadRestriction: config.ReadRestriction,
			},
			Custom: config.CustomProperties,
		},
		Members: map[string]*MemberDescription{
			"me": {
				Constants: &MemberConstants{
					System: &MemberConstantsSystem{
						Initialize: true,
						XUID:       c.userInfo.XUID,
					},
					Custom: config.CustomMemberConstants,
				},
				Properties: &MemberProperties{
					System: &MemberPropertiesSystem{
						Active:     true,
						Connection: connectionID,
						Subscription: &MemberPropertiesSystemSubscription{
							ID:          strings.ToUpper(uuid.NewString()),
							ChangeTypes: []string{ChangeTypeEverything},
						},
					},
					Custom: config.CustomMemberProperties,
				},
			},
		},
	}
	if config.CustomConstants != nil {
		d.Constants = &SessionConstants{
			Custom: config.CustomConstants,
		}
	}

	// Newly create a multiplayer session.
	// This request call will fail if the session already exists.
	req, err := internal.WithJSONBody(ctx, http.MethodPut, ref.URL().String(), d, append(opts,
		internal.RequestHeader("Content-Type", "application/json"),
		internal.RequestHeader("If-None-Match", "*"),
		internal.ContractVersion(contractVersion),
	))
	if err != nil {
		return nil, fmt.Errorf("make request: %w", err)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusCreated:
		return c.createSession(ctx, ref, connectionID, resp)
	default:
		return nil, internal.UnexpectedStatusCode(resp)
	}
}

// createSession creates a multiplayer session on the directory using the URL.
// The URL may be a session reference or the handle referencing the session to join.
// When joining an existing multiplayer session, the session reference may be
// nil or unavailable in the context. In that case, the session reference will
// be automatically derived from the Content-Location header in the first request call.
// The connectionID is the one the local member was written with.
// The initial response will be used to decode the initial contents of the remote session.
// The caller should close the response body after calling this method.
func (c *Client) createSession(ctx context.Context, ref SessionReference, connectionID uuid.UUID, resp *http.Response) (*Session, error) {
	var d SessionDescription
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		return nil, fmt.Errorf("decode initial contents: %w", err)
	}
	s := &Session{
		client: c,

		h:      NopHandler{}, // fast-path without locking
		cache:  d,
		etag:   resp.Header.Get("ETag"),
		ref:    ref,
		closed: make(chan struct{}),
	}
	s.log = c.log.With(
		slog.Group("session",
			slog.String("scid", s.ref.ServiceConfigID.String()),
			slog.String("templateName", s.ref.TemplateName),
			slog.String("name", s.ref.Name),
		),
	)

	if err := c.publishActivity(ctx, s, connectionID); err != nil {
		err = fmt.Errorf("write activity handle: %w", err)
		if err2 := s.Close(); err2 != nil {
			err = errors.Join(err, fmt.Errorf("close session: %w", err2))
		}
		return nil, err
	}

	// Bind the session before reconciliation so concurrent RTA reconnect
	// handlers can refresh this session with the latest connection ID.
	c.sessionsMu.Lock()
	c.sessions[s.ref.URL().String()] = s
	c.sessionsMu.Unlock()

	if err := c.reconcileSessionConnection(ctx, s); err != nil {
		err = fmt.Errorf("update session %s connection ID: %w", s.Reference().URL(), err)
		if err2 := s.Close(); err2 != nil {
			err = errors.Join(err, fmt.Errorf("close session: %w", err2))
			s.closeMu.Lock()
			s.closeLocked()
			s.closeMu.Unlock()
		}
		return nil, err
	}

	return s, nil
}

// renewTimeout bounds the renewal and retry of a refused activity, as the caller's
// context may have no deadline.
const renewTimeout = time.Minute

// renewPause spaces out renewals that do not help, as a refusal can have another
// cause, such as a missing privilege.
const renewPause = time.Minute

// publishActivity writes the activity handle for s, whose member has connectionID.
// MPSD refuses it when that ID is dead, which can happen while the RTA socket
// still answers, so one refusal renews the ID unless another call already has.
func (c *Client) publishActivity(ctx context.Context, s *Session, connectionID uuid.UUID) error {
	err := s.writeActivity(ctx)
	if !refused(err) {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, renewTimeout)
	defer cancel()
	select {
	case c.renewSlot <- struct{}{}:
		defer func() { <-c.renewSlot }()
	case <-ctx.Done():
		return errors.Join(err, fmt.Errorf("wait for another renewal: %w", ctx.Err()))
	}
	renew := c.subscriptionData.Load().ConnectionID == connectionID
	if renew {
		if time.Since(c.uselessRenewal) < renewPause {
			return err
		}
		s.log.Warn("activity refused; renewing the RTA connection ID", "err", err)
		if renewErr := c.renewConnection(ctx); renewErr != nil {
			return errors.Join(err, fmt.Errorf("renew connection ID: %w", renewErr))
		}
	}
	if moveErr := retryMove(ctx, s, func() error { return c.reconcileSessionConnection(ctx, s) }); moveErr != nil {
		return errors.Join(err, fmt.Errorf("move to renewed connection ID: %w", moveErr))
	}
	err = s.writeActivity(ctx)
	if renew && refused(err) {
		c.uselessRenewal = time.Now()
	}
	return err
}

// refused reports whether MPSD answered 403.
func refused(err error) bool {
	var status *internal.StatusError
	return errors.As(err, &status) && status.StatusCode == http.StatusForbidden
}

// reconcileSessionConnection updates s to use the Client's current RTA
// connection ID while ordered against subscription reconnect refreshes.
func (c *Client) reconcileSessionConnection(ctx context.Context, s *Session) error {
	if _, err := c.subscribe(ctx); err != nil {
		return err
	}

	c.reconcileMu.Lock()
	defer c.reconcileMu.Unlock()

	data := c.subscriptionData.Load()
	if data == nil || data.ConnectionID == uuid.Nil {
		return errors.New("mpsd: missing RTA connection ID")
	}
	return reconcileSessionConnection(ctx, s, data.ConnectionID)
}

// reconcileSessionConnection updates s to advertise connectionID for the local
// member, marking the Session deleted if MPSD reports it was removed.
func reconcileSessionConnection(ctx context.Context, s *Session, connectionID uuid.UUID) error {
	if sessionConnectionCurrent(s, connectionID) {
		return nil
	}
	deleted, err := s.update(ctx, SessionDescription{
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
	}, nil)
	if err != nil {
		return err
	}
	if deleted {
		s.markDeleted()
		return errors.New("session was deleted while updating connection ID")
	}
	return nil
}

// sessionConnectionCurrent reports whether s already advertises connectionID for
// the local active member.
func sessionConnectionCurrent(s *Session, connectionID uuid.UUID) bool {
	member, ok := s.Member("me")
	if !ok || member.Properties == nil || member.Properties.System == nil {
		return false
	}
	system := member.Properties.System
	return system.Active && system.Connection == connectionID
}

// handleSessionClosure handles closure of a multiplayer session.
// It releases this Session from the client so it can no longer receive RTA
// notifications, without unregistering a newer Session at the same reference.
func (c *Client) handleSessionClose(s *Session) {
	c.sessionsMu.Lock()
	key := s.ref.URL().String()
	if c.sessions[key] == s {
		delete(c.sessions, key)
	}
	c.sessionsMu.Unlock()
}
