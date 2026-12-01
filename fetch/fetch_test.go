// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package fetch_test

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rauny-brandao/jig/fetch"
)

const _body = "release asset"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func newServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /asset", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "jig" {
			http.Error(w, "missing user agent", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(_body))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestDownloadVerifiedWritesMatchingContent(t *testing.T) {
	srv := newServer(t)
	dest := filepath.Join(t.TempDir(), "nested", "asset")

	if err := fetch.New().DownloadVerified(t.Context(), srv.URL+"/asset", dest, digest(_body)); err != nil {
		t.Fatalf("DownloadVerified() error = %v", err)
	}
	data, err := os.ReadFile(dest)
	if err != nil || string(data) != _body {
		t.Fatalf("dest = %q, %v; want %q", data, err, _body)
	}
	assertOnlyFile(t, filepath.Dir(dest), "asset")
}

func TestDownloadVerifiedRejectsMismatchAndLeavesNothing(t *testing.T) {
	srv := newServer(t)
	dest := filepath.Join(t.TempDir(), "asset")

	err := fetch.New().DownloadVerified(t.Context(), srv.URL+"/asset", dest, digest("something else"))
	if !errors.Is(err, fetch.ErrChecksumMismatch) {
		t.Fatalf("DownloadVerified() error = %v, want ErrChecksumMismatch", err)
	}
	assertOnlyFile(t, filepath.Dir(dest), "")
}

func TestDownloadVerifiedRejectsMalformedChecksumBeforeDownloading(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	t.Cleanup(srv.Close)

	err := fetch.New().DownloadVerified(t.Context(), srv.URL, filepath.Join(t.TempDir(), "asset"), "not-a-sha")
	if err == nil || requests != 0 {
		t.Fatalf("error = %v, requests = %d; want error and no request", err, requests)
	}
}

func TestDownloadReportsHTTPErrors(t *testing.T) {
	srv := newServer(t)
	dest := filepath.Join(t.TempDir(), "asset")

	err := fetch.New().Download(t.Context(), srv.URL+"/missing", dest)
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("Download() error = %v, want 404", err)
	}
	assertOnlyFile(t, filepath.Dir(dest), "")
}

func TestDownloadHonoursContext(t *testing.T) {
	srv := newServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := fetch.New().Download(ctx, srv.URL+"/asset", filepath.Join(t.TempDir(), "asset"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Download() error = %v, want context.Canceled", err)
	}
}

func TestDownloadReplacesExistingFile(t *testing.T) {
	srv := newServer(t)
	dest := filepath.Join(t.TempDir(), "asset")
	if err := os.WriteFile(dest, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := fetch.New().Download(t.Context(), srv.URL+"/asset", dest); err != nil {
		t.Fatalf("Download() error = %v", err)
	}
	if data, _ := os.ReadFile(dest); string(data) != _body {
		t.Errorf("dest = %q, want %q", data, _body)
	}
}

func TestHashURL(t *testing.T) {
	srv := newServer(t)
	got, err := fetch.New().HashURL(t.Context(), srv.URL+"/asset")
	if err != nil || got != digest(_body) {
		t.Fatalf("HashURL() = %q, %v; want %q", got, err, digest(_body))
	}
}

func TestVerifySHA256(t *testing.T) {
	if err := fetch.VerifySHA256([]byte(_body), digest(_body)); err != nil {
		t.Errorf("matching digest: %v", err)
	}
	if err := fetch.VerifySHA256([]byte(_body), digest("x")); !errors.Is(err, fetch.ErrChecksumMismatch) {
		t.Errorf("mismatching digest: %v, want ErrChecksumMismatch", err)
	}
}

func TestNPMIntegrity(t *testing.T) {
	tarball := []byte("published npm tarball")
	sha512Sum := sha512.Sum512(tarball)
	matching := "sha512-" + base64.StdEncoding.EncodeToString(sha512Sum[:])
	wrongSHA512 := sha512.Sum512([]byte("wrong tarball"))
	mismatched := "sha512-" + base64.StdEncoding.EncodeToString(wrongSHA512[:])
	sha1Sum := sha1.Sum(tarball)
	matchingShasum := hex.EncodeToString(sha1Sum[:])
	wrongSHA1 := sha1.Sum([]byte("wrong shasum"))
	mismatchedShasum := hex.EncodeToString(wrongSHA1[:])

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tarball.tgz" {
			if r.Header.Get("User-Agent") != "test-agent" {
				http.Error(w, "missing user agent", http.StatusBadRequest)
				return
			}
		}

		switch r.URL.Path {
		case "/tarball.tgz":
			if r.Header.Get("Accept-Encoding") != "identity" {
				http.Error(w, "missing identity encoding", http.StatusBadRequest)
				return
			}
			if r.Header.Get("User-Agent") != "test-agent" {
				http.Error(w, "missing user agent", http.StatusBadRequest)
				return
			}
			_, _ = w.Write(tarball)
		case "/missing-tarball.tgz":
			http.NotFound(w, r)
		case "/typescript/1.2.3":
			if r.URL.EscapedPath() != "/typescript/1.2.3" {
				t.Errorf("unscoped EscapedPath = %q", r.URL.EscapedPath())
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"dist": map[string]string{"integrity": matching, "tarball": server.URL + "/tarball.tgz"}})
		case "/@scope/pkg/1.2.3":
			if r.URL.EscapedPath() != "/@scope%2Fpkg/1.2.3" {
				t.Errorf("scoped EscapedPath = %q, want /@scope%%2Fpkg/1.2.3", r.URL.EscapedPath())
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"dist": map[string]string{"integrity": matching, "tarball": server.URL + "/tarball.tgz"}})
		case "/plain/1.0.0":
			_ = json.NewEncoder(w).Encode(map[string]any{"dist": map[string]string{"tarball": server.URL + "/tarball.tgz"}})
		case "/mismatch/1.0.0":
			_ = json.NewEncoder(w).Encode(map[string]any{"dist": map[string]string{"integrity": mismatched, "tarball": server.URL + "/tarball.tgz"}})
		case "/multi/1.0.0":
			_ = json.NewEncoder(w).Encode(map[string]any{"dist": map[string]string{"integrity": "sha256-ignored " + matching, "tarball": server.URL + "/tarball.tgz"}})
		case "/shasum/1.0.0":
			_ = json.NewEncoder(w).Encode(map[string]any{"dist": map[string]string{"shasum": matchingShasum, "tarball": server.URL + "/tarball.tgz"}})
		case "/shasum-mismatch/1.0.0":
			_ = json.NewEncoder(w).Encode(map[string]any{"dist": map[string]string{"shasum": mismatchedShasum, "tarball": server.URL + "/tarball.tgz"}})
		case "/missing/1.0.0":
			http.NotFound(w, r)
		case "/bad-tarball/1.0.0":
			_ = json.NewEncoder(w).Encode(map[string]any{"dist": map[string]string{"tarball": server.URL + "/missing-tarball.tgz"}})
		case "/malformed/1.0.0":
			_, _ = w.Write([]byte("{"))
		case "/relative/1.0.0":
			_ = json.NewEncoder(w).Encode(map[string]any{"dist": map[string]string{"tarball": "/tarball.tgz"}})
		case "/ftp/1.0.0":
			_ = json.NewEncoder(w).Encode(map[string]any{"dist": map[string]string{"tarball": "ftp://example.test/tarball.tgz"}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	client := &fetch.Client{HTTP: server.Client(), UserAgent: "test-agent"}
	for _, test := range []struct {
		name    string
		pkg     string
		version string
		want    string
	}{
		{name: "unscoped", pkg: "typescript", version: "1.2.3", want: matching},
		{name: "scoped", pkg: "@scope/pkg", version: "1.2.3", want: matching},
		{name: "missing dist integrity", pkg: "plain", version: "1.0.0", want: matching},
		{name: "multi-token integrity", pkg: "multi", version: "1.0.0", want: matching},
		{name: "shasum fallback", pkg: "shasum", version: "1.0.0", want: matching},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := client.NPMIntegrity(t.Context(), server.URL, test.pkg, test.version)
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Errorf("integrity = %q, want %q", got, test.want)
			}
		})
	}

	for _, test := range []struct {
		name    string
		pkg     string
		version string
		want    string
	}{
		{name: "metadata 404", pkg: "missing", version: "1.0.0", want: "404"},
		{name: "tarball 404", pkg: "bad-tarball", version: "1.0.0", want: "404"},
		{name: "malformed metadata", pkg: "malformed", version: "1.0.0", want: "decode metadata"},
		{name: "relative tarball", pkg: "relative", version: "1.0.0", want: "not absolute"},
		{name: "invalid tarball scheme", pkg: "ftp", version: "1.0.0", want: "invalid scheme"},
		{name: "mismatched integrity", pkg: "mismatch", version: "1.0.0", want: "checksum mismatch"},
		{name: "mismatched shasum", pkg: "shasum-mismatch", version: "1.0.0", want: "checksum mismatch"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := client.NPMIntegrity(t.Context(), server.URL, test.pkg, test.version)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("NPMIntegrity() error = %v, want substring %q", err, test.want)
			}
		})
	}
}

func TestDownloadReturnsStatusError(t *testing.T) {
	for _, statusCode := range []int{http.StatusNotFound, http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(statusCode), func(t *testing.T) {
			wantStatus := fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(statusCode)
			}))
			t.Cleanup(srv.Close)

			err := fetch.New().Download(t.Context(), srv.URL+"/asset", filepath.Join(t.TempDir(), "asset"))
			var statusErr *fetch.StatusError
			if !errors.As(err, &statusErr) {
				t.Fatalf("Download() error = %T %v, want *fetch.StatusError", err, err)
			}
			if statusErr.URL != srv.URL+"/asset" || statusErr.StatusCode != statusCode || statusErr.Status != wantStatus {
				t.Errorf("StatusError = %+v, want URL=%q StatusCode=%d Status=%q", statusErr, srv.URL+"/asset", statusCode, wantStatus)
			}
			if got, want := statusErr.Error(), "download "+srv.URL+"/asset: unexpected status "+wantStatus; got != want {
				t.Errorf("StatusError.Error() = %q, want %q", got, want)
			}
		})
	}
}

func TestNPMIntegrityRejectsHTTPTarballForHTTPSRegistry(t *testing.T) {
	client := &fetch.Client{HTTP: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"dist":{"tarball":"http://example.test/tarball.tgz"}}`
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}}

	_, err := client.NPMIntegrity(t.Context(), "https://registry.example.test", "pkg", "1.0.0")
	if err == nil || !strings.Contains(err.Error(), "HTTPS registry HTTP tarball") {
		t.Fatalf("NPMIntegrity() error = %v, want HTTPS HTTP tarball rejection", err)
	}
}

func TestNPMIntegrityPreventsHTTPSDowngradeRedirect(t *testing.T) {
	client := &fetch.Client{HTTP: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Scheme == "https" {
			body := `{"dist":{"tarball":"https://cdn.example.test/tarball.tgz"}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		}
		return nil, errors.New("unexpected plain HTTP request")
	})}}

	// The tarball URL itself is HTTPS, so replace the transport with a redirect
	// response before the second request.
	client.HTTP.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "registry.example.test" {
			body := `{"dist":{"tarball":"https://cdn.example.test/tarball.tgz"}}`
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusFound,
			Status:     "302 Found",
			Header:     http.Header{"Location": []string{"http://cdn.example.test/tarball.tgz"}},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}, nil
	})

	_, err := client.NPMIntegrity(t.Context(), "https://registry.example.test", "pkg", "1.0.0")
	if err == nil || !strings.Contains(err.Error(), "HTTP") {
		t.Fatalf("NPMIntegrity() error = %v, want downgrade redirect rejection", err)
	}
}

func TestNPMIntegrityHonoursContext(t *testing.T) {
	client := fetch.New()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := client.NPMIntegrity(ctx, "https://registry.example.test", "pkg", "1.0.0")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("NPMIntegrity() error = %v, want context.Canceled", err)
	}
}

// assertOnlyFile checks that dir contains exactly the named file, or nothing
// when name is empty, so no temporary download is left behind.
func assertOnlyFile(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if name == "" && len(names) != 0 || name != "" && (len(names) != 1 || names[0] != name) {
		t.Errorf("%s contains %v, want only %q", dir, names, name)
	}
}
