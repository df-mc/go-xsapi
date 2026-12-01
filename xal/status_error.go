package xal

import (
	"bytes"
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
	// XErr is the numeric Xbox error code from the 'X-Err' response header, or 0 if absent.
	XErr uint32
	// Body is the start of the response body, at most maxStatusErrorBody bytes.
	Body []byte
}

// maxStatusErrorBody bounds how much of an error response body is kept.
const maxStatusErrorBody = 1 << 10

func (e *StatusError) Error() string {
	if e == nil {
		return "<nil>"
	}
	s := fmt.Sprintf("%s %s: %s", e.Method, e.URL, e.Status)
	if e.XErr != 0 {
		s += fmt.Sprintf(" (X-Err %#X)", e.XErr)
	}
	if body := bytes.TrimSpace(e.Body); len(body) > 0 {
		s += fmt.Sprintf(": %q", body)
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
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxStatusErrorBody))
		if len(body) > 0 {
			err.Body = body
		}
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
	}
	return err
}
