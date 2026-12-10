package main

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// newTestProxy returns a proxy that starts "not ready" and has no background
// monitors, so tests fully control its status
func newTestProxy(t *testing.T, requireConfirm bool) *proxyServer {
	t.Helper()
	oldConfirm, oldMac, oldCommand := *flagRequireConfirm, *flagMac, *flagWakeCommand
	*flagRequireConfirm = requireConfirm
	*flagMac = "" // sending the magic packet fails harmlessly
	*flagWakeCommand = ""
	t.Cleanup(func() { *flagRequireConfirm, *flagMac, *flagWakeCommand = oldConfirm, oldMac, oldCommand })

	u, _ := url.Parse("http://127.0.0.1:1")
	return newProxyServer(u)
}

func TestProxy_WakeConfig(t *testing.T) {
	tests := []struct {
		mac, command string
		valid        bool
	}{
		{"", "", false},
		{"bad", "", false},
		{"BA:DC:0F:FE:E0:00", "", true},
		{"", "some command", true},
		{"BA:DC:0F:FE:E0:00", "some command", false},
	}
	for _, tt := range tests {
		if err := validateWakeConfig(tt.mac, tt.command); (err == nil) != tt.valid {
			t.Errorf("mac %q, command configured %t: got error %v", tt.mac, tt.command != "", err)
		}
	}
}

func TestProxy_WakeCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("wake commands require a POSIX shell")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "wake.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf woke > \"$WAKE_MARKER\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAKE_SCRIPT", script)
	tests := []struct {
		name, method, path string
		confirm            bool
		want               int
	}{
		{"automatic", "GET", "/", false, http.StatusOK},
		{"confirmed", "POST", wakePath, true, http.StatusSeeOther},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newTestProxy(t, tt.confirm)
			marker := filepath.Join(t.TempDir(), "woke")
			t.Setenv("WAKE_MARKER", marker)
			*flagWakeCommand = `"$WAKE_SCRIPT" && :`
			rec := serve(p, tt.method, tt.path)
			data, err := os.ReadFile(marker)
			if rec.Code != tt.want || err != nil || string(data) != "woke" || !p.wakePending() {
				t.Fatalf("status %d, marker %q, error %v, pending %t", rec.Code, data, err, p.wakePending())
			}

			var logs bytes.Buffer
			oldLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(oldLogger) })
			p = newTestProxy(t, tt.confirm)
			*flagWakeCommand = "echo secret-stdout; echo secret-stderr >&2; exit 42 # secret-command"
			rec = serve(p, tt.method, tt.path)
			if rec.Code != http.StatusBadGateway || p.wakePending() || !strings.Contains(logs.String(), "exitCode=42") {
				t.Fatalf("status %d, pending %t, logs %q", rec.Code, p.wakePending(), logs.String())
			}
			if strings.Contains(logs.String(), "secret-") || strings.Contains(rec.Body.String(), "secret-") {
				t.Fatal("command or its output was exposed")
			}
		})
	}
}

func TestProxy_WakeCommandTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("wake commands require a POSIX shell")
	}
	p := newTestProxy(t, true)
	oldTimeout := *flagTimeout
	*flagTimeout = 1
	t.Cleanup(func() { *flagTimeout = oldTimeout })
	*flagWakeCommand = "exec sleep 5"
	rec := serve(p, "POST", wakePath)
	if rec.Code != http.StatusBadGateway || p.wakePending() {
		t.Fatalf("status %d, pending %t", rec.Code, p.wakePending())
	}
}

func serve(p *proxyServer, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestProxy_RewriteHost(t *testing.T) {
	hosts := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hosts <- r.Host
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name    string
		rewrite bool
		wake    bool
	}{
		{"original", false, false},
		{"rewritten", true, false},
		{"original after wake", false, true},
		{"rewritten after wake", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			oldRewrite := *flagRewriteHost
			*flagRewriteHost = tt.rewrite
			t.Cleanup(func() { *flagRewriteHost = oldRewrite })
			p := newTestProxy(t, false)
			p.upstreamProxy = newProxyServer(upstreamURL).upstreamProxy
			if !tt.wake {
				p.setStatus(ready)
			}
			t.Cleanup(func() { p.setStatus(ready) })

			req := httptest.NewRequest(http.MethodGet, "http://client.example/v1/models", nil)
			rec := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				p.ServeHTTP(rec, req)
				close(done)
			}()
			if tt.wake {
				deadline := time.After(3 * time.Second)
				for !p.wakePending() {
					select {
					case <-done:
						t.Fatal("request completed before wake")
					case <-deadline:
						t.Fatal("wake did not start")
					case <-time.After(5 * time.Millisecond):
					}
				}
				select {
				case <-done:
					t.Fatal("request was not held while upstream was unavailable")
				default:
				}
				p.setStatus(ready)
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("request was not forwarded")
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("got status %d", rec.Code)
			}
			want := "client.example"
			if tt.rewrite {
				want = upstreamURL.Host
			}
			select {
			case got := <-hosts:
				if got != want {
					t.Fatalf("upstream Host = %q, want %q", got, want)
				}
			default:
				t.Fatal("upstream received no request")
			}
		})
	}
}

func TestProxy_RequireConfirmRootShowsConfirmPage(t *testing.T) {
	p := newTestProxy(t, true)
	for _, path := range []string{"/", "/ui/"} {
		rec := serve(p, "GET", path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: got status %d", path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `action="/wol-wake"`) {
			t.Fatalf("%s: expected confirm page, got %q", path, rec.Body.String())
		}
	}
}

func TestProxy_RequireConfirmOtherRequestsReturnError(t *testing.T) {
	p := newTestProxy(t, true)
	rec := serve(p, "POST", "/v1/chat/completions")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("got status %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

func TestProxy_RequireConfirmWakeRedirectsToLoadingPage(t *testing.T) {
	p := newTestProxy(t, true)
	rec := serve(p, "POST", wakePath)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != wakePath {
		t.Fatalf("got status %d location %q, want redirect to %s", rec.Code, rec.Header().Get("Location"), wakePath)
	}

	// the redirect target is a GET page, so reloading it never re-submits the form
	rec = serve(p, "GET", wakePath)
	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Waking up upstream server") {
		t.Fatalf("expected loading page, got %q", rec.Body.String())
	}

	p.setStatus(ready)
	rec = serve(p, "GET", wakePath)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("ready: got status %d location %q, want redirect to /", rec.Code, rec.Header().Get("Location"))
	}
}

func TestProxy_RequireConfirmLoadingPageWithoutWakeGoesToRoot(t *testing.T) {
	p := newTestProxy(t, true)
	rec := serve(p, "GET", wakePath)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("got status %d location %q, want redirect to /", rec.Code, rec.Header().Get("Location"))
	}
}

func TestProxy_BeginWakeIgnoredWhenReady(t *testing.T) {
	p := newTestProxy(t, true)
	p.setStatus(ready)
	p.beginWake()
	if p.wakePending() {
		t.Fatal("a wake must not start while upstream is ready")
	}
}

func TestProxy_RequireConfirmWakeRedirectsWhenReady(t *testing.T) {
	p := newTestProxy(t, true)
	p.setStatus(ready)
	rec := serve(p, "POST", wakePath)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("got status %d, want %d", rec.Code, http.StatusSeeOther)
	}
}

func TestProxy_WakePathIgnoredWithoutRequireConfirm(t *testing.T) {
	p := newTestProxy(t, false)
	p.setStatus(ready)
	// proxied to the (dead) upstream instead of handled locally
	rec := serve(p, "POST", wakePath)
	if rec.Code == http.StatusSeeOther || rec.Code == http.StatusOK {
		t.Fatalf("wake endpoint should be disabled, got status %d", rec.Code)
	}
}

func TestProxy_LastWakeDurationIsRememberedAndShownInLoadingPage(t *testing.T) {
	p := newTestProxy(t, true)

	if got := p.loadingPage(); !strings.Contains(got, `data-expected="0"`) {
		t.Fatalf("expected no estimate before the first wake")
	}

	p.beginWake()
	p.statusMutex.Lock()
	p.wakeStart = time.Now().Add(-12500 * time.Millisecond) // pretend the wake began 12.5s ago
	p.statusMutex.Unlock()
	p.setStatus(ready)

	if d := p.lastWakeDuration(); d < 12*time.Second || d > 14*time.Second {
		t.Fatalf("unexpected last wake duration %v", d)
	}
	if got := p.loadingPage(); !strings.Contains(got, `data-expected="12.5"`) {
		t.Fatalf("expected the last wake duration in the loading page")
	}

	// becoming ready without a pending wake must not change the estimate
	p.setStatus(notready)
	p.setStatus(ready)
	if d := p.lastWakeDuration(); d < 12*time.Second || d > 14*time.Second {
		t.Fatalf("estimate changed without a wake: %v", d)
	}
}

func TestProxy_StaleWakeIsNotTracked(t *testing.T) {
	p := newTestProxy(t, true)
	p.statusMutex.Lock()
	p.wakeStart = time.Now().Add(-2 * maxTrackedWake)
	p.statusMutex.Unlock()
	p.setStatus(ready)
	if d := p.lastWakeDuration(); d != 0 {
		t.Fatalf("stale wake should be discarded, got %v", d)
	}
}
