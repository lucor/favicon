package favicon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// newTLSServer pairs a local TLS server with a copy of the production client
// that uses the server's trusted transport.
func newTLSServer(t *testing.T, handler http.Handler) (*httptest.Server, *http.Client) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)

	client := *requestClient
	client.Transport = server.Client().Transport
	return server, &client
}

func pngData(t *testing.T, size int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, size, size))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestDownloadDiscoversRelativeIconAndRedirectURL checks relative resolution across page and icon redirects.
func TestDownloadDiscoversRelativeIconAndRedirectURL(t *testing.T) {
	icon := pngData(t, 16)
	server, client := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/dir/page", http.StatusFound)
		case "/dir/page":
			if r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Modified-Since") != "" {
				t.Error("discovery forwarded an unrelated validator")
			}
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><head><link rel="apple-touch-icon" href="icons/icon.png"></head></html>`))
		case "/dir/icons/icon.png":
			http.Redirect(w, r, "/final.png", http.StatusFound)
		case "/final.png":
			_, _ = w.Write(icon)
		default:
			http.NotFound(w, r)
		}
	}))

	u, _ := url.Parse(server.URL + "/start")
	result, err := download(context.Background(), client, u, Options{ETag: `"page"`})
	if err != nil {
		t.Fatal(err)
	}
	if result.URL != server.URL+"/final.png" || result.Icon.Format != "png" {
		t.Fatalf("result = %+v", result)
	}
}

// TestDownloadFallbackAndSelection checks fallback URLs and candidate ranking.
func TestDownloadFallbackAndSelection(t *testing.T) {
	icon := pngData(t, 3)
	for _, tc := range []struct{ name, html, want string }{
		{"fallback", `<html><head></head></html>`, "/favicon.ico"},
		{"reject unsupported discovered scheme", `<head><link rel="icon" href="file:///etc/passwd"></head>`, "/favicon.ico"},
		{"png before larger other", `<head><link rel="icon" href="large.ico" sizes="512x512"><link rel="icon" href="small.png" type="image/png" sizes="16x16"></head>`, "/small.png"},
		{"largest png", `<head><link rel="icon" href="small.png" sizes="16x16"><link rel="icon" href="large.png" sizes="64x64"></head>`, "/large.png"},
	} {
		// Each case serves its page and only the expected icon.
		t.Run(tc.name, func(t *testing.T) {
			server, client := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/" {
					_, _ = w.Write([]byte(tc.html))
					return
				}
				if r.URL.Path == tc.want {
					_, _ = w.Write(icon)
					return
				}
				http.NotFound(w, r)
			}))

			u, _ := url.Parse(server.URL)
			result, err := download(context.Background(), client, u, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(result.URL, tc.want) {
				t.Fatalf("URL = %q, want suffix %q", result.URL, tc.want)
			}
		})
	}
}

// TestDownloadDiagnosticLogging checks that discovery emits diagnostic events.
func TestDownloadDiagnosticLogging(t *testing.T) {
	icon := pngData(t, 2)
	server, client := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			_, _ = w.Write([]byte(`<head><link rel="icon" href="/icon.png"></head>`))
			return
		}
		_, _ = w.Write(icon)
	}))

	u, _ := url.Parse(server.URL)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if _, err := download(context.Background(), client, u, Options{}.WithLogger(logger)); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"discovering favicon from HTML", "HTTP request", "favicon selected"} {
		if !strings.Contains(logs.String(), event) {
			t.Errorf("missing log event %q", event)
		}
	}
}

// TestUserAgent checks the default and custom User-Agent headers.
func TestUserAgent(t *testing.T) {
	for _, tc := range []struct{ input, want string }{{"custom-agent", "custom-agent"}, {"", defaultUserAgent}} {
		server, client := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.UserAgent(); got != tc.want {
				t.Errorf("User-Agent = %q, want %q", got, tc.want)
			}
			_, _ = w.Write(pngData(t, 1))
		}))
		_, err := downloadURL(context.Background(), client, server.URL, Options{UserAgent: tc.input})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestConditionalRequests checks conditional headers and cache validation results.
func TestConditionalRequests(t *testing.T) {
	const modified = "Tue, 06 Oct 2026 12:00:00 GMT"
	for _, tc := range []struct {
		name               string
		status             int
		etag, lastModified string
		responseETag       string
		responseDate       string
		wantErr            bool
	}{
		{name: "etag not changed", status: http.StatusNotModified, etag: `"v1"`},
		{name: "last modified not changed", status: http.StatusNotModified, lastModified: modified},
		{name: "updated validators", status: http.StatusOK, etag: `"old"`, lastModified: modified, responseETag: `"new"`, responseDate: modified},
		{name: "unsolicited 304", status: http.StatusNotModified, wantErr: true},
		{name: "unexpected", status: http.StatusForbidden, etag: `"v1"`, wantErr: true},
	} {
		// Each case serves a response for the given cache validators.
		t.Run(tc.name, func(t *testing.T) {
			server, client := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("If-None-Match") != tc.etag || r.Header.Get("If-Modified-Since") != tc.lastModified {
					t.Errorf("validators = %v", r.Header)
				}
				w.Header().Set("ETag", tc.responseETag)
				w.Header().Set("Last-Modified", tc.responseDate)
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					_, _ = w.Write(pngData(t, 1))
				}
			}))

			result, err := downloadURL(context.Background(), client, server.URL, Options{ETag: tc.etag, LastModified: tc.lastModified})
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if tc.status == http.StatusOK {
				if err != nil || result.NotModified || result.ETag != tc.responseETag || result.LastModified != tc.responseDate || result.Icon.Raster == nil {
					t.Fatalf("updated result=%+v err=%v", result, err)
				}
				return
			}
			if err != nil || !result.NotModified {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if result.ETag != tc.etag || result.LastModified != tc.lastModified {
				t.Fatalf("validators not retained: %+v", result)
			}
		})
	}
}

func TestDecodeFormats(t *testing.T) {
	var jpegBuf, gifBuf bytes.Buffer
	if err := jpeg.Encode(&jpegBuf, image.NewRGBA(image.Rect(0, 0, 1, 1)), nil); err != nil {
		t.Fatal(err)
	}
	if err := gif.Encode(&gifBuf, image.NewRGBA(image.Rect(0, 0, 1, 1)), nil); err != nil {
		t.Fatal(err)
	}
	webp, err := base64.StdEncoding.DecodeString("UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEADsD+JaQAA3AAAAAA")
	if err != nil {
		t.Fatal(err)
	}
	pngIcon := pngData(t, 1)
	ico := make([]byte, 22+len(pngIcon))
	binary.LittleEndian.PutUint16(ico[2:4], 1)
	binary.LittleEndian.PutUint16(ico[4:6], 1)
	ico[6], ico[7] = 1, 1
	binary.LittleEndian.PutUint16(ico[10:12], 1)
	binary.LittleEndian.PutUint16(ico[12:14], 32)
	binary.LittleEndian.PutUint32(ico[14:18], uint32(len(pngIcon)))
	binary.LittleEndian.PutUint32(ico[18:22], 22)
	copy(ico[22:], pngIcon)
	for name, data := range map[string][]byte{"png": pngData(t, 1), "jpeg": jpegBuf.Bytes(), "gif": gifBuf.Bytes(), "webp": webp, "ico": ico} {
		t.Run(name, func(t *testing.T) {
			icon, err := Decode(data)
			if err != nil {
				t.Fatal(err)
			}
			if icon.Raster == nil || icon.Format != name {
				t.Fatalf("icon=%+v", icon)
			}
		})
	}
}

// TestDecodeWideBitmapICOKeepsTransparency exercises the registered ICO decoder
// when the directory encodes a width of 256 as zero.
func TestDecodeWideBitmapICOKeepsTransparency(t *testing.T) {
	const width, height = 256, 2
	const directorySize, bitmapHeaderSize = 22, 40
	const pixelStride, maskStride = width * 4, width / 8
	data := make([]byte, directorySize+bitmapHeaderSize+(pixelStride+maskStride)*height)
	order := binary.LittleEndian
	order.PutUint16(data[2:4], 1) // ICO image type.
	order.PutUint16(data[4:6], 1) // One directory entry.
	data[7] = height
	order.PutUint16(data[10:12], 1)
	order.PutUint16(data[12:14], 32)
	order.PutUint32(data[14:18], uint32(len(data)-directorySize))
	order.PutUint32(data[18:22], directorySize)

	bitmap := data[directorySize:]
	order.PutUint32(bitmap[0:4], bitmapHeaderSize)
	order.PutUint32(bitmap[4:8], width)
	order.PutUint32(bitmap[8:12], height*2) // The stored height includes the AND mask.
	order.PutUint16(bitmap[12:14], 1)
	order.PutUint16(bitmap[14:16], 32)
	bitmap[bitmapHeaderSize+pixelStride*height-1] = 0xff // Top-right pixel in the bottom-up bitmap.

	icon, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if icon.Format != "ico" || icon.Size != image.Pt(width, height) {
		t.Fatalf("got %s image of size %v, want ico of size %dx%d", icon.Format, icon.Size, width, height)
	}
	_, _, _, topAlpha := icon.Raster.At(width-1, 0).RGBA()
	_, _, _, bottomAlpha := icon.Raster.At(width-1, height-1).RGBA()
	if topAlpha != 0xffff || bottomAlpha != 0 {
		t.Fatalf("got top and bottom alpha %#x and %#x, want %#x and 0", topAlpha, bottomAlpha, 0xffff)
	}
}

func TestDecodeSVGValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		data    string
		wantSVG bool
	}{
		{"svg", `<svg xmlns="http://www.w3.org/2000/svg"><path/></svg>`, true},
		{"xml declaration", `<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"/>`, true},
		{"unrelated xml", `<?xml version="1.0"?><feed/>`, false},
		{"unrelated namespace", `<other:svg xmlns:other="urn:example"/>`, false},
		{"second root", `<svg/><other/>`, false},
		{"text after root", `<svg/>unexpected`, false},
		{"directive after root", `<svg/><!DOCTYPE other>`, false},
		{"malformed", `<svg><path></svg>`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			icon, err := Decode([]byte(tc.data))
			if tc.wantSVG {
				if err != nil || !bytes.Equal(icon.SVG, []byte(tc.data)) {
					t.Fatalf("icon=%+v err=%v", icon, err)
				}
			} else if err == nil {
				t.Fatal("expected invalid data error")
			}
		})
	}
}

// TestRejectURLAndRedirectSchemes checks that requests and redirects require HTTPS.
func TestRejectURLAndRedirectSchemes(t *testing.T) {
	page := &url.URL{
		Scheme: "http",
		Host:   "example.test",
	}
	if _, err := Download(t.Context(), page, Options{}); err == nil || !strings.Contains(err.Error(), "URL must use HTTPS") {
		t.Fatalf("Download: got %v, want initial HTTP URL rejection", err)
	}
	for _, raw := range []string{"ftp://example.com/icon", "http://example.com/icon", "http:///missing", "://broken"} {
		if _, err := DownloadURL(context.Background(), raw, Options{}); err == nil {
			t.Errorf("DownloadURL(%q) succeeded", raw)
		}
	}
	server, client := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "file:///tmp/x")
		w.WriteHeader(http.StatusFound)
	}))

	if _, err := downloadURL(context.Background(), client, server.URL, Options{}); err == nil || !strings.Contains(err.Error(), "invalid redirect URL") {
		t.Fatalf("unsafe redirect: got %v, want redirect rejection", err)
	}
}

// TestRedirectChains checks each download stage after an allowed HTTPS hop.
func TestRedirectChains(t *testing.T) {
	icon := pngData(t, 1)
	// insecure catches downgrades even when discovery later tries a fallback.
	insecure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("received plaintext request")
		_, _ = w.Write(icon)
	}))
	defer insecure.Close()
	// serve directs page and icon requests through the same redirect chain.
	serve := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/page":
			_, _ = w.Write([]byte(`<head><link rel="icon" href="/start"></head>`))
		case "/start":
			http.Redirect(w, r, "/next", http.StatusFound)
		case "/next":
			http.Redirect(w, r, insecure.URL, http.StatusFound)
		case "/valid":
			http.Redirect(w, r, "/icon", http.StatusFound)
		case "/icon":
			_, _ = w.Write(icon)
		default:
			http.NotFound(w, r)
		}
	}
	server, client := newTLSServer(t, http.HandlerFunc(serve))

	for _, path := range []string{"/start", "/page"} {
		page, err := url.Parse(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := download(t.Context(), client, page, Options{}); err == nil || !strings.Contains(err.Error(), "invalid redirect URL") {
			t.Errorf("Download(%s): got %v, want redirect rejection", path, err)
		}
	}
	if _, err := downloadURL(t.Context(), client, server.URL+"/start", Options{}); err == nil || !strings.Contains(err.Error(), "invalid redirect URL") {
		t.Errorf("DownloadURL: got %v, want redirect rejection", err)
	}
	result, err := downloadURL(t.Context(), client, server.URL+"/valid", Options{})
	if err != nil || result.URL != server.URL+"/icon" || result.Icon.Format != "png" {
		t.Errorf("HTTPS redirect: URL=%q format=%q err=%v", result.URL, result.Icon.Format, err)
	}
}

// TestRedirectLimit checks how many HTTPS redirects a download can follow.
func TestRedirectLimit(t *testing.T) {
	if requestClient.Timeout != 5*time.Second {
		t.Fatal("default timeout changed")
	}
	icon := pngData(t, 1)
	// countDown sends one redirect per remaining step before serving the icon.
	countDown := func(w http.ResponseWriter, r *http.Request) {
		remaining, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
		if err != nil || remaining < 0 {
			http.NotFound(w, r)
			return
		}
		if remaining == 0 {
			_, _ = w.Write(icon)
			return
		}
		http.Redirect(w, r, "/"+strconv.Itoa(remaining-1), http.StatusFound)
	}
	server, client := newTLSServer(t, http.HandlerFunc(countDown))
	result, err := downloadURL(t.Context(), client, server.URL+"/9", Options{})
	if err != nil || result.URL != server.URL+"/0" || result.Icon.Format != "png" {
		t.Fatalf("ninth redirect: URL=%q format=%q err=%v", result.URL, result.Icon.Format, err)
	}
	if _, err := downloadURL(t.Context(), client, server.URL+"/10", Options{}); err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Fatalf("tenth redirect: got %v, want redirect limit error", err)
	}
}

// TestLimitsAndCancellation checks size limits and request cancellation.
func TestLimitsAndCancellation(t *testing.T) {
	oversized, iconClient := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), maxIconBytes+1))
	}))

	if _, err := downloadURL(context.Background(), iconClient, oversized.URL, Options{}); err == nil || !strings.Contains(err.Error(), "response exceeds") {
		t.Fatalf("oversized icon: got %v, want size limit error", err)
	}

	htmlServer, pageClient := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(append([]byte(`<head></head>`), bytes.Repeat([]byte("x"), maxHTMLBytes)...))
	}))

	u, _ := url.Parse(htmlServer.URL)
	if _, err := download(context.Background(), pageClient, u, Options{}); err == nil || !strings.Contains(err.Error(), "homepage HTML exceeds") {
		t.Fatalf("oversized HTML: got %v, want size limit error", err)
	}

	if _, err := Decode(pngData(t, maxIconDimension+1)); err == nil {
		t.Fatal("excessive dimensions accepted")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := downloadURL(cancelled, iconClient, oversized.URL, Options{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled request: got %v, want context cancellation", err)
	}
}

// TestDownloadDoesNotMutateInputURL checks that HTTPS defaulting leaves the original URL intact.
func TestDownloadDoesNotMutateInputURL(t *testing.T) {
	server, client := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(pngData(t, 1)) }))

	u, _ := url.Parse(strings.TrimPrefix(server.URL, "https:"))
	before := *u
	if _, err := download(context.Background(), client, u, Options{}); err != nil {
		t.Fatalf("scheme-less URL should default to HTTPS: %v", err)
	}
	if *u != before {
		t.Fatalf("URL mutated: got %+v want %+v", *u, before)
	}
}
