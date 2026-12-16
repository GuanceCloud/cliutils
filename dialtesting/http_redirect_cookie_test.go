// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuanceCloud/cliutils"
	"github.com/quic-go/quic-go/http3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestHTTPTask(t *testing.T, rawURL string, method string, reqOpt *HTTPOptRequest, expectStatus string) *HTTPTask {
	t.Helper()
	task := &HTTPTask{
		Task: &Task{
			ExternalID: cliutils.XID("dtst_"),
			Name:       t.Name(),
			Region:     "test",
			Frequency:  "1m",
		},
		URL:    rawURL,
		Method: method,
		AdvanceOptions: &HTTPAdvanceOption{
			RequestOptions: reqOpt,
			RequestTimeout: "5s",
		},
		SuccessWhen: []*HTTPSuccess{
			{
				StatusCode: []*SuccessOption{{Is: expectStatus}},
			},
		},
	}
	_, err := NewTask("", task)
	require.NoError(t, err)
	return task
}

func TestHTTPOptRequestJSONValidation(t *testing.T) {
	t.Run("reject null persist_cookies", func(t *testing.T) {
		raw := `{
			"external_id": "dtst_1",
			"name": "null-test",
			"frequency": "1m",
			"url": "https://example.com",
			"method": "GET",
			"advance_options": {
				"request_options": {
					"follow_redirect": true,
					"persist_cookies": null
				}
			},
			"success_when": [{"status_code": [{"is": "200"}]}]
		}`
		_, err := NewTask(raw, &HTTPTask{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "persist_cookies")
	})

	t.Run("reject non-bool persist_cookies", func(t *testing.T) {
		for _, badVal := range []string{`"true"`, `1`, `0`, `{}`, `[]`} {
			raw := fmt.Sprintf(`{
				"external_id": "dtst_1",
				"name": "bad-type",
				"frequency": "1m",
				"url": "https://example.com",
				"method": "GET",
				"advance_options": {
					"request_options": {
						"follow_redirect": true,
						"persist_cookies": %s
					}
				},
				"success_when": [{"status_code": [{"is": "200"}]}]
			}`, badVal)
			_, err := NewTask(raw, &HTTPTask{})
			require.Error(t, err, "value %s should be rejected", badVal)
		}
	})

	t.Run("reject persist_cookies without follow_redirect", func(t *testing.T) {
		for _, raw := range []string{
			`{"external_id":"dtst_1","name":"invalid","frequency":"1m","url":"https://example.com","method":"GET","advance_options":{"request_options":{"follow_redirect":false,"persist_cookies":true}},"success_when":[{"status_code":[{"is":"200"}]}]}`,
			`{"external_id":"dtst_1","name":"invalid","frequency":"1m","url":"https://example.com","method":"GET","advance_options":{"request_options":{"persist_cookies":true}},"success_when":[{"status_code":[{"is":"200"}]}]}`,
		} {
			task, err := NewTask(raw, &HTTPTask{})
			require.NoError(t, err)
			err = task.Check()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "persist_cookies")

			err = task.RenderTemplateAndInit(nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "persist_cookies")
		}
	})

	t.Run("roundtrip true to false omits false", func(t *testing.T) {
		rawTrue := `{"external_id":"dtst_1","name":"rt","frequency":"1m","url":"https://example.com","method":"GET","advance_options":{"request_options":{"follow_redirect":true,"persist_cookies":true}},"success_when":[{"status_code":[{"is":"200"}]}]}`
		task, err := NewTask(rawTrue, &HTTPTask{})
		require.NoError(t, err)
		require.NoError(t, task.Check())
		assert.Contains(t, task.String(), `"persist_cookies":true`)

		// Update to false and re-serialize.
		httpTask := task.(*HTTPTask)
		httpTask.AdvanceOptions.RequestOptions.PersistCookies = false
		serialized := httpTask.String()
		assert.NotContains(t, serialized, "persist_cookies")

		reloaded, err := NewTask(serialized, &HTTPTask{})
		require.NoError(t, err)
		assert.False(t, reloaded.(*HTTPTask).AdvanceOptions.RequestOptions.PersistCookies)
		assert.True(t, reloaded.(*HTTPTask).AdvanceOptions.RequestOptions.FollowRedirect)
	})
}

func TestHTTPRedirectPersistCookiesCustomerScenario(t *testing.T) {
	// Simulates Qualtrics login:
	// Hop 1: GET /login (no cookie) -> 303 /login + Set-Cookie: XM-CLIENT-LOCATION=sin1
	// Hop 2: GET /login (has XM-CLIENT-LOCATION=sin1) -> 307 /final
	// Hop 3: GET /final (has XM-CLIENT-LOCATION=sin1) -> 200 OK
	// Without cookie persistence, /login keeps returning 303 until redirect limit.
	var hop1Requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			c, err := r.Cookie("XM-CLIENT-LOCATION")
			if err != nil || c.Value != "sin1" {
				hop1Requests.Add(1)
				http.SetCookie(w, &http.Cookie{
					Name:  "XM-CLIENT-LOCATION",
					Value: "sin1",
					Path:  "/",
				})
				w.Header().Set("Location", "/login")
				w.WriteHeader(http.StatusSeeOther)
				return
			}
			w.Header().Set("Location", "/final")
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "/final":
			c, err := r.Cookie("XM-CLIENT-LOCATION")
			if err != nil || c.Value != "sin1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("login ok"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	t.Run("Case A: follow_redirect=false stops at 303", func(t *testing.T) {
		task := newTestHTTPTask(t, srv.URL+"/login", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: false,
		}, "200")
		require.NoError(t, task.CheckTask())
		require.NoError(t, task.Run())

		tags, fields := task.GetResults()
		assert.Equal(t, "FAIL", tags["status"])
		assert.Equal(t, 303, fields["status_code"])
	})

	t.Run("Case B: follow_redirect=true persist_cookies=false hits redirect limit", func(t *testing.T) {
		task := newTestHTTPTask(t, srv.URL+"/login", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: false,
		}, "200")
		require.NoError(t, task.CheckTask())
		require.NoError(t, task.Run())

		tags, fields := task.GetResults()
		assert.Equal(t, "FAIL", tags["status"])
		assert.Contains(t, fields["fail_reason"], "stopped after 10 redirects")
		// Intermediate 303 response must not be reported as final status or leak headers.
		_, hasStatusCode := fields["status_code"]
		assert.False(t, hasStatusCode)
		assert.NotContains(t, fields["message"], "XM-CLIENT-LOCATION")
	})

	t.Run("Case C: follow_redirect=true persist_cookies=true succeeds and resets each run", func(t *testing.T) {
		hop1Requests.Store(0)
		task := newTestHTTPTask(t, srv.URL+"/login", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
		}, "200")
		require.NoError(t, task.CheckTask())

		// Run 1
		require.NoError(t, task.Run())
		tags, fields := task.GetResults()
		assert.Equal(t, "OK", tags["status"])
		assert.Equal(t, 200, fields["status_code"])
		assert.Equal(t, int32(1), hop1Requests.Load())

		// Run 2 must start with an empty jar (hop 1 sees no cookie from Run 1).
		require.NoError(t, task.Run())
		tags, fields = task.GetResults()
		assert.Equal(t, "OK", tags["status"])
		assert.Equal(t, 200, fields["status_code"])
		assert.Equal(t, int32(2), hop1Requests.Load())

		// Dynamic cookie must not appear in request_header or serialized task JSON.
		assert.NotContains(t, fields["message"], "XM-CLIENT-LOCATION")
		assert.NotContains(t, task.String(), "XM-CLIENT-LOCATION")
	})
}

func TestHTTPRedirectCookieLifecycleRules(t *testing.T) {
	t.Run("manual cookie updated, deleted, and path scoped", func(t *testing.T) {
		var observedHop1, observedHop2, observedHop3 map[string]string
		var hop2RawCookies []string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := map[string]string{}
			for _, c := range r.Cookies() {
				got[c.Name] = c.Value
			}
			switch r.URL.Path {
			case "/start":
				observedHop1 = got
				// Update sid, delete dropme, add scoped cookie under /app, add expired cookie.
				http.SetCookie(w, &http.Cookie{Name: "sid", Value: "new", Path: "/"})
				http.SetCookie(w, &http.Cookie{Name: "dropme", Value: "", Path: "/", MaxAge: -1})
				http.SetCookie(w, &http.Cookie{Name: "scoped", Value: "app-only", Path: "/app"})
				http.SetCookie(w, &http.Cookie{Name: "expired", Value: "gone", Path: "/", Expires: time.Now().Add(-time.Hour)})
				http.Redirect(w, r, "/app/mid", http.StatusFound)
			case "/app/mid":
				observedHop2 = got
				hop2RawCookies = r.Header.Values("Cookie")
				http.Redirect(w, r, "/other/end", http.StatusFound)
			case "/other/end":
				observedHop3 = got
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer srv.Close()

		task := newTestHTTPTask(t, srv.URL+"/start", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
			Cookies:        "sid=old; dropme=yes; keep=1",
			Headers:        map[string]string{"Cookie": "hdr=2"},
		}, "200")
		require.NoError(t, task.CheckTask())
		require.NoError(t, task.Run())

		tags, _ := task.GetResults()
		assert.Equal(t, "OK", tags["status"])

		assert.Equal(t, map[string]string{"sid": "old", "dropme": "yes", "keep": "1", "hdr": "2"}, observedHop1)
		// sid must be overwritten (not duplicated), dropme deleted, expired omitted, scoped included under /app.
		assert.Equal(t, map[string]string{"sid": "new", "keep": "1", "hdr": "2", "scoped": "app-only"}, observedHop2)
		assert.Equal(t, 1, strings.Count(strings.Join(hop2RawCookies, "; "), "sid="))
		// /other/end must not receive /app scoped cookie.
		assert.Equal(t, map[string]string{"sid": "new", "keep": "1", "hdr": "2"}, observedHop3)
	})

	t.Run("cross-domain redirect does not leak host-only or manual cookies", func(t *testing.T) {
		var destCookies []*http.Cookie
		destSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			destCookies = r.Cookies()
			w.WriteHeader(http.StatusOK)
		}))
		defer destSrv.Close()

		// Use 127.0.0.1 for origin and localhost for destination to exercise distinct host scopes.
		destURL, err := url.Parse(destSrv.URL)
		require.NoError(t, err)
		destHost := "localhost:" + destURL.Port()

		originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.SetCookie(w, &http.Cookie{Name: "origin_only", Value: "secret", Path: "/"})
			http.Redirect(w, r, "http://"+destHost+"/landing", http.StatusFound)
		}))
		defer originSrv.Close()

		task := newTestHTTPTask(t, originSrv.URL+"/start", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
			Cookies:        "manual_secret=abc",
		}, "200")
		require.NoError(t, task.CheckTask())
		require.NoError(t, task.Run())

		tags, _ := task.GetResults()
		assert.Equal(t, "OK", tags["status"])
		assert.Empty(t, destCookies)
	})

	t.Run("POST 307 preserves method, body, and cookie", func(t *testing.T) {
		var finalMethod, finalBody, finalCookie string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/submit":
				_, _ = io.ReadAll(r.Body)
				http.SetCookie(w, &http.Cookie{Name: "flow", Value: "ok", Path: "/"})
				http.Redirect(w, r, "/target", http.StatusTemporaryRedirect)
			case "/target":
				finalMethod = r.Method
				b, _ := io.ReadAll(r.Body)
				finalBody = string(b)
				if c, err := r.Cookie("flow"); err == nil {
					finalCookie = c.Value
				}
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer srv.Close()

		task := newTestHTTPTask(t, srv.URL+"/submit", http.MethodPost, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
		}, "200")
		task.AdvanceOptions.RequestBody = &HTTPOptBody{
			BodyType: "application/json",
			Body:     `{"hello":"world"}`,
		}
		require.NoError(t, task.CheckTask())
		require.NoError(t, task.Run())

		tags, _ := task.GetResults()
		assert.Equal(t, "OK", tags["status"])
		assert.Equal(t, http.MethodPost, finalMethod)
		assert.Equal(t, `{"hello":"world"}`, finalBody)
		assert.Equal(t, "ok", finalCookie)
	})

	t.Run("concurrent tasks do not share cookie jars", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := r.URL.Query().Get("id")
			switch r.URL.Path {
			case "/step1":
				http.SetCookie(w, &http.Cookie{Name: "worker", Value: id, Path: "/"})
				http.Redirect(w, r, "/step2?id="+id, http.StatusSeeOther)
			case "/step2":
				c, err := r.Cookie("worker")
				if err != nil || c.Value != id {
					w.WriteHeader(http.StatusConflict)
					return
				}
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer srv.Close()

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			id := fmt.Sprintf("w%d", i)
			wg.Add(1)
			go func() {
				defer wg.Done()
				task := newTestHTTPTask(t, srv.URL+"/step1?id="+id, http.MethodGet, &HTTPOptRequest{
					FollowRedirect: true,
					PersistCookies: true,
				}, "200")
				if !assert.NoError(t, task.CheckTask()) {
					return
				}
				if !assert.NoError(t, task.Run()) {
					return
				}
				tags, _ := task.GetResults()
				assert.Equal(t, "OK", tags["status"])
			}()
		}
		wg.Wait()
	})
}

func TestHTTPRedirectSecurityPolicies(t *testing.T) {
	t.Run("block redirect to denied IP with zero requests and sanitized error", func(t *testing.T) {
		t.Setenv("HTTP_PROXY", "")
		t.Setenv("HTTPS_PROXY", "")
		t.Setenv("http_proxy", "")
		t.Setenv("https_proxy", "")

		var internalHits atomic.Int32
		internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			internalHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer internalSrv.Close()

		internalURL, err := url.Parse(internalSrv.URL)
		require.NoError(t, err)
		internalPort := internalURL.Port()

		publicSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, fmt.Sprintf("http://127.0.0.1:%s/secret?token=topsecret", internalPort), http.StatusFound)
		}))
		defer publicSrv.Close()

		publicURL, err := url.Parse(publicSrv.URL)
		require.NoError(t, err)
		publicPort := publicURL.Port()

		// Hop 1 dials public.example -> 127.0.0.2 (allowed by test validator, still hits local listener via lookup override).
		// Wait: httptest binds 127.0.0.1, so simulate DNS rebinding via two distinct IPs or dynamic lookup:
		// Hop 1 resolves "pub.test" -> 127.0.0.1 (allowed on call 1), Hop 2 resolves "priv.test" -> 127.0.0.1 (denied).
		// Better: test with an actual forbidden IP (169.254.169.254) AND a DNS rebinding test!
		deniedMsg := "The internal network address does not support online testing."
		var lookupCalls atomic.Int32

		rebindSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, fmt.Sprintf("http://rebind.test:%s/secret?token=topsecret", publicPort), http.StatusFound)
		}))
		defer rebindSrv.Close()
		rebindURL, err := url.Parse(rebindSrv.URL)
		require.NoError(t, err)

		task := newTestHTTPTask(t, fmt.Sprintf("http://rebind.test:%s/start", rebindURL.Port()), http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
		}, "200")
		require.NoError(t, task.CheckTask())
		task.proxyFunc = nil
		if tr, ok := task.cli.Transport.(*http.Transport); ok {
			tr.Proxy = nil
		}

		task.setLookupIPAddrFn(func(ctx context.Context, host string) ([]net.IPAddr, error) {
			if lookupCalls.Add(1) == 1 {
				return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
			}
			return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
		})
		task.SetResolvedIPValidator(func(ctx context.Context, ip net.IP) error {
			if ip.Equal(net.ParseIP("169.254.169.254")) {
				return errors.New(deniedMsg)
			}
			return nil
		})

		require.NoError(t, task.Run())
		tags, fields := task.GetResults()
		assert.Equal(t, "FAIL", tags["status"])
		assert.Equal(t, deniedMsg, fields["fail_reason"])
		assert.NotContains(t, fields["fail_reason"], "topsecret")
		assert.NotContains(t, fields["fail_reason"], "169.254.169.254")
		_, hasStatusCode := fields["status_code"]
		assert.False(t, hasStatusCode)
		assert.Equal(t, int32(0), internalHits.Load())
	})

	t.Run("block redirect through explicit proxy when IP validator is installed", func(t *testing.T) {
		var proxyHits atomic.Int32
		proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits := proxyHits.Add(1)
			if hits == 1 {
				http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/?secret=1", http.StatusFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer proxySrv.Close()

		task := newTestHTTPTask(t, "http://public.example.com/start", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
		}, "200")
		task.AdvanceOptions.Proxy = &HTTPOptProxy{URL: proxySrv.URL}
		require.NoError(t, task.CheckTask())
		task.SetResolvedIPValidator(func(ctx context.Context, ip net.IP) error {
			return nil
		})

		require.NoError(t, task.Run())
		tags, fields := task.GetResults()
		assert.Equal(t, "FAIL", tags["status"])
		assert.Equal(t, ErrHTTPProxyRedirectNotAllowed.Error(), fields["fail_reason"])
		assert.Equal(t, int32(1), proxyHits.Load(), "second hop through proxy must never be sent")
		assert.NotContains(t, fields["fail_reason"], "169.254.169.254")
	})

	t.Run("block redirect to non-http scheme", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "file:///etc/passwd")
			w.WriteHeader(http.StatusFound)
		}))
		defer srv.Close()

		task := newTestHTTPTask(t, srv.URL+"/start", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
		}, "200")
		require.NoError(t, task.CheckTask())
		require.NoError(t, task.Run())

		tags, fields := task.GetResults()
		assert.Equal(t, "FAIL", tags["status"])
		assert.Contains(t, fields["fail_reason"], "unsupported scheme")
		assert.NotContains(t, fields["fail_reason"], "/etc/passwd")
	})

	t.Run("SetDisableRedirect stops redirect without breaking persist_cookies config validation", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/next", http.StatusSeeOther)
		}))
		defer srv.Close()

		task := newTestHTTPTask(t, srv.URL+"/start", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
		}, "200")
		require.NoError(t, task.CheckTask())
		task.SetDisableRedirect(true)
		require.NoError(t, task.Run())

		tags, fields := task.GetResults()
		assert.Equal(t, "FAIL", tags["status"])
		assert.Equal(t, 303, fields["status_code"])
	})

	t.Run("sanitizes query parameters in redirected error URL", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/loop?secret_token=abc123", http.StatusFound)
		}))
		defer srv.Close()

		task := newTestHTTPTask(t, srv.URL+"/start", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
		}, "200")
		require.NoError(t, task.CheckTask())
		require.NoError(t, task.Run())

		tags, fields := task.GetResults()
		assert.Equal(t, "FAIL", tags["status"])
		assert.Contains(t, fields["fail_reason"], "stopped after 10 redirects")
		assert.NotContains(t, fields["fail_reason"], "abc123")
	})
}

func TestHTTPRedirectPersistCookiesHTTP2AndHTTP3(t *testing.T) {
	t.Run("HTTP/2 TLS redirect with cookie persistence", func(t *testing.T) {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login":
				c, err := r.Cookie("XM-CLIENT-LOCATION")
				if err != nil || c.Value != "sin1" {
					http.SetCookie(w, &http.Cookie{
						Name:   "XM-CLIENT-LOCATION",
						Value:  "sin1",
						Path:   "/",
						Secure: true,
					})
					w.Header().Set("Location", "/login")
					w.WriteHeader(http.StatusSeeOther)
					return
				}
				w.Header().Set("Location", "/ok")
				w.WriteHeader(http.StatusTemporaryRedirect)
			case "/ok":
				c, err := r.Cookie("XM-CLIENT-LOCATION")
				if err != nil || c.Value != "sin1" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				w.WriteHeader(http.StatusOK)
			}
		}))
		srv.EnableHTTP2 = true
		srv.StartTLS()
		defer srv.Close()

		task := newTestHTTPTask(t, srv.URL+"/login", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
		}, "200")
		task.AdvanceOptions.Protocol = ProtocolHTTP2
		task.AdvanceOptions.Certificate = &HTTPOptCertificate{IgnoreServerCertificateError: true}
		require.NoError(t, task.CheckTask())
		require.NoError(t, task.Run())

		tags, fields := task.GetResults()
		assert.Equal(t, "OK", tags["status"])
		assert.Equal(t, 200, fields["status_code"])
		assert.Equal(t, "HTTP/2.0", tags["proto"])
	})

	t.Run("HTTP/3 redirect with cookie persistence and validator", func(t *testing.T) {
		cert := mustGenerateSelfSignedCert(t)
		pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
		require.NoError(t, err)
		defer func() { _ = pc.Close() }()

		h3Srv := &http3.Server{
			TLSConfig: &tls.Config{
				MinVersion:   tls.VersionTLS13,
				Certificates: []tls.Certificate{cert},
			},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/login":
					c, err := r.Cookie("XM-CLIENT-LOCATION")
					if err != nil || c.Value != "sin1" {
						http.SetCookie(w, &http.Cookie{
							Name:   "XM-CLIENT-LOCATION",
							Value:  "sin1",
							Path:   "/",
							Secure: true,
						})
						w.Header().Set("Location", "/login")
						w.WriteHeader(http.StatusSeeOther)
						return
					}
					w.Header().Set("Location", "/ok")
					w.WriteHeader(http.StatusTemporaryRedirect)
				case "/ok":
					c, err := r.Cookie("XM-CLIENT-LOCATION")
					if err != nil || c.Value != "sin1" {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					w.WriteHeader(http.StatusOK)
				}
			}),
		}
		go func() { _ = h3Srv.Serve(pc) }()
		defer func() { _ = h3Srv.Close() }()

		serverURL := fmt.Sprintf("https://%s/login", pc.LocalAddr().String())
		task := newTestHTTPTask(t, serverURL, http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
		}, "200")
		task.AdvanceOptions.Protocol = ProtocolHTTP3
		task.AdvanceOptions.Certificate = &HTTPOptCertificate{IgnoreServerCertificateError: true}
		require.NoError(t, task.CheckTask())
		defer task.Stop()

		var validatedCount atomic.Int32
		task.SetResolvedIPValidator(func(ctx context.Context, ip net.IP) error {
			validatedCount.Add(1)
			return nil
		})

		require.NoError(t, task.Run())
		tags, fields := task.GetResults()
		assert.Equal(t, "OK", tags["status"])
		assert.Equal(t, 200, fields["status_code"])
		assert.GreaterOrEqual(t, validatedCount.Load(), int32(1))

		// Validator denial must block HTTP/3 dial cleanly.
		deniedErr := errors.New("blocked internal ip")
		task.SetResolvedIPValidator(func(ctx context.Context, ip net.IP) error {
			return deniedErr
		})
		require.NoError(t, task.Run())
		tags, fields = task.GetResults()
		assert.Equal(t, "FAIL", tags["status"])
		assert.Equal(t, deniedErr.Error(), fields["fail_reason"])
	})
}

func mustGenerateSelfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	require.NoError(t, err)

	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}
}

func TestHTTPOptRequestUnmarshalNullPreservesOtherFields(t *testing.T) {
	opt := HTTPOptRequest{
		FollowRedirect: true,
		Headers:        map[string]string{"X-Keep": "1"},
		Auth:           &HTTPOptAuth{Username: "u", Password: "p"},
	}
	err := json.Unmarshal([]byte(`{"cookies":"a=1"}`), &opt)
	require.NoError(t, err)
	assert.True(t, opt.FollowRedirect)
	assert.False(t, opt.PersistCookies)
	assert.Equal(t, "a=1", opt.Cookies)
	assert.Equal(t, map[string]string{"X-Keep": "1"}, opt.Headers)
	require.NotNil(t, opt.Auth)
	assert.Equal(t, "u", opt.Auth.Username)
}

func TestHTTPRedirectCodexHardeningCases(t *testing.T) {
	t.Run("custom Host header seeds manual cookies on hop 1 and clears on cross-host redirect", func(t *testing.T) {
		var hop1Cookie, hop2Cookie, hop2Host string
		destSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hop2Host = r.Host
			hop2Cookie = r.Header.Get("Cookie")
			w.WriteHeader(http.StatusOK)
		}))
		defer destSrv.Close()
		destURL, err := url.Parse(destSrv.URL)
		require.NoError(t, err)

		originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/start":
				hop1Cookie = r.Header.Get("Cookie")
				http.SetCookie(w, &http.Cookie{Name: "vhost_sid", Value: "secret", Path: "/"})
				// Scheme-relative redirect to another host.
				w.Header().Set("Location", "//localhost:"+destURL.Port()+"/landing")
				w.WriteHeader(http.StatusFound)
			}
		}))
		defer originSrv.Close()

		task := newTestHTTPTask(t, originSrv.URL+"/start", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
			Headers:        map[string]string{"Host": "virtual.example.com"},
			Cookies:        "manual=ok",
		}, "200")
		require.NoError(t, task.CheckTask())
		require.NoError(t, task.Run())

		tags, _ := task.GetResults()
		assert.Equal(t, "OK", tags["status"])
		assert.Contains(t, hop1Cookie, "manual=ok")
		assert.Empty(t, hop2Cookie, "virtual-host cookies must not leak to another host")
		assert.NotEqual(t, "virtual.example.com", hop2Host)
	})

	t.Run("cross-origin redirect strips Authorization and secure-variable custom headers", func(t *testing.T) {
		var destAuth, destToken, destCustomSecret, destAccept string
		destSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			destAuth = r.Header.Get("Authorization")
			destToken = r.Header.Get("X-Token")
			destCustomSecret = r.Header.Get("X-My-Secret")
			destAccept = r.Header.Get("Accept")
			w.WriteHeader(http.StatusOK)
		}))
		defer destSrv.Close()
		destURL, err := url.Parse(destSrv.URL)
		require.NoError(t, err)

		originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://localhost:"+destURL.Port()+"/dest", http.StatusFound)
		}))
		defer originSrv.Close()

		task := newTestHTTPTask(t, originSrv.URL+"/start", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
			Auth:           &HTTPOptAuth{Username: "u", Password: "p"},
			Headers: map[string]string{
				"X-Token":     "static-token",
				"X-My-Secret": "Bearer top-secret-val",
				"Accept":      "application/json",
			},
		}, "200")
		task.ConfigVars = []*ConfigVar{{Name: "sec", Value: "top-secret-val", Secure: true}}
		require.NoError(t, task.CheckTask())
		require.NoError(t, task.Run())

		tags, _ := task.GetResults()
		assert.Equal(t, "OK", tags["status"])
		assert.Empty(t, destAuth)
		assert.Empty(t, destToken)
		assert.Empty(t, destCustomSecret)
		assert.Equal(t, "application/json", destAccept)
	})

	t.Run("h2c http/2-only rejects redirect to HTTPS", func(t *testing.T) {
		task := newTestHTTPTask(t, "http://example.com/start", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
		}, "200")
		task.AdvanceOptions.Protocol = ProtocolHTTP2Only
		require.NoError(t, task.CheckTask())

		checkRedirect := task.buildCheckRedirect()
		nextReq, err := http.NewRequest(http.MethodGet, "https://example.com/secure", nil)
		require.NoError(t, err)
		prevReq, err := http.NewRequest(http.MethodGet, "http://example.com/start", nil)
		require.NoError(t, err)

		err = checkRedirect(nextReq, []*http.Request{prevReq})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot redirect to HTTPS")
	})

	t.Run("rejects malformed manual cookie header when persist_cookies is enabled", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		task := newTestHTTPTask(t, srv.URL+"/start", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
			Cookies:        "not-a-valid-cookie-without-equals",
		}, "200")
		require.NoError(t, task.CheckTask())
		require.NoError(t, task.Run())

		tags, fields := task.GetResults()
		assert.Equal(t, "FAIL", tags["status"])
		assert.Contains(t, fields["fail_reason"], "invalid manual cookie header")
	})

	t.Run("sanitizes malformed redirect Location header with sensitive query", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "http://example.com/%zz?token=leakme123")
			w.WriteHeader(http.StatusFound)
		}))
		defer srv.Close()

		task := newTestHTTPTask(t, srv.URL+"/start", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
		}, "200")
		require.NoError(t, task.CheckTask())
		require.NoError(t, task.Run())

		tags, fields := task.GetResults()
		assert.Equal(t, "FAIL", tags["status"])
		assert.Equal(t, "invalid redirect Location header", fields["fail_reason"])
		assert.NotContains(t, fields["fail_reason"], "leakme123")
		assert.NotContains(t, fields["message"], "leakme123")
	})

	t.Run("redacts DNS resolver details on redirect lookup failure", func(t *testing.T) {
		t.Setenv("HTTP_PROXY", "")
		t.Setenv("HTTPS_PROXY", "")
		t.Setenv("http_proxy", "")
		t.Setenv("https_proxy", "")

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://missing.invalid/next", http.StatusFound)
		}))
		defer srv.Close()

		task := newTestHTTPTask(t, srv.URL+"/start", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
		}, "200")
		require.NoError(t, task.CheckTask())
		task.proxyFunc = nil
		if tr, ok := task.cli.Transport.(*http.Transport); ok {
			tr.Proxy = nil
		}
		task.SetResolvedIPValidator(func(ctx context.Context, ip net.IP) error { return nil })
		task.setLookupIPAddrFn(func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return nil, &net.DNSError{
				Err:        "no such host",
				Name:       host,
				Server:     "10.0.0.53:53",
				IsNotFound: true,
			}
		})

		require.NoError(t, task.Run())
		tags, fields := task.GetResults()
		assert.Equal(t, "FAIL", tags["status"])
		assert.Equal(t, "DNS found no address for this host", fields["fail_reason"])
		assert.NotContains(t, fields["fail_reason"], "10.0.0.53")
	})

	t.Run("MultiTask propagates SetDisableRedirect and SetResolvedIPValidator to HTTP steps", func(t *testing.T) {
		var hop2Hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/step1" {
				http.Redirect(w, r, "/step2", http.StatusFound)
				return
			}
			hop2Hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		stepTaskJSON := fmt.Sprintf(`{
			"external_id": "step_1",
			"name": "step1",
			"url": "%s/step1",
			"method": "GET",
			"advance_options": {
				"request_options": {"follow_redirect": true}
			},
			"success_when": [{"status_code": [{"is": "200"}]}]
		}`, srv.URL)

		multi := &MultiTask{
			Task: &Task{
				ExternalID: cliutils.XID("dtst_"),
				Name:       "multi-policy",
				Frequency:  "1m",
			},
			Steps: []*MultiStep{
				{Type: "http", Name: "s1", TaskString: stepTaskJSON},
			},
		}
		_, err := NewTask("", multi)
		require.NoError(t, err)
		require.NoError(t, multi.CheckTask())

		// Disable redirect on MultiTask must prevent HTTP step from following 302.
		multi.SetDisableRedirect(true)
		require.NoError(t, multi.Run())
		assert.Equal(t, int32(0), hop2Hits.Load())

		// Resolved IP validator on MultiTask must block step connection.
		multi.SetDisableRedirect(false)
		deniedMsg := "blocked multi ip"
		multi.SetResolvedIPValidator(func(ctx context.Context, ip net.IP) error {
			return errors.New(deniedMsg)
		})
		require.NoError(t, multi.Run())
		tags, fields := multi.GetResults()
		assert.Equal(t, "FAIL", tags["status"])
		assert.Contains(t, fields["fail_reason"], deniedMsg)
		assert.Equal(t, int32(0), hop2Hits.Load())
	})

	t.Run("cross-origin 307 rejects secret-bearing request body and strips Referer", func(t *testing.T) {
		var destHits atomic.Int32
		destSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			destHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer destSrv.Close()
		destURL, err := url.Parse(destSrv.URL)
		require.NoError(t, err)

		originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			http.Redirect(w, r, "http://localhost:"+destURL.Port()+"/dest", http.StatusTemporaryRedirect)
		}))
		defer originSrv.Close()

		task := &HTTPTask{
			Task: &Task{
				ExternalID: cliutils.XID("dtst_"),
				Name:       t.Name(),
				Region:     "test",
				Frequency:  "1m",
				ConfigVars: []*ConfigVar{{Name: "API_SECRET", Value: "super-secret-body", Secure: true}},
			},
			URL:    originSrv.URL + "/submit?sessionId=secret-q",
			Method: http.MethodPost,
			AdvanceOptions: &HTTPAdvanceOption{
				RequestTimeout: "5s",
				RequestOptions: &HTTPOptRequest{
					FollowRedirect: true,
					PersistCookies: true,
				},
				RequestBody: &HTTPOptBody{
					BodyType: "text/plain",
					Body:     "token={{API_SECRET}}",
				},
			},
			SuccessWhen: []*HTTPSuccess{
				{StatusCode: []*SuccessOption{{Is: "200"}}},
			},
		}
		_, err = NewTask("", task)
		require.NoError(t, err)
		require.NoError(t, task.RenderTemplateAndInit(nil))
		require.NoError(t, task.Run())

		tags, fields := task.GetResults()
		assert.Equal(t, "FAIL", tags["status"])
		assert.Contains(t, fields["fail_reason"], "secret-bearing request body")
		assert.Equal(t, int32(0), destHits.Load())
	})

	t.Run("strips transformed secure header and Referer on cross-origin redirect and preserves quoted manual cookie", func(t *testing.T) {
		var hop1RawCookie, destEncodedHdr, destReferer string
		destSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			destEncodedHdr = r.Header.Get("X-Encoded")
			destReferer = r.Header.Get("Referer")
			w.WriteHeader(http.StatusOK)
		}))
		defer destSrv.Close()
		destURL, err := url.Parse(destSrv.URL)
		require.NoError(t, err)

		originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hop1RawCookie = r.Header.Get("Cookie")
			http.Redirect(w, r, "http://localhost:"+destURL.Port()+"/dest", http.StatusFound)
		}))
		defer originSrv.Close()

		task := newTestHTTPTask(t, originSrv.URL+"/start?sessionId=secret-query", http.MethodGet, &HTTPOptRequest{
			FollowRedirect: true,
			PersistCookies: true,
			Cookies:        `sid="quoted-val"`,
			Headers: map[string]string{
				"X-Encoded": `{{printf "%x" API_SECRET}}`,
			},
		}, "200")
		task.ConfigVars = []*ConfigVar{{Name: "API_SECRET", Value: "raw-secret", Secure: true}}
		require.NoError(t, task.RenderTemplateAndInit(nil))
		require.NoError(t, task.Run())

		tags, _ := task.GetResults()
		assert.Equal(t, "OK", tags["status"])
		assert.Equal(t, `sid="quoted-val"`, hop1RawCookie)
		assert.Empty(t, destEncodedHdr)
		assert.Empty(t, destReferer)
	})
}
