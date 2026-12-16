// Package respbody reads HTTP response bodies on behalf of the shared
// transports, without taking them away from the caller.
package respbody

import (
	"bytes"
	"io"
	"net/http"
)

// MaxPeek bounds how much of a response body Peek reads.
const MaxPeek = 1 << 20

// Peek reads up to MaxPeek bytes of resp's body and puts them back, so the
// caller can still read the whole body. On a read error it returns what was
// read and the error.
func Peek(resp *http.Response) ([]byte, error) {
	if resp == nil || resp.Body == nil || resp.Body == http.NoBody {
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxPeek))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
	return body, err
}

// Drain discards and closes resp's body so the underlying connection can be
// returned to the pool.
func Drain(resp *http.Response) {
	if resp != nil && resp.Body != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
}
