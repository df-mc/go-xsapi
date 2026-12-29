package rta

import (
	"encoding/json"
	"fmt"

	"github.com/coder/websocket"
)

type response struct {
	conn     *websocket.Conn // socket that answered
	sequence uint32
	status   int32
	payload  []json.RawMessage
}

type expectedCall struct {
	conn *websocket.Conn
	ch   chan<- *response
}

const (
	typeSubscribe uint32 = iota + 1
	typeUnsubscribe
	typeEvent
	typeResync
)

const (
	operationSubscribe uint8 = iota
	operationUnsubscribe
	operationCapacity // The maximum value for operation.
)

func typeToOperation(typ uint32) uint8 {
	switch typ {
	case typeSubscribe:
		return operationSubscribe
	case typeUnsubscribe:
		return operationUnsubscribe
	default:
		panic("unreachable")
	}
}

func operationToType(op uint8) uint32 {
	switch op {
	case operationSubscribe:
		return typeSubscribe
	case operationUnsubscribe:
		return typeUnsubscribe
	default:
		panic("unreachable")
	}
}

func (c *Conn) expect(conn *websocket.Conn, op uint8, sequence uint32) <-chan *response {
	ch := make(chan *response, 1)
	c.expectedMu.Lock()
	c.expected[op][sequence] = expectedCall{conn: conn, ch: ch}
	c.expectedMu.Unlock()
	return ch
}

func (c *Conn) release(op uint8, sequence uint32) {
	c.expectedMu.Lock()
	delete(c.expected[op], sequence)
	c.expectedMu.Unlock()
}

type UnexpectedStatusError struct {
	Code    int32
	Message string
}

func (e *UnexpectedStatusError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("rta: code: %d: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("rta: code: %d", e.Code)
}

const (
	StatusOK int32 = iota
	StatusUnknownResource
	StatusSubscriptionLimitReached
	StatusNoResourceData
	StatusThrottled          = 1001
	StatusServiceUnavailable = 1002
)
