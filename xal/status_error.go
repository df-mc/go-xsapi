package xal

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

// StatusError reports an unexpected HTTP response status from an Xbox Live
// authentication request.
type StatusError struct {
	Method     string
	URL        string
	Status     string
	StatusCode int
	// XErr is the numeric Xbox error code from the 'X-Err' response header, or from
	// the body's XErr field when XSTS sends it only there; 0 if absent.
	XErr uint32
	// Body is the first 1 KiB of the response body. Error omits it because
	// Sisu error bodies can carry tokens.
	Body []byte
}

const (
	maxStatusErrorBody = 1 << 10  // kept in StatusError.Body
	maxStatusErrorRead = 64 << 10 // read only without X-Err, to find the body's XErr past that preview
)

func (e *StatusError) Error() string {
	if e == nil {
		return "<nil>"
	}
	s := fmt.Sprintf("%s %s: %s", e.Method, e.URL, e.Status)
	if e.XErr != 0 {
		s += fmt.Sprintf(" (X-Err 0x%08X)", e.XErr)
	}
	return s
}

// UnexpectedStatus returns a StatusError for resp. It peeks at the start of
// the body and leaves resp.Body readable from the beginning.
func UnexpectedStatus(resp *http.Response) *StatusError {
	err := &StatusError{
		Status:     resp.Status,
		StatusCode: resp.StatusCode,
	}
	if resp.Request != nil {
		err.Method = resp.Request.Method
		if resp.Request.URL != nil {
			err.URL = resp.Request.URL.String()
		}
	}
	if n, parseErr := strconv.ParseUint(resp.Header.Get("X-Err"), 10, 32); parseErr == nil {
		err.XErr = uint32(n)
	}
	if resp.Body != nil {
		limit := int64(maxStatusErrorRead)
		if err.XErr != 0 {
			limit = maxStatusErrorBody
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
		if len(body) > 0 {
			err.Body = bytes.Clone(body[:min(len(body), maxStatusErrorBody)])
		}
		if err.XErr == 0 {
			var reason struct{ XErr uint32 }
			if json.Unmarshal(body, &reason) == nil {
				err.XErr = reason.XErr
			}
		}
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
	}
	return err
}
