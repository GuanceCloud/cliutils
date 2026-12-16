// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

// HTTP dialer testing
// auth: tanb
// date: Fri Feb  5 13:17:00 CST 2021

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/http2"
	"golang.org/x/net/publicsuffix"
)

var (
	_ TaskChild = (*HTTPTask)(nil)
	_ ITask     = (*HTTPTask)(nil)
)

const (
	MaxBodySize           = 10 * 1024
	DefaultHTTPTimeout    = 60 * time.Second
	HTTP3HandshakeTimeout = 5 * time.Second
	maxHTTPRedirects      = 10
	dualStackFallbackWait = 300 * time.Millisecond

	ProtocolAuto      = "auto"
	ProtocolHTTP11    = "http/1.1"
	ProtocolHTTP2     = "http/2"
	ProtocolHTTP2Only = "http/2-only"
	ProtocolHTTP3     = "http/3"
)

var httpPolicyInitMu sync.Mutex

// ErrHTTPProxyRedirectNotAllowed is returned when a redirect would route through
// a proxy while resolved-IP restrictions are enforced on the task.
var ErrHTTPProxyRedirectNotAllowed = errors.New("redirect through proxy is not allowed when internal network access is restricted")

type httpPolicyError struct {
	err error
}

func (e *httpPolicyError) Error() string {
	return e.err.Error()
}

func (e *httpPolicyError) Unwrap() error {
	return e.err
}

func wrapHTTPPolicyError(err error) error {
	if err == nil {
		return nil
	}
	var existing *httpPolicyError
	if errors.As(err, &existing) {
		return err
	}
	return &httpPolicyError{err: err}
}

type HTTPTask struct {
	*Task
	URL              string             `json:"url"`
	Method           string             `json:"method"`
	PostScript       string             `json:"post_script,omitempty"`
	SuccessWhenLogic string             `json:"success_when_logic"`
	SuccessWhen      []*HTTPSuccess     `json:"success_when"`
	AdvanceOptions   *HTTPAdvanceOption `json:"advance_options,omitempty"`

	cli                *http.Client
	resp               *http.Response
	req                *http.Request
	reqHeader          map[string]string
	reqBody            *HTTPOptBody
	respBody           []byte
	reqStart           time.Time
	reqCost            time.Duration
	reqError           string
	postScriptResult   *ScriptResult
	reqBodyBytesBuffer *bytes.Buffer

	dnsParseTime   float64
	connectionTime float64
	sslTime        float64
	ttfbTime       float64
	downloadTime   float64

	destIP            string
	rawTask           *HTTPTask
	sslCertNotBefore  int64
	sslCertNotAfter   int64
	protocol          string
	httpTimeout       time.Duration
	tlsConfig         *tls.Config
	proxyFunc         func(*http.Request) (*url.URL, error)
	runtimePolicy     *httpRuntimePolicy
	secureHeaderNames map[string]struct{}
	bodyHasSecureVar  bool
}

type httpRuntimePolicy struct {
	mu                  sync.RWMutex
	resolvedIPValidator func(context.Context, net.IP) error
	disableRedirect     bool
	lookupIPAddrFn      func(context.Context, string) ([]net.IPAddr, error)
	parentRunCtx        context.Context
	activeRunCtx        context.Context
}

func (t *HTTPTask) ensureRuntimePolicy() *httpRuntimePolicy {
	httpPolicyInitMu.Lock()
	defer httpPolicyInitMu.Unlock()
	if t.runtimePolicy == nil {
		t.runtimePolicy = &httpRuntimePolicy{}
	}
	return t.runtimePolicy
}

func (t *HTTPTask) loadRuntimePolicy() *httpRuntimePolicy {
	httpPolicyInitMu.Lock()
	p := t.runtimePolicy
	httpPolicyInitMu.Unlock()
	return p
}

// SetResolvedIPValidator installs a runtime callback that validates every
// concrete IP address before opening any HTTP/1.1, HTTP/2, or HTTP/3 connection.
// It is never serialized and persists across template re-initialization.
func (t *HTTPTask) SetResolvedIPValidator(validator func(context.Context, net.IP) error) {
	p := t.ensureRuntimePolicy()
	p.mu.Lock()
	p.resolvedIPValidator = validator
	p.mu.Unlock()

	if t.cli != nil {
		t.cli.CloseIdleConnections()
	}
}

func (t *HTTPTask) getResolvedIPValidator() func(context.Context, net.IP) error {
	p := t.loadRuntimePolicy()
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.resolvedIPValidator
}

// SetDisableRedirect forces the task to stop at the first 3xx response at
// runtime without mutating or invalidating the task's configured options.
func (t *HTTPTask) SetDisableRedirect(disabled bool) {
	p := t.ensureRuntimePolicy()
	p.mu.Lock()
	p.disableRedirect = disabled
	p.mu.Unlock()
}

func (t *HTTPTask) isRedirectDisabled() bool {
	p := t.loadRuntimePolicy()
	if p == nil {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.disableRedirect
}

func (t *HTTPTask) setLookupIPAddrFn(fn func(context.Context, string) ([]net.IPAddr, error)) {
	p := t.ensureRuntimePolicy()
	p.mu.Lock()
	p.lookupIPAddrFn = fn
	p.mu.Unlock()
}

func (t *HTTPTask) lookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	if p := t.loadRuntimePolicy(); p != nil {
		p.mu.RLock()
		fn := p.lookupIPAddrFn
		p.mu.RUnlock()
		if fn != nil {
			return fn(ctx, host)
		}
	}
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

// SetRunContext binds an optional parent context to constrain HTTP request
// deadlines and honor cancellation (for example, debug timeouts or shutdown).
func (t *HTTPTask) SetRunContext(ctx context.Context) {
	p := t.ensureRuntimePolicy()
	p.mu.Lock()
	p.parentRunCtx = ctx
	p.mu.Unlock()
}

func (t *HTTPTask) getParentRunContext() context.Context {
	p := t.loadRuntimePolicy()
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.parentRunCtx
}

func (t *HTTPTask) setActiveRunContext(ctx context.Context) {
	p := t.ensureRuntimePolicy()
	p.mu.Lock()
	p.activeRunCtx = ctx
	p.mu.Unlock()
}

func (t *HTTPTask) getActiveRunContext() context.Context {
	p := t.loadRuntimePolicy()
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.activeRunCtx
}

// withRunContext binds dial/resolution/validation contexts to both the transport
// context and the active run deadline/cancellation, even when net/http detaches
// dial contexts from request cancellation.
func (t *HTTPTask) withRunContext(ctx context.Context) (context.Context, context.CancelFunc) {
	runCtx := t.getActiveRunContext()
	if runCtx == nil {
		if t.httpTimeout > 0 {
			return context.WithTimeout(ctx, t.httpTimeout)
		}
		return ctx, func() {}
	}

	var derived context.Context
	var cancel context.CancelFunc
	if deadline, ok := runCtx.Deadline(); ok {
		derived, cancel = context.WithDeadline(ctx, deadline)
	} else {
		derived, cancel = context.WithCancel(ctx)
	}
	stopAfter := context.AfterFunc(runCtx, cancel)
	return derived, func() {
		stopAfter()
		cancel()
	}
}

func (t *HTTPTask) clear() {
	t.postScriptResult = nil
	t.dnsParseTime = 0.0
	t.connectionTime = 0.0
	t.sslTime = 0.0
	t.downloadTime = 0.0
	t.ttfbTime = 0.0
	t.reqCost = 0

	t.resp = nil
	t.respBody = []byte(``)
	t.reqError = ""
	t.reqBodyBytesBuffer = nil
	t.sslCertNotBefore = 0
	t.sslCertNotAfter = 0
	t.destIP = ""

	if t.reqBody != nil {
		t.reqBody.bodyType = t.reqBody.BodyType
	}
}

func (t *HTTPTask) stop() {
	t.closeHTTP3Transport()
	if t.cli != nil {
		t.cli.CloseIdleConnections()
	}
}

func (t *HTTPTask) class() string {
	return ClassHTTP
}

func (t *HTTPTask) metricName() string {
	return `http_dial_testing`
}

func (t *HTTPTask) getResults() (tags map[string]string, fields map[string]interface{}) {
	tags = map[string]string{
		"name":    t.Name,
		"url":     t.URL,
		"status":  "FAIL",
		"method":  t.Method,
		"dest_ip": t.destIP,
	}

	if t.rawTask != nil {
		tags["url"] = t.rawTask.URL
	}

	if t.resp != nil {
		tags["proto"] = t.resp.Proto
	} else if t.req != nil {
		tags["proto"] = t.req.Proto
	}

	fields = map[string]interface{}{
		"response_time":      int64(t.reqCost) / 1000, // unit: us
		"response_body_size": int64(len(t.respBody)),
		"success":            int64(-1),
	}

	if t.resp != nil {
		fields["status_code"] = t.resp.StatusCode
		tags["status_code_string"] = t.resp.Status
		tags["status_code_class"] = fmt.Sprintf(`%dxx`, t.resp.StatusCode/100)
	}

	for k, v := range t.Tags {
		tags[k] = v
	}

	message := map[string]interface{}{
		"request_body":   t.reqBody,
		"request_header": t.reqHeader,
	}

	reasons, succFlag := t.checkResult()
	if t.reqError != "" {
		reasons = append(reasons, t.reqError)
	}
	switch t.SuccessWhenLogic {
	case "or":
		if succFlag && t.reqError == "" {
			tags["status"] = "OK"
			fields["success"] = int64(1)
		} else {
			message[`fail_reason`] = strings.Join(reasons, `;`)
			fields[`fail_reason`] = strings.Join(reasons, `;`)
		}
	default:
		if len(reasons) != 0 {
			message[`fail_reason`] = strings.Join(reasons, `;`)
			fields[`fail_reason`] = strings.Join(reasons, `;`)
		}

		if t.reqError == "" && len(reasons) == 0 {
			tags["status"] = "OK"
			fields["success"] = int64(1)
		}
	}

	notSave := false
	if t.AdvanceOptions != nil && t.AdvanceOptions.Secret != nil && t.AdvanceOptions.Secret.NoSaveResponseBody {
		notSave = true
	}

	if v, ok := fields[`fail_reason`]; ok && !notSave && len(v.(string)) != 0 && t.resp != nil {
		message[`response_header`] = t.resp.Header
		respBody := string(t.respBody)
		if len(respBody) > MaxBodySize {
			respBody = respBody[:MaxBodySize] + "..."
		}
		message[`response_body`] = respBody
	}

	fields[`response_dns`] = t.dnsParseTime
	fields[`response_connection`] = t.connectionTime
	fields[`response_ssl`] = t.sslTime
	fields[`response_ttfb`] = t.ttfbTime
	fields[`response_download`] = t.downloadTime

	if t.sslCertNotAfter > 0 {
		fields[`ssl_cert_not_after`] = t.sslCertNotAfter
		fields[`ssl_cert_expires_in_days`] = (t.sslCertNotAfter - time.Now().UnixMicro()) / (24 * time.Hour).Microseconds()
	}

	message["status"] = tags["status"]
	data, err := json.Marshal(message)
	if err != nil {
		fields[`message`] = err.Error()
	}

	if len(data) > MaxMsgSize {
		fields[`message`] = string(data[:MaxMsgSize])
	} else {
		fields[`message`] = string(data)
	}

	return tags, fields
}

type HTTPSuccess struct {
	Body []*SuccessOption `json:"body,omitempty"`

	ResponseTime string `json:"response_time,omitempty"`
	respTime     time.Duration

	Header     map[string][]*SuccessOption `json:"header,omitempty"`
	StatusCode []*SuccessOption            `json:"status_code,omitempty"`
}

type HTTPOptAuth struct {
	// basic auth
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	// TODO: support more auth options
}

type HTTPOptRequest struct {
	FollowRedirect bool              `json:"follow_redirect,omitempty"`
	PersistCookies bool              `json:"persist_cookies,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	Cookies        string            `json:"cookies,omitempty"`
	Auth           *HTTPOptAuth      `json:"auth,omitempty"`
}

func (r *HTTPOptRequest) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if v, ok := raw["persist_cookies"]; ok && bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		return errors.New("persist_cookies must be a boolean")
	}
	type alias HTTPOptRequest
	aux := alias(*r)
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*r = HTTPOptRequest(aux)
	return nil
}

type HTTPOptBody struct {
	BodyType string            `json:"body_type,omitempty"`
	Body     string            `json:"body,omitempty"`
	Files    []HTTPOptBodyFile `json:"files,omitempty"`
	Form     map[string]string `json:"form,omitempty"`

	bodyType string `json:"-"` // used for multipart/form-data
}

type HTTPOptBodyFile struct {
	Name             string `json:"name"`                // field name
	Content          string `json:"content"`             // file content in base64
	Type             string `json:"type"`                // file type, e.g. image/jpeg
	Size             int64  `json:"size"`                // Content size
	Encoding         string `json:"encoding"`            // Content encoding, base64 only
	OriginalFileName string `json:"original_file_name"`  // Original file name
	FilePath         string `json:"file_path,omitempty"` // file path in storage

	Hash string `json:"_"`
}

type HTTPOptCertificate struct {
	IgnoreServerCertificateError bool   `json:"ignore_server_certificate_error,omitempty"`
	PrivateKey                   string `json:"private_key,omitempty"`
	Certificate                  string `json:"certificate,omitempty"`
	CaCert                       string `json:"ca,omitempty"`
}

type HTTPOptProxy struct {
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

type HTTPAdvanceOption struct {
	RequestOptions *HTTPOptRequest     `json:"request_options,omitempty"`
	RequestBody    *HTTPOptBody        `json:"request_body,omitempty"`
	Certificate    *HTTPOptCertificate `json:"certificate,omitempty"`
	Proxy          *HTTPOptProxy       `json:"proxy,omitempty"`
	Secret         *HTTPSecret         `json:"secret,omitempty"`
	RequestTimeout string              `json:"request_timeout,omitempty"`
	Protocol       string              `json:"protocol,omitempty"` // "auto", "http/1.1", "http/2", "http/3"
}

type HTTPSecret struct {
	NoSaveResponseBody bool `json:"not_save,omitempty"`
}

func (opt *HTTPAdvanceOption) getProtocol() string {
	if opt == nil {
		return ProtocolAuto
	}
	switch strings.ToLower(opt.Protocol) {
	case "http/1.1", "http1.1", "1.1", "http/1.1 only":
		return ProtocolHTTP11
	case "http/2", "http2", "2", "http/2 fallback", "http/2 fallback to http/1.1":
		return ProtocolHTTP2
	case "http/2-only", "http/2 only", "http2-only":
		return ProtocolHTTP2Only
	case "http/3", "http3", "3":
		return ProtocolHTTP3
	default:
		return ProtocolAuto
	}
}

func (t *HTTPTask) run() error {
	var (
		t1,
		connect,
		dns,
		tlsHandshake time.Time
		body      io.Reader
		runClient *http.Client
		baseCtx   context.Context
		runCtx    context.Context
		cancelRun context.CancelFunc
	)

	trace := &httptrace.ClientTrace{
		DNSStart: func(dsi httptrace.DNSStartInfo) { dns = time.Now() },
		DNSDone: func(ddi httptrace.DNSDoneInfo) {
			t.dnsParseTime = float64(time.Since(dns)) / float64(time.Microsecond)
		},

		TLSHandshakeStart: func() { tlsHandshake = time.Now() },
		TLSHandshakeDone: func(cs tls.ConnectionState, err error) {
			t.sslTime = float64(time.Since(tlsHandshake)) / float64(time.Microsecond)
			// Extract SSL certificate validity information only if TLS handshake was successful
			if err == nil {
				t.extractSSLCertificateValidity(cs)
			}
		},

		ConnectStart: func(network, addr string) { connect = time.Now() },
		ConnectDone: func(network, addr string, err error) {
			t.connectionTime = float64(time.Since(connect)) / float64(time.Microsecond)
			if host, _, err := net.SplitHostPort(addr); err == nil {
				t.destIP = host
			} else {
				t.destIP = addr
			}
		},

		GotFirstResponseByte: func() {
			t1 = time.Now()
			t.ttfbTime = float64(time.Since(t.reqStart)) / float64(time.Microsecond)
		},
	}

	reqURL, err := url.Parse(t.URL)
	if err != nil {
		goto result
	}

	body, err = t.getRequestBody()
	if err != nil {
		goto result
	}

	t.req, err = http.NewRequest(t.Method, reqURL.String(), body)
	if err != nil {
		goto result
	}

	// advance options
	if err := t.setupAdvanceOpts(t.req); err != nil {
		goto result
	}

	baseCtx = t.getParentRunContext()
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if err = baseCtx.Err(); err != nil {
		goto result
	}

	if t.httpTimeout > 0 {
		runCtx, cancelRun = context.WithTimeout(baseCtx, t.httpTimeout)
	} else {
		runCtx, cancelRun = context.WithCancel(baseCtx)
	}
	defer cancelRun()
	t.setActiveRunContext(runCtx)
	defer t.setActiveRunContext(nil)

	t.req = t.req.WithContext(httptrace.WithClientTrace(runCtx, trace))

	if t.protocol != ProtocolHTTP2Only && t.protocol != ProtocolHTTP3 {
		t.req.Header.Add("Connection", "close")
	}

	if agentInfo, ok := t.GetOption()["userAgent"]; ok {
		t.req.Header.Add("User-Agent", agentInfo)
	}

	if t.protocol == ProtocolHTTP3 {
		t.resetHTTP3Client()
	}

	runClient, err = t.newRunClient(reqURL, t.req)
	if err != nil {
		goto result
	}

	t.reqStart = time.Now()
	t.resp, err = runClient.Do(t.req)
	if err != nil {
		if t.resp != nil {
			_ = t.resp.Body.Close()
			t.resp = nil
		}
		err = sanitizeHTTPDoError(err, reqURL)
		goto result
	}
	if t.protocol == ProtocolHTTP3 && t.resp != nil && t1.IsZero() {
		// For HTTP/3, response_ttfb is response header arrival measured by http.Client.Do return.
		t1 = time.Now()
		t.ttfbTime = float64(time.Since(t.reqStart)) / float64(time.Microsecond)
	}
	if t.protocol == ProtocolHTTP3 && t.resp != nil && t.resp.TLS != nil && t.sslCertNotAfter == 0 {
		t.extractSSLCertificateValidity(*t.resp.TLS)
	}
	if t.resp != nil {
		defer t.resp.Body.Close() //nolint:errcheck
	}

	if t.protocol == ProtocolHTTP2Only && t.resp.Proto != "HTTP/2.0" {
		t.reqError = fmt.Sprintf("expected HTTP/2, but got %s", t.resp.Proto)
		goto result
	}

	t.respBody, err = io.ReadAll(t.resp.Body)
	t.reqCost = time.Since(t.reqStart)
	if err != nil {
		goto result
	}

	if t.PostScript != "" {
		var scrub *strings.Replacer
		if t.hasSecureValue() {
			scrub = t.sharedRedactor()
		}
		if result, err := postScriptDoWithScrub(t.PostScript, t.respBody, t.resp, scrub); err != nil {
			t.reqError = err.Error()
			goto result
		} else {
			t.postScriptResult = result
		}
	}

	t.downloadTime = float64(time.Since(t1)) / float64(time.Microsecond)

result:
	if err != nil {
		var urlErr *url.Error
		if t.hasSecureValue() && t.rawTask != nil && t.rawTask.URL != "" && t.rawTask.URL != t.URL && errors.As(err, &urlErr) {
			sanitized := *urlErr
			sanitized.URL = redactURLUserinfoPassword(t.rawTask.URL)
			t.reqError = sanitized.Error()
		} else {
			t.reqError = err.Error()
		}
	}

	return nil
}

// redactURLUserinfoPassword masks any password component in URL authority
// without altering template placeholders in the rest of the URL.
func redactURLUserinfoPassword(rawURL string) string {
	schemeEnd := strings.Index(rawURL, "://")
	if schemeEnd < 0 {
		return rawURL
	}
	authStart := schemeEnd + 3
	rest := rawURL[authStart:]

	authEnd := len(rest)
	at := -1
	for i := 0; i < len(rest); i++ {
		if strings.HasPrefix(rest[i:], "{{") {
			if end := strings.Index(rest[i+2:], "}}"); end >= 0 {
				i += end + 3
				continue
			}
		}
		if rest[i] == '/' || rest[i] == '?' || rest[i] == '#' {
			authEnd = i
			break
		}
		if rest[i] == '@' {
			at = i
		}
	}
	if at < 0 || at >= authEnd {
		return rawURL
	}

	userinfo := rest[:at]
	colon := -1
	for i := 0; i < len(userinfo); i++ {
		if strings.HasPrefix(userinfo[i:], "{{") {
			if end := strings.Index(userinfo[i+2:], "}}"); end >= 0 {
				i += end + 3
				continue
			}
		}
		if userinfo[i] == ':' {
			colon = i
			break
		}
	}
	if colon < 0 {
		return rawURL
	}
	return rawURL[:authStart+colon+1] + "xxxxx" + rawURL[authStart+at:]
}

func (t *HTTPTask) getRequestBody() (io.Reader, error) {
	if t.AdvanceOptions == nil || t.AdvanceOptions.RequestBody == nil {
		return nil, nil
	}

	if t.reqBodyBytesBuffer != nil {
		return t.reqBodyBytesBuffer, nil
	}

	var body *bytes.Buffer = &bytes.Buffer{}
	requestBody := t.AdvanceOptions.RequestBody

	if requestBody.BodyType == "multipart/form-data" {
		buf := &bytes.Buffer{}
		writer := multipart.NewWriter(buf)
		for k, v := range requestBody.Form {
			if err := writer.WriteField(k, v); err != nil {
				return nil, fmt.Errorf("failed to write form field %s: %w", k, err)
			}
		}

		for _, v := range requestBody.Files {
			if v.Encoding != "base64" {
				return nil, fmt.Errorf("only base64 encoding is supported for file encoding")
			}

			if fileBytes, err := base64.StdEncoding.DecodeString(v.Content); err != nil {
				return nil, fmt.Errorf("failed to decode base64 file content: %w", err)
			} else {
				if part, err := writer.CreateFormFile(v.Name, v.OriginalFileName); err != nil {
					return nil, fmt.Errorf("failed to create form file %s: %w", v.Name, err)
				} else if _, err := io.Copy(part, bytes.NewReader(fileBytes)); err != nil {
					return nil, fmt.Errorf("failed to copy file content to form file %s: %w", v.Name, err)
				}
			}
		}
		writer.Close() // nolint: errcheck,gosec
		requestBody.bodyType = writer.FormDataContentType()
		body = buf
	} else if requestBody.Body != "" {
		body = bytes.NewBufferString(requestBody.Body)
	}

	t.reqBodyBytesBuffer = body
	return body, nil
}

func (t *HTTPTask) validateRequestOptions() error {
	if t.AdvanceOptions != nil && t.AdvanceOptions.RequestOptions != nil {
		reqOpt := t.AdvanceOptions.RequestOptions
		if reqOpt.PersistCookies && !reqOpt.FollowRedirect {
			return errors.New("persist_cookies requires follow_redirect to be enabled")
		}
	}
	return nil
}

func (t *HTTPTask) check() error {
	if err := t.validateRequestOptions(); err != nil {
		return err
	}
	if t.reqBody != nil {
		for _, f := range t.reqBody.Files {
			if f.Encoding != "base64" {
				return fmt.Errorf("only base64 encoding is supported for file encoding")
			}
		}
	}
	return nil
}

func (t *HTTPTask) checkResult() (reasons []string, succFlag bool) {
	if t.resp == nil {
		return nil, true
	}

	for _, chk := range t.SuccessWhen {
		// check headers

		for k, vs := range chk.Header {
			for _, v := range vs {
				if err := v.checkWithRedact(t.resp.Header.Get(k), fmt.Sprintf("HTTP header `%s'", k), t.hasSecureValue()); err != nil {
					reasons = append(reasons, err.Error())
				} else {
					succFlag = true
				}
			}
		}

		// check body
		if chk.Body != nil {
			for _, v := range chk.Body {
				if err := v.checkWithRedact(string(t.respBody), "response body", t.hasSecureValue()); err != nil {
					reasons = append(reasons, err.Error())
				} else {
					succFlag = true
				}
			}
		}

		// check status code
		if chk.StatusCode != nil {
			for _, v := range chk.StatusCode {
				if err := v.checkWithOptions(fmt.Sprintf(`%d`, t.resp.StatusCode), "HTTP status", t.hasSecureValue(), false); err != nil {
					reasons = append(reasons, err.Error())
				} else {
					succFlag = true
				}
			}
		}

		// check response time
		if t.reqCost > chk.respTime && chk.respTime > 0 {
			reasons = append(reasons,
				fmt.Sprintf("HTTP response time(%v) larger than %v", t.reqCost, chk.respTime))
		} else if chk.respTime > 0 {
			succFlag = true
		}
	}

	if t.postScriptResult != nil {
		if t.postScriptResult.Result.IsFailed {
			reasons = append(reasons, t.postScriptResult.Result.ErrorMessage)
		} else {
			succFlag = true
		}
	}

	return reasons, succFlag
}

func (t *HTTPTask) setupAdvanceOpts(req *http.Request) error {
	opt := t.AdvanceOptions
	t.reqBody = &HTTPOptBody{}
	t.reqHeader = make(map[string]string)

	if opt == nil {
		return nil
	}

	// request options
	if opt.RequestOptions != nil {
		// headers
		for k, v := range opt.RequestOptions.Headers {
			if k == "Host" || k == "host" {
				req.Host = v
			} else {
				req.Header.Add(k, v)
			}

			t.reqHeader[k] = v
		}

		// cookie
		if opt.RequestOptions.Cookies != "" {
			req.Header.Add("Cookie", opt.RequestOptions.Cookies)
		}

		// auth
		// TODO: add more auth options
		if opt.RequestOptions.Auth != nil {
			if !(opt.RequestOptions.Auth.Username == "" && opt.RequestOptions.Auth.Password == "") {
				req.SetBasicAuth(opt.RequestOptions.Auth.Username, opt.RequestOptions.Auth.Password)
			}
		}
	}

	// body options
	if opt.RequestBody != nil {
		if opt.RequestBody.BodyType != "" {
			req.Header.Add("Content-Type", opt.RequestBody.bodyType)
			t.reqHeader["Content-Type"] = opt.RequestBody.BodyType
		}
		t.reqBody = opt.RequestBody
	}

	// proxy headers
	if opt.Proxy != nil && opt.Proxy.URL != "" { // see https://stackoverflow.com/a/14663620/342348
		for k, v := range opt.Proxy.Headers {
			req.Header.Add(k, v)
		}
	}

	return nil
}

func (t *HTTPTask) init() error {
	if err := t.validateRequestOptions(); err != nil {
		return err
	}
	if t.cli != nil {
		t.cli.CloseIdleConnections()
		t.closeHTTP3Transport()
	}
	httpTimeout := DefaultHTTPTimeout

	// advance options
	opt := t.AdvanceOptions

	if opt != nil && opt.RequestTimeout != "" {
		du, err := time.ParseDuration(opt.RequestTimeout)
		if err != nil {
			return err
		}

		httpTimeout = du
	}

	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}

	if opt != nil && opt.Certificate != nil {
		if opt.Certificate.IgnoreServerCertificateError {
			tlsConfig.InsecureSkipVerify = true //nolint:gosec
		} else if opt.Certificate.CaCert != "" {
			caCertPool := x509.NewCertPool()
			caCertPool.AppendCertsFromPEM([]byte(opt.Certificate.CaCert))
			tlsConfig.RootCAs = caCertPool

			cert, err := tls.X509KeyPair([]byte(opt.Certificate.Certificate), []byte(opt.Certificate.PrivateKey))
			if err != nil {
				return err
			}
			tlsConfig.Certificates = []tls.Certificate{cert}
		}
	}

	protocol := strings.ToLower(opt.getProtocol())
	t.protocol = protocol
	t.httpTimeout = httpTimeout
	t.tlsConfig = tlsConfig.Clone()
	t.proxyFunc = nil

	switch protocol {
	case ProtocolHTTP3:
		t.cli = &http.Client{
			Timeout:   httpTimeout,
			Transport: t.newHTTP3RoundTripper(tlsConfig, httpTimeout),
		}
	case ProtocolHTTP2Only:
		if isPlainHTTP(t.URL) {
			t.cli = &http.Client{
				Timeout: httpTimeout,
				Transport: &http2.Transport{
					AllowHTTP: true,
					DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
						return t.dialContext(ctx, network, addr)
					},
				},
			}
		} else {
			http2OnlyTLS := tlsConfig.Clone()
			http2OnlyTLS.NextProtos = []string{"h2"}
			t.proxyFunc = http.ProxyFromEnvironment
			t.cli = &http.Client{
				Timeout: httpTimeout,
				Transport: &http.Transport{
					Proxy:             t.proxyFunc,
					DialContext:       t.dialContext,
					TLSClientConfig:   http2OnlyTLS,
					ForceAttemptHTTP2: true,
				},
			}
		}
	case ProtocolHTTP2:
		t.proxyFunc = http.ProxyFromEnvironment
		t.cli = &http.Client{
			Timeout: httpTimeout,
			Transport: &http.Transport{
				Proxy:             t.proxyFunc,
				DialContext:       t.dialContext,
				TLSClientConfig:   tlsConfig,
				ForceAttemptHTTP2: true,
			},
		}
	case ProtocolHTTP11:
		t.proxyFunc = http.ProxyFromEnvironment
		t.cli = &http.Client{
			Timeout: httpTimeout,
			Transport: &http.Transport{
				Proxy:             t.proxyFunc,
				DialContext:       t.dialContext,
				TLSClientConfig:   tlsConfig,
				ForceAttemptHTTP2: false,
			},
		}
	default:
		t.proxyFunc = http.ProxyFromEnvironment
		t.cli = &http.Client{
			Timeout: httpTimeout,
			Transport: &http.Transport{
				Proxy:             t.proxyFunc,
				DialContext:       t.dialContext,
				TLSClientConfig:   tlsConfig,
				ForceAttemptHTTP2: true,
			},
		}
	}

	if opt != nil {
		if opt.RequestBody != nil {
			switch opt.RequestBody.BodyType {
			case "text/plain", "application/json", "text/xml", "application/x-www-form-urlencoded":
			case "text/html", "multipart/form-data", "", "None": // do nothing
			default:
				return fmt.Errorf("invalid body type: `%s'", opt.RequestBody.BodyType)
			}

			opt.RequestBody.bodyType = opt.RequestBody.BodyType
		}

		if protocol == ProtocolHTTP3 && opt.Proxy != nil {
			return fmt.Errorf("HTTP/3 does not support proxy configuration")
		}

		if opt.Proxy != nil && opt.Proxy.URL != "" { // see https://stackoverflow.com/a/14663620/342348
			proxyURL, err := url.Parse(opt.Proxy.URL)
			if err != nil {
				return err
			}

			t.proxyFunc = http.ProxyURL(proxyURL)
			if t.cli.Transport == nil {
				t.cli.Transport = &http.Transport{
					Proxy:       t.proxyFunc,
					DialContext: t.dialContext,
				}
			} else if transport, ok := t.cli.Transport.(*http.Transport); ok {
				transport.Proxy = t.proxyFunc
			}
		}
	}
	t.cli.CheckRedirect = t.buildCheckRedirect()

	if len(t.SuccessWhen) == 0 && t.PostScript == "" {
		return fmt.Errorf(`no any check rule`)
	}

	// init success checker
	for _, checker := range t.SuccessWhen {
		if checker.ResponseTime != "" {
			du, err := time.ParseDuration(checker.ResponseTime)
			if err != nil {
				return err
			}
			checker.respTime = du
		}

		for _, vs := range checker.Header {
			for _, v := range vs {
				err := genReg(v)
				if err != nil {
					return err
				}
			}
		}

		// body
		for _, v := range checker.Body {
			err := genReg(v)
			if err != nil {
				return err
			}
		}

		// status_code
		for _, v := range checker.StatusCode {
			err := genReg(v)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func isPlainHTTP(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && strings.EqualFold(u.Scheme, "http")
}

func (t *HTTPTask) isFollowRedirectEnabled() bool {
	if t.AdvanceOptions == nil || t.AdvanceOptions.RequestOptions == nil {
		return true
	}
	return t.AdvanceOptions.RequestOptions.FollowRedirect
}

func (t *HTTPTask) shouldPersistCookies() bool {
	if t.isRedirectDisabled() {
		return false
	}
	if t.AdvanceOptions == nil || t.AdvanceOptions.RequestOptions == nil {
		return false
	}
	reqOpt := t.AdvanceOptions.RequestOptions
	return reqOpt.FollowRedirect && reqOpt.PersistCookies
}

func (t *HTTPTask) buildCheckRedirect() func(req *http.Request, via []*http.Request) error {
	secureVals := t.secureHeaderValues()
	secureHeaders := t.secureHeaderNames
	bodyHasSecret := t.bodyHasSecureVar || t.requestBodyContainsSecret(secureVals)
	return func(req *http.Request, via []*http.Request) error {
		if t.isRedirectDisabled() || !t.isFollowRedirectEnabled() {
			return http.ErrUseLastResponse
		}
		if len(via) >= maxHTTPRedirects {
			return fmt.Errorf("stopped after %d redirects", maxHTTPRedirects)
		}
		if req.URL == nil || (!strings.EqualFold(req.URL.Scheme, "http") && !strings.EqualFold(req.URL.Scheme, "https")) {
			scheme := ""
			if req.URL != nil {
				scheme = req.URL.Scheme
			}
			return wrapHTTPPolicyError(fmt.Errorf("redirect to unsupported scheme %q is not allowed", scheme))
		}
		if t.protocol == ProtocolHTTP2Only && isPlainHTTP(t.URL) && strings.EqualFold(req.URL.Scheme, "https") {
			return wrapHTTPPolicyError(errors.New("HTTP/2-only cleartext request cannot redirect to HTTPS"))
		}
		if len(via) > 0 && via[len(via)-1] != nil && via[len(via)-1].URL != nil {
			if !strings.EqualFold(req.URL.Host, via[len(via)-1].URL.Host) {
				// Prevent inherited custom Host overrides from leaking virtual-host cookies to another server.
				req.Host = ""
			}
		}
		if len(via) > 0 && via[0] != nil && !sameEffectiveOrigin(via[0], req) {
			if bodyHasSecret && req.Body != nil && req.Body != http.NoBody {
				return wrapHTTPPolicyError(errors.New("cross-origin redirect with secret-bearing request body is not allowed"))
			}
			stripSensitiveRedirectHeaders(req.Header, secureVals, secureHeaders)
		} else if len(via) > 0 && via[len(via)-1] != nil && !sameEffectiveOrigin(via[len(via)-1], req) {
			req.Header.Del("Referer")
		}
		if t.getResolvedIPValidator() != nil && t.proxyFunc != nil {
			proxyURL, err := t.proxyFunc(req)
			if err != nil {
				return wrapHTTPPolicyError(errors.New("redirect proxy evaluation failed"))
			}
			if proxyURL != nil {
				return wrapHTTPPolicyError(ErrHTTPProxyRedirectNotAllowed)
			}
		}
		return nil
	}
}

func sameEffectiveOrigin(a, b *http.Request) bool {
	if a == nil || b == nil || !sameHTTPOrigin(a.URL, b.URL) {
		return false
	}
	return strings.EqualFold(effectiveRequestHost(a), effectiveRequestHost(b))
}

func effectiveRequestHost(req *http.Request) string {
	if req == nil {
		return ""
	}
	if req.Host != "" {
		return req.Host
	}
	if req.URL != nil {
		return req.URL.Host
	}
	return ""
}

func sameHTTPOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	if !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return effectiveURLPort(a) == effectiveURLPort(b)
}

func effectiveURLPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	if strings.EqualFold(u.Scheme, "http") {
		return "80"
	}
	return ""
}

func (t *HTTPTask) secureVarNames() map[string]struct{} {
	if t.Task == nil {
		return nil
	}
	names := make(map[string]struct{})
	for _, vars := range t.configVarGroups() {
		for _, v := range vars {
			if v == nil || v.Name == "" {
				continue
			}
			if v.Secure {
				names[v.Name] = struct{}{}
			}
			if gv := t.globalVars[v.ID]; v.Type == TypeVariableGlobal && (v.Secure || gv.Secure) {
				names[v.Name] = struct{}{}
			}
		}
	}
	return names
}

func templateUsesSecureVar(tmpl string, secureNames map[string]struct{}) bool {
	if len(secureNames) == 0 || !hasTemplateTags(tmpl) {
		return false
	}
	rest := tmpl
	for {
		start := strings.Index(rest, "{{")
		if start < 0 {
			return false
		}
		rest = rest[start+2:]
		end := strings.Index(rest, "}}")
		if end < 0 {
			return false
		}
		expr := rest[:end]
		rest = rest[end+2:]

		for _, tok := range extractTemplateIdentifiers(expr) {
			if _, ok := secureNames[tok]; ok {
				return true
			}
		}
	}
}

func extractTemplateIdentifiers(expr string) []string {
	var idents []string
	start := -1
	for i := 0; i < len(expr); i++ {
		c := expr[i]
		isIdent := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || (start >= 0 && c >= '0' && c <= '9')
		if isIdent {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			idents = append(idents, expr[start:i])
			start = -1
		}
	}
	if start >= 0 {
		idents = append(idents, expr[start:])
	}
	return idents
}

func (t *HTTPTask) requestBodyContainsSecret(secureVals []string) bool {
	if len(secureVals) == 0 || t.reqBodyBytesBuffer == nil || t.reqBodyBytesBuffer.Len() == 0 {
		return false
	}
	bodyStr := t.reqBodyBytesBuffer.String()
	for _, secret := range secureVals {
		if secret != "" && strings.Contains(bodyStr, secret) {
			return true
		}
	}
	return false
}

func (t *HTTPTask) secureHeaderValues() []string {
	if t.Task == nil {
		return nil
	}
	var values []string
	for _, vars := range t.configVarGroups() {
		for _, v := range vars {
			if v == nil {
				continue
			}
			if v.Secure && v.Value != "" {
				values = append(values, v.Value)
			}
			if gv := t.globalVars[v.ID]; v.Type == TypeVariableGlobal && (v.Secure || gv.Secure) && gv.Value != "" {
				values = append(values, gv.Value)
			}
		}
	}
	return values
}

func stripSensitiveRedirectHeaders(h http.Header, secureVals []string, secureHeaderNames map[string]struct{}) {
	if h == nil {
		return
	}
	for _, key := range []string{
		"Authorization",
		"Proxy-Authorization",
		"X-Api-Key",
		"X-Auth-Token",
		"X-Token",
		"Cookie",
		"Cookie2",
		"Referer",
	} {
		h.Del(key)
	}
	for name := range secureHeaderNames {
		h.Del(name)
	}
	if len(secureVals) == 0 {
		return
	}
	for k, vals := range h {
		for _, val := range vals {
			matched := false
			for _, secret := range secureVals {
				if secret != "" && strings.Contains(val, secret) {
					matched = true
					break
				}
			}
			if matched {
				h.Del(k)
				break
			}
		}
	}
}

func (t *HTTPTask) newRunClient(reqURL *url.URL, req *http.Request) (*http.Client, error) {
	if t.cli == nil {
		return nil, errors.New("http client is not initialized")
	}
	runClient := *t.cli
	runClient.Jar = nil
	runClient.CheckRedirect = t.buildCheckRedirect()

	if t.shouldPersistCookies() {
		jar, err := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
		if err != nil {
			return nil, fmt.Errorf("create cookie jar failed: %w", err)
		}
		if err := seedManualCookies(jar, reqURL, req); err != nil {
			return nil, err
		}
		runClient.Jar = jar
	}

	return &runClient, nil
}

type cookieJarHostProbe struct {
	gotHost string
}

func (p *cookieJarHostProbe) SetCookies(*url.URL, []*http.Cookie) {}

func (p *cookieJarHostProbe) Cookies(u *url.URL) []*http.Cookie {
	if u != nil {
		p.gotHost = u.Host
	}
	return nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

var (
	httpClientJarUsesReqHostOnce sync.Once
	httpClientJarUsesReqHost     bool
)

// httpClientUsesRequestHostForJar detects whether the active Go runtime's
// net/http.Client looks up cookies using req.Host (Go 1.26+) or req.URL.Host
// (Go 1.25 and earlier) without performing any network I/O.
func httpClientUsesRequestHostForJar() bool {
	httpClientJarUsesReqHostOnce.Do(func() {
		probe := &cookieJarHostProbe{}
		cli := &http.Client{
			Jar: probe,
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}),
		}
		req, err := http.NewRequest(http.MethodGet, "http://url-host.invalid/", nil)
		if err != nil {
			return
		}
		req.Host = "override-host.invalid"
		resp, err := cli.Do(req)
		if err == nil && resp != nil {
			_ = resp.Body.Close()
		}
		httpClientJarUsesReqHost = strings.EqualFold(probe.gotHost, "override-host.invalid")
	})
	return httpClientJarUsesReqHost
}

func seedManualCookies(jar http.CookieJar, reqURL *url.URL, req *http.Request) error {
	if jar == nil || reqURL == nil || req == nil {
		return nil
	}
	rawLines := req.Header.Values("Cookie")
	if len(rawLines) == 0 {
		return nil
	}

	secure := strings.EqualFold(reqURL.Scheme, "https")
	seeded := make([]*http.Cookie, 0)
	for _, line := range rawLines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parsed, err := http.ParseCookie(line)
		if err != nil {
			return fmt.Errorf("invalid manual cookie header: %w", err)
		}
		for _, c := range parsed {
			if c == nil || c.Name == "" {
				continue
			}
			seeded = append(seeded, &http.Cookie{
				Name:   c.Name,
				Value:  c.Value,
				Quoted: c.Quoted,
				Path:   "/",
				Secure: secure,
			})
		}
	}
	if len(seeded) == 0 {
		req.Header.Del("Cookie")
		return nil
	}

	jarURL := *reqURL
	if req.Host != "" && httpClientUsesRequestHostForJar() {
		jarURL.Host = req.Host
	}
	jar.SetCookies(&jarURL, seeded)
	req.Header.Del("Cookie")
	return nil
}

func classifyHTTPDNSError(err error, dnsErr *net.DNSError) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded) || (dnsErr != nil && dnsErr.Timeout()):
		return errors.New("DNS lookup timed out")
	case dnsErr != nil && dnsErr.IsNotFound:
		return errors.New("DNS found no address for this host")
	case dnsErr != nil && dnsErr.IsTemporary:
		return errors.New("temporary DNS lookup failure, retry later")
	default:
		return errors.New("DNS lookup failed")
	}
}

func sanitizeHTTPDoError(err error, initialURL *url.URL) error {
	if err == nil {
		return nil
	}
	var policyErr *httpPolicyError
	if errors.As(err, &policyErr) {
		return policyErr.err
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return classifyHTTPDNSError(err, dnsErr)
	}

	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if urlErr.Err != nil && strings.Contains(urlErr.Err.Error(), "Location header") {
			return errors.New("invalid redirect Location header")
		}
		if urlErr.URL != "" {
			initial := ""
			if initialURL != nil {
				initial = initialURL.String()
			}
			if urlErr.URL != initial {
				if parsed, parseErr := url.Parse(urlErr.URL); parseErr == nil &&
					(parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.RawFragment != "") {
					sanitized := *parsed
					sanitized.User = nil
					sanitized.RawQuery = ""
					sanitized.ForceQuery = false
					sanitized.Fragment = ""
					sanitized.RawFragment = ""
					return &url.Error{
						Op:  urlErr.Op,
						URL: sanitized.String(),
						Err: urlErr.Err,
					}
				}
			}
		}
	}
	return err
}

// withoutHTTPTrace returns a context inheriting cancellation and deadline from
// ctx without carrying any httptrace.ClientTrace callbacks.
func withoutHTTPTrace(ctx context.Context) (context.Context, context.CancelFunc) {
	var base context.Context
	var cancel context.CancelFunc
	if deadline, ok := ctx.Deadline(); ok {
		base, cancel = context.WithDeadline(context.Background(), deadline)
	} else {
		base, cancel = context.WithCancel(context.Background())
	}
	stop := context.AfterFunc(ctx, cancel)
	return base, func() {
		stop()
		cancel()
	}
}

func (t *HTTPTask) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	dialCtx, cancel := t.withRunContext(ctx)
	defer cancel()

	dialer := &net.Dialer{
		Timeout:   t.httpTimeout,
		KeepAlive: 30 * time.Second,
	}
	validator := t.getResolvedIPValidator()
	if validator == nil {
		return dialer.DialContext(dialCtx, network, addr)
	}

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}

	ips, err := t.resolveAndValidateIPs(dialCtx, host, validator)
	if err != nil {
		return nil, err
	}

	return t.dialValidatedIPs(dialCtx, dialer, network, port, ips)
}

func (t *HTTPTask) dialValidatedIPs(
	ctx context.Context,
	dialer *net.Dialer,
	network, port string,
	ips []net.IPAddr,
) (net.Conn, error) {
	var v4, v6 []net.IPAddr
	for _, ipAddr := range ips {
		if ipAddr.IP.To4() != nil {
			v4 = append(v4, ipAddr)
		} else {
			v6 = append(v6, ipAddr)
		}
	}
	if len(v4) == 0 || len(v6) == 0 {
		conn, _, _, err := dialIPList(ctx, dialer, network, port, ips)
		return conn, err
	}

	// Dual-stack staggered fallback (Happy Eyeballs) across validated address families.
	// Strip httptrace from concurrent dial goroutines so attempts cannot race on
	// shared ConnectStart/ConnectDone fields, then publish the winning attempt once.
	untracedCtx, cancelUntraced := withoutHTTPTrace(ctx)
	defer cancelUntraced()

	type dialResult struct {
		conn   net.Conn
		target string
		cost   time.Duration
		err    error
	}
	results := make(chan dialResult, 2)
	primaryFailed := make(chan struct{})

	go func() {
		conn, target, cost, err := dialIPList(untracedCtx, dialer, network, port, v4)
		if err != nil {
			close(primaryFailed)
		}
		results <- dialResult{conn: conn, target: target, cost: cost, err: err}
	}()

	go func() {
		timer := time.NewTimer(dualStackFallbackWait)
		defer timer.Stop()
		select {
		case <-untracedCtx.Done():
			results <- dialResult{err: untracedCtx.Err()}
			return
		case <-primaryFailed:
		case <-timer.C:
		}
		conn, target, cost, err := dialIPList(untracedCtx, dialer, network, port, v6)
		results <- dialResult{conn: conn, target: target, cost: cost, err: err}
	}()

	var firstErr error
	for i := 0; i < 2; i++ {
		res := <-results
		if res.err == nil && res.conn != nil {
			cancelUntraced()
			t.connectionTime = float64(res.cost) / float64(time.Microsecond)
			if host, _, err := net.SplitHostPort(res.target); err == nil {
				t.destIP = host
			} else {
				t.destIP = res.target
			}
			go func(remaining int) {
				for j := 0; j < remaining; j++ {
					late := <-results
					if late.conn != nil {
						_ = late.conn.Close()
					}
				}
			}(1 - i)
			return res.conn, nil
		}
		if firstErr == nil {
			firstErr = res.err
		}
	}
	return nil, firstErr
}

func partialDialDeadline(ctx context.Context, remainingAddrs int) (context.Context, context.CancelFunc) {
	if remainingAddrs <= 1 {
		return ctx, func() {}
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return ctx, func() {}
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return ctx, func() {}
	}
	share := remaining / time.Duration(remainingAddrs)
	const minPerAddrTimeout = 2 * time.Second
	if share < minPerAddrTimeout {
		if remaining > minPerAddrTimeout {
			share = minPerAddrTimeout
		} else {
			share = remaining
		}
	}
	return context.WithTimeout(ctx, share)
}

func dialIPList(
	ctx context.Context,
	dialer *net.Dialer,
	network, port string,
	ips []net.IPAddr,
) (net.Conn, string, time.Duration, error) {
	var lastErr error
	for i, ipAddr := range ips {
		target := net.JoinHostPort(ipAddr.String(), port)
		attemptCtx, cancelAttempt := partialDialDeadline(ctx, len(ips)-i)
		start := time.Now()
		conn, err := dialer.DialContext(attemptCtx, network, target)
		cost := time.Since(start)
		cancelAttempt()
		if err == nil {
			return conn, target, cost, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, "", 0, ctx.Err()
		}
	}
	return nil, "", 0, lastErr
}

func (t *HTTPTask) resolveAndValidateIPs(
	ctx context.Context,
	host string,
	validator func(context.Context, net.IP) error,
) ([]net.IPAddr, error) {
	if ip := net.ParseIP(host); ip != nil {
		if validator != nil {
			if err := validator(ctx, ip); err != nil {
				return nil, wrapHTTPPolicyError(err)
			}
		}
		return []net.IPAddr{{IP: ip}}, nil
	}

	trace := httptrace.ContextClientTrace(ctx)
	if trace != nil && trace.DNSStart != nil {
		trace.DNSStart(httptrace.DNSStartInfo{Host: host})
	}
	lookupCtx, cancelLookup := withoutHTTPTrace(ctx)
	resolveStart := time.Now()
	ips, err := t.lookupIPAddr(lookupCtx, host)
	cancelLookup()
	if trace != nil && trace.DNSDone != nil {
		trace.DNSDone(httptrace.DNSDoneInfo{Addrs: ips, Err: err})
	} else if t.protocol == ProtocolHTTP3 {
		t.dnsParseTime = float64(time.Since(resolveStart)) / float64(time.Microsecond)
	}
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no IP addresses found for %q", host)
	}
	if validator != nil {
		for _, ipAddr := range ips {
			if err := validator(ctx, ipAddr.IP); err != nil {
				return nil, wrapHTTPPolicyError(err)
			}
		}
	}
	return preferIPv4(ips), nil
}

func (t *HTTPTask) resetHTTP3Client() {
	t.closeHTTP3Transport()
	t.cli = &http.Client{
		Timeout:       t.httpTimeout,
		Transport:     t.newHTTP3RoundTripper(t.tlsConfig, t.httpTimeout),
		CheckRedirect: t.buildCheckRedirect(),
	}
}

func (t *HTTPTask) closeHTTP3Transport() {
	if t.protocol != ProtocolHTTP3 || t.cli == nil || t.cli.Transport == nil {
		return
	}
	if closer, ok := t.cli.Transport.(interface{ Close() error }); ok {
		_ = closer.Close()
	}
}

func (t *HTTPTask) newHTTP3RoundTripper(tlsConfig *tls.Config, httpTimeout time.Duration) http.RoundTripper {
	return &http3.Transport{
		TLSClientConfig: tlsConfig,
		Dial: func(ctx context.Context, addr string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
			dialCtx, cancel := t.withRunContext(ctx)
			defer cancel()

			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}

			ips, err := t.resolveAndValidateIPs(dialCtx, host, t.getResolvedIPValidator())
			if err != nil {
				return nil, err
			}

			dialTLSConfig := tlsCfg
			if dialTLSConfig == nil {
				dialTLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
			} else {
				dialTLSConfig = dialTLSConfig.Clone()
			}
			if dialTLSConfig.ServerName == "" {
				dialTLSConfig.ServerName = host
			}
			dialQUICConfig := limitHTTP3HandshakeTimeout(cfg, httpTimeout)

			var lastErr error
			for _, ip := range ips {
				resolvedAddr := net.JoinHostPort(ip.String(), port)
				connectStart := time.Now()
				conn, err := quic.DialAddrEarly(dialCtx, resolvedAddr, dialTLSConfig, dialQUICConfig)
				// For HTTP/3, response_connection is QUIC connection setup time, not TCP connect time.
				t.connectionTime = float64(time.Since(connectStart)) / float64(time.Microsecond)
				if err != nil {
					lastErr = err
					continue
				}

				handshakeStart := time.Now()
				select {
				case <-conn.HandshakeComplete():
					// For HTTP/3, response_ssl is QUIC/TLS handshake time, not standalone TCP TLS handshake time.
					t.sslTime = float64(time.Since(handshakeStart)) / float64(time.Microsecond)
					t.destIP = ip.IP.String()
					return conn, nil
				case <-dialCtx.Done():
					_ = conn.CloseWithError(quic.ApplicationErrorCode(0), dialCtx.Err().Error())
					return nil, dialCtx.Err()
				case <-conn.Context().Done():
					lastErr = conn.Context().Err()
					continue
				}
			}

			return nil, lastErr
		},
	}
}

func limitHTTP3HandshakeTimeout(cfg *quic.Config, httpTimeout time.Duration) *quic.Config {
	var dialQUICConfig *quic.Config
	if cfg == nil {
		dialQUICConfig = &quic.Config{}
	} else {
		dialQUICConfig = cfg.Clone()
	}

	handshakeTimeout := HTTP3HandshakeTimeout
	if httpTimeout > 0 && httpTimeout < HTTP3HandshakeTimeout {
		handshakeTimeout = httpTimeout
	} else if dialQUICConfig.HandshakeIdleTimeout == 0 {
		return dialQUICConfig
	}
	if dialQUICConfig.HandshakeIdleTimeout > handshakeTimeout {
		dialQUICConfig.HandshakeIdleTimeout = handshakeTimeout
	}
	return dialQUICConfig
}

func preferIPv4(ips []net.IPAddr) []net.IPAddr {
	if len(ips) <= 1 {
		return ips
	}

	sorted := make([]net.IPAddr, 0, len(ips))
	for _, ip := range ips {
		if ip.IP.To4() != nil {
			sorted = append(sorted, ip)
		}
	}
	for _, ip := range ips {
		if ip.IP.To4() == nil {
			sorted = append(sorted, ip)
		}
	}
	return sorted
}

func (t *HTTPTask) getHostName() ([]string, error) {
	if hostName, err := getHostName(t.URL); err != nil {
		return nil, err
	} else {
		return []string{hostName}, nil
	}
}

func (t *HTTPTask) getVariableValue(variable Variable) (string, error) {
	if variable.PostScript == "" && t.PostScript == "" {
		return "", fmt.Errorf("post_script is empty")
	}

	if variable.TaskVarName == "" {
		return "", fmt.Errorf("task variable name is empty")
	}

	if t.respBody == nil || t.resp == nil {
		return "", fmt.Errorf("response body or response is empty")
	}

	var result *ScriptResult
	var err error
	if variable.PostScript == "" { // use task post script
		result = t.postScriptResult
	} else { // use task variable post script
		if result, err = postScriptDo(variable.PostScript, t.respBody, t.resp); err != nil {
			return "", fmt.Errorf("run pipeline failed: %w", err)
		}
	}

	if result == nil {
		return "", fmt.Errorf("pipeline result is empty")
	}

	value, ok := result.Vars[variable.TaskVarName]
	if !ok {
		return "", fmt.Errorf("task variable name not found")
	} else {
		return fmt.Sprintf("%v", value), nil
	}
}

func (t *HTTPTask) getRawTask(taskString string) (string, error) {
	task := HTTPTask{}

	if err := json.Unmarshal([]byte(taskString), &task); err != nil {
		return "", fmt.Errorf("unmarshal http task failed: %w", err)
	}

	task.Task = nil

	bytes, _ := json.Marshal(task)
	return string(bytes), nil
}

func (t *HTTPTask) initTask() {
	if t.Task == nil {
		t.Task = &Task{}
	}
	t.ensureRuntimePolicy()
}

func (t *HTTPTask) renderTemplate(fm template.FuncMap) error {
	if t.rawTask == nil {
		task := &HTTPTask{}
		if err := t.NewRawTask(task); err != nil {
			return fmt.Errorf("new raw task failed: %w", err)
		}
		t.rawTask = task
	}

	task := t.rawTask
	if task == nil {
		return fmt.Errorf("raw task is nil")
	}

	// url
	if url, err := t.GetParsedString(task.URL, fm); err != nil {
		return fmt.Errorf("render url failed: %w", err)
	} else {
		t.URL = url
		if len(t.globalVars) > 0 && hasTemplateTags(task.URL) {
			req, err := http.NewRequest(http.MethodGet, url, nil)
			if err != nil || req.URL.Hostname() == "" || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
				return errors.New("invalid rendered HTTP URL")
			}
		}
	}

	// success when
	if err := t.renderSuccessWhen(task, fm); err != nil {
		return fmt.Errorf("render success when failed: %w", err)
	}

	// advance options
	if err := t.renderAdvanceOptions(task, fm); err != nil {
		return fmt.Errorf("render advance options failed: %w", err)
	}

	return nil
}

func (t *HTTPTask) renderAdvanceOptions(task *HTTPTask, fm template.FuncMap) error {
	if task == nil || task.AdvanceOptions == nil {
		return nil
	}

	opt := task.AdvanceOptions

	// request options
	if err := t.renderRequestOptions(opt.RequestOptions, fm); err != nil {
		return fmt.Errorf("render request options failed: %w", err)
	}

	// request body
	if err := t.renderRequestBody(opt.RequestBody, fm); err != nil {
		return fmt.Errorf("render request body failed: %w", err)
	}

	return nil
}

func (t *HTTPTask) renderRequestBody(requestBody *HTTPOptBody, fm template.FuncMap) error {
	t.bodyHasSecureVar = false
	if requestBody == nil {
		return nil
	}
	secureNames := t.secureVarNames()

	// body
	if templateUsesSecureVar(requestBody.Body, secureNames) {
		t.bodyHasSecureVar = true
	}
	if text, err := t.GetParsedString(requestBody.Body, fm); err != nil {
		return fmt.Errorf("render request body failed: %w", err)
	} else {
		if len(t.globalVars) > 0 && strings.EqualFold(requestBody.BodyType, "application/json") && !json.Valid([]byte(text)) {
			return errors.New("rendered request body is invalid JSON")
		}
		t.AdvanceOptions.RequestBody.Body = text
	}

	// form
	for k, v := range requestBody.Form {
		if templateUsesSecureVar(k, secureNames) || templateUsesSecureVar(v, secureNames) {
			t.bodyHasSecureVar = true
		}
		key, err := t.GetParsedString(k, fm)
		if err != nil {
			return fmt.Errorf("render form failed: %w", err)
		}
		value, err := t.GetParsedString(v, fm)
		if err != nil {
			return fmt.Errorf("render form failed: %w", err)
		}

		delete(t.AdvanceOptions.RequestBody.Form, k)
		t.AdvanceOptions.RequestBody.Form[key] = value
	}

	return nil
}

// Rebuild headers from the original templates so a renamed header cannot
// survive a variable update on the next run.
func (t *Task) renderRequestHeaders(headers map[string]string, fm template.FuncMap) (map[string]string, error) {
	if len(headers) == 0 {
		return headers, nil
	}
	rendered := make(map[string]string, len(headers))
	dynamicNames := make(map[string]bool, len(headers))
	for key, value := range headers {
		name := key
		dynamic := strings.Contains(key, "{{")
		if dynamic {
			text, err := t.GetParsedString(key, fm)
			if err != nil {
				return nil, fmt.Errorf("render header name failed: %w", err)
			}
			if !httpguts.ValidHeaderFieldName(text) {
				return nil, errors.New("invalid rendered header name")
			}
			name = http.CanonicalHeaderKey(text)
		}
		// Preserve existing static headers that differ only in case.
		canonical := http.CanonicalHeaderKey(name)
		if previousDynamic, exists := dynamicNames[canonical]; exists && (previousDynamic || dynamic) {
			return nil, errors.New("duplicate rendered header name")
		}
		dynamicNames[canonical] = dynamic
		text, err := t.GetParsedString(value, fm)
		if err != nil {
			return nil, fmt.Errorf("render header failed: %w", err)
		}
		rendered[name] = text
	}
	return rendered, nil
}

func (t *HTTPTask) renderRequestOptions(requestOpt *HTTPOptRequest, fm template.FuncMap) error {
	t.secureHeaderNames = nil
	if requestOpt != nil {
		headers, err := t.renderRequestHeaders(requestOpt.Headers, fm)
		if err != nil {
			return err
		}
		t.AdvanceOptions.RequestOptions.Headers = headers

		if secureNames := t.secureVarNames(); len(secureNames) > 0 {
			for rawKey, rawVal := range requestOpt.Headers {
				if !templateUsesSecureVar(rawKey, secureNames) && !templateUsesSecureVar(rawVal, secureNames) {
					continue
				}
				name := rawKey
				if strings.Contains(rawKey, "{{") {
					if parsedName, parseErr := t.GetParsedString(rawKey, fm); parseErr == nil {
						name = parsedName
					}
				}
				if t.secureHeaderNames == nil {
					t.secureHeaderNames = make(map[string]struct{})
				}
				t.secureHeaderNames[http.CanonicalHeaderKey(name)] = struct{}{}
			}
		}

		// cookies
		if text, err := t.GetParsedString(requestOpt.Cookies, fm); err != nil {
			return fmt.Errorf("render cookies failed: %w", err)
		} else {
			t.AdvanceOptions.RequestOptions.Cookies = text
		}

		// auth
		if requestOpt.Auth != nil {
			if text, err := t.GetParsedString(requestOpt.Auth.Username, fm); err != nil {
				return fmt.Errorf("render auth username failed: %w", err)
			} else {
				t.AdvanceOptions.RequestOptions.Auth.Username = text
			}

			if text, err := t.GetParsedString(requestOpt.Auth.Password, fm); err != nil {
				return fmt.Errorf("render auth password failed: %w", err)
			} else {
				t.AdvanceOptions.RequestOptions.Auth.Password = text
			}
		}
	}
	return nil
}

func (t *HTTPTask) renderSuccessWhen(task *HTTPTask, fm template.FuncMap) error {
	if task == nil {
		return nil
	}

	if task.SuccessWhen != nil {
		for index, checker := range task.SuccessWhen {
			// body
			for bodyIndex, v := range checker.Body {
				if err := t.renderSuccessOption(v, t.SuccessWhen[index].Body[bodyIndex], fm); err != nil {
					return fmt.Errorf("render body failed: %w", err)
				}
			}

			// response time
			if text, err := t.GetParsedString(checker.ResponseTime, fm); err != nil {
				return fmt.Errorf("render response time failed: %w", err)
			} else {
				t.SuccessWhen[index].ResponseTime = text
			}

			// header
			for headerIndex, v := range checker.Header {
				for header, option := range v {
					if err := t.renderSuccessOption(option, t.SuccessWhen[index].Header[headerIndex][header], fm); err != nil {
						return fmt.Errorf("render header failed: %w", err)
					}
				}
			}
		}
	}

	return nil
}

func (t *HTTPTask) setReqError(err string) {
	t.reqError = err
}

// extractSSLCertificateValidity extracts SSL certificate validity information from the given connection state.
func (t *HTTPTask) extractSSLCertificateValidity(cs tls.ConnectionState) {
	if len(cs.PeerCertificates) > 0 {
		cert := cs.PeerCertificates[0] // Use the first certificate in the chain (server certificate)
		t.sslCertNotBefore = cert.NotBefore.UnixMicro()
		t.sslCertNotAfter = cert.NotAfter.UnixMicro()
	}
}
