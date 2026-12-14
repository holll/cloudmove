package drive

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type mockTransport func(*http.Request) (*http.Response, error)

func (f mockTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestFetch(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		size       int64
		ok         bool
	}{{"stream", strings.Repeat("a", 340000), 340000, true}, {"zero", "", 0, true}, {"short", "abc", 4, false}, {"excess", "abc", 2, false}, {"network", "", 1, false}, {"partial", "a", 1, false}} {
		t.Run(tc.name, func(t *testing.T) {
			var bytes int64
			var calls int
			ctx := WithProgress(t.Context(), tc.size, func(n int64) {
				if n <= bytes || n > tc.size {
					t.Fatal(n)
				}
				bytes = n
				calls++
			})
			req, _ := http.NewRequest("GET", "https://example.invalid/?signature=PRIVATE", nil)
			req.Header.Set("X-Ticket", "PRIVATE")
			c := &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("X-Ticket") != "PRIVATE" || r.Header.Get("Accept-Encoding") != "identity" {
					t.Fatal("headers")
				}
				if tc.name == "network" {
					return nil, errors.New("PRIVATE")
				}
				status := 200
				if tc.name == "partial" {
					status = 206
				}
				return &http.Response{StatusCode: status, ContentLength: -1, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			dest := filepath.Join(t.TempDir(), "file")
			err := Fetch(ctx, req, c, dest)
			if (err == nil) != tc.ok || err != nil && strings.Contains(err.Error(), "PRIVATE") {
				t.Fatal(err)
			}
			got, e := os.ReadFile(dest)
			if tc.ok {
				if e != nil || string(got) != tc.body || bytes != tc.size || tc.size > 0 && calls < 2 {
					t.Fatal(e, bytes, calls)
				}
				if Fetch(ctx, req, c, dest) == nil {
					t.Fatal("overwrote existing file")
				}
			} else if !errors.Is(e, os.ErrNotExist) {
				t.Fatal("left partial")
			}
		})
	}
}
