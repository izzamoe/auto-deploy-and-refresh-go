package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Prefix is the start of a remote file read without downloading all of it (003 I, R-I1).
type Prefix struct {
	// Bytes is up to n bytes from the start of the file (fewer when the file is shorter).
	Bytes []byte
	// Size is the length of the whole file when the server said so (Content-Range total for a
	// partial answer, Content-Length for a full one); -1 when it did not.
	Size int64
	// RangeSupported is true when the server answered the Range request with 206.
	RangeSupported bool
}

// ReadPrefix reads the first n bytes of url. It asks for them with a Range request; a server
// that ignores Range answers 200 with the whole body, of which only n bytes are read before the
// body is closed (so the rest is not transferred beyond what is already in flight). One attempt,
// no retries: a preflight is a quick look. headers (e.g. Authorization) are set on the request;
// Authorization is dropped on a redirect to another host like in a download, while Range follows.
// A non-2xx answer is a *StatusError, except 416 (an empty file cannot satisfy a range), which
// is an empty prefix of size 0.
func ReadPrefix(ctx context.Context, c *http.Client, url string, headers map[string]string, n int) (*Prefix, error) {
	if n <= 0 {
		return nil, errors.New("download: prefix length must be positive")
	}
	if c == nil {
		c = NewDownloadClient("")
	}
	hc := *c // shallow copy: the transport is shared, the redirect policy is ours
	hc.CheckRedirect = checkRedirect

	h := make(map[string]string, len(headers)+1)
	for k, v := range headers {
		h[k] = v
	}
	h["Range"] = fmt.Sprintf("bytes=0-%d", n-1)

	resp, err := getOnce(ctx, &hc, url, h)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() // closing before the end of a 200 body drops the connection

	switch resp.StatusCode {
	case http.StatusPartialContent:
		out := &Prefix{Size: totalOfContentRange(resp.Header.Get("Content-Range")), RangeSupported: true}
		out.Bytes, err = readUpTo(resp.Body, n)
		return out, err
	case http.StatusOK:
		out := &Prefix{Size: -1}
		if resp.ContentLength >= 0 {
			out.Size = resp.ContentLength
		}
		out.Bytes, err = readUpTo(resp.Body, n)
		return out, err
	case http.StatusRequestedRangeNotSatisfiable:
		// "bytes */0": the file is empty. Any other total is a range past the end, which cannot
		// happen for bytes=0-n.
		if total := totalOfContentRange(resp.Header.Get("Content-Range")); total == 0 {
			return &Prefix{Bytes: []byte{}, Size: 0, RangeSupported: true}, nil
		}
	}
	return nil, &StatusError{Code: resp.StatusCode}
}

func readUpTo(r io.Reader, n int) ([]byte, error) {
	buf, err := io.ReadAll(io.LimitReader(r, int64(n)))
	if err != nil {
		return nil, err
	}
	return buf, nil
}

// totalOfContentRange is the total length in "bytes 0-63/1234" or "bytes */0"; -1 when it is
// missing, unknown ("*") or malformed.
func totalOfContentRange(v string) int64 {
	_, total, ok := strings.Cut(strings.TrimSpace(v), "/")
	if !ok || total == "*" {
		return -1
	}
	n, err := strconv.ParseInt(total, 10, 64)
	if err != nil || n < 0 {
		return -1
	}
	return n
}
