package download

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// 003 I (FR-047, R-I1): the preflight reads the first 64 bytes of the artifact (enough for the ELF
// header) with a Range request, without downloading the file. A server that ignores Range
// answers 200 with the whole body: only the first 64 bytes are read and the connection is closed.

func prefixOf(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}

func TestRange_PartialContent(t *testing.T) {
	var gotRange, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRange, gotAuth = r.Header.Get("Range"), r.Header.Get("Authorization")
		w.Header().Set("Content-Range", "bytes 0-63/1234567")
		w.Header().Set("Content-Length", "64")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(prefixOf(64))
	}))
	defer srv.Close()

	got, err := ReadPrefix(t.Context(), nil, srv.URL, map[string]string{"Authorization": "Bearer t"}, 64)
	if err != nil {
		t.Fatal(err)
	}
	if gotRange != "bytes=0-63" || gotAuth != "Bearer t" {
		t.Errorf("request carried Range=%q Authorization=%q", gotRange, gotAuth)
	}
	if !bytes.Equal(got.Bytes, prefixOf(64)) || got.Size != 1234567 || !got.RangeSupported {
		t.Errorf("prefix = %d bytes, size %d, range supported %v", len(got.Bytes), got.Size, got.RangeSupported)
	}
}

func TestRange_ServerIgnoringRangeIsReadOnlyForTheFirstBytesThenClosed(t *testing.T) {
	const total = 256 << 20
	var written atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(total))
		w.WriteHeader(http.StatusOK) // no Range support: the whole body
		chunk := prefixOf(1 << 20)
		for written.Load() < total {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			written.Add(int64(len(chunk)))
			select {
			case <-r.Context().Done():
				return
			default:
			}
		}
	}))
	defer srv.Close()

	got, err := ReadPrefix(t.Context(), nil, srv.URL, nil, 64)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes, prefixOf(64)) {
		t.Errorf("prefix = %d bytes, want the first 64", len(got.Bytes))
	}
	if got.Size != total || got.RangeSupported {
		t.Errorf("size %d, range supported %v; want %d from Content-Length and false", got.Size, got.RangeSupported, total)
	}
	if w := written.Load(); w >= total {
		t.Errorf("the server wrote the whole %d bytes: the body was not closed after the prefix", w)
	}
}

func TestRange_ShortFileAndEmptyFile(t *testing.T) {
	short := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-9/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(prefixOf(10))
	}))
	defer short.Close()
	got, err := ReadPrefix(t.Context(), nil, short.URL, nil, 64)
	if err != nil || len(got.Bytes) != 10 || got.Size != 10 {
		t.Fatalf("short file: %+v, %v", got, err)
	}

	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes */0")
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	}))
	defer empty.Close()
	got, err = ReadPrefix(t.Context(), nil, empty.URL, nil, 64)
	if err != nil || len(got.Bytes) != 0 || got.Size != 0 {
		t.Fatalf("empty file (416): %+v, %v; want an empty prefix of size 0", got, err)
	}
}

func TestRange_StatusErrorsAreTyped(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }))
		_, err := ReadPrefix(t.Context(), nil, srv.URL, nil, 64)
		srv.Close()
		var se *StatusError
		if !errors.As(err, &se) || se.Code != code {
			t.Errorf("status %d: err = %v, want *StatusError{%d}", code, err, code)
		}
	}
}

// The credential goes only to the host it was meant for; the Range header follows the redirect
// (the signed storage URL answers the partial request).
func TestRange_RedirectDropsAuthorizationKeepsRange(t *testing.T) {
	var gotRange, gotAuth string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRange, gotAuth = r.Header.Get("Range"), r.Header.Get("Authorization")
		w.Header().Set("Content-Range", "bytes 0-63/99")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(prefixOf(64))
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(target.URL, "127.0.0.1", "localhost", 1)+"/signed?X-Amz-Signature=abc", http.StatusFound)
	}))
	defer origin.Close()

	got, err := ReadPrefix(t.Context(), nil, origin.URL, map[string]string{"Authorization": "Bearer secret-token"}, 64)
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "" {
		t.Errorf("Authorization crossed to another host: %q", gotAuth)
	}
	if gotRange != "bytes=0-63" {
		t.Errorf("Range after the redirect = %q", gotRange)
	}
	if got.Size != 99 || len(got.Bytes) != 64 {
		t.Errorf("prefix = %d bytes, size %d", len(got.Bytes), got.Size)
	}
}

func TestRange_UnreachableServerAndBadArgumentsAreErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()
	if _, err := ReadPrefix(t.Context(), nil, url, nil, 64); err == nil {
		t.Fatal("a closed server gave no error")
	}
	if _, err := ReadPrefix(t.Context(), nil, "http://127.0.0.1:1", nil, 0); err == nil {
		t.Fatal("a zero-length prefix was accepted")
	}
}
