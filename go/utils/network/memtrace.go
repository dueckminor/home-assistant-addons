package network

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// This file implements a time-boxed, in-memory request trace. Unlike the file
// trace in trace.go it is available in all builds. It records only the request
// line and the headers (no bodies) of the requests which match the configured
// hostnames and client addresses. Secrets (cookie values, authorization
// headers, secret query parameters, ...) are masked before they are stored.

const (
	// TraceMaxDuration is the maximum duration of a single trace session.
	TraceMaxDuration = 60 * time.Minute
	// TraceDefaultDuration is used if no duration is given.
	TraceDefaultDuration = 30 * time.Minute

	traceMaxEntries     = 1000
	traceMaxBytes       = 4 << 20
	traceMaxValueLength = 2048
	// traceRetention defines how long the entries are kept after a session
	// has ended.
	traceRetention = time.Hour
)

// TraceHeader is a single (masked) header line.
type TraceHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// TraceEntry is one traced request/response pair.
type TraceEntry struct {
	ID              int64         `json:"id"`
	Time            time.Time     `json:"time"`
	Hostname        string        `json:"hostname"`
	Client          string        `json:"client"`
	Method          string        `json:"method"`
	URI             string        `json:"uri"`
	Proto           string        `json:"proto"`
	TLS             string        `json:"tls,omitempty"`
	RequestHeaders  []TraceHeader `json:"request_headers"`
	Pending         bool          `json:"pending"`
	Upgraded        bool          `json:"upgraded,omitempty"`
	Status          int           `json:"status,omitempty"`
	ResponseHeaders []TraceHeader `json:"response_headers,omitempty"`
	DurationMs      int64         `json:"duration_ms,omitempty"`
	Classification  string        `json:"classification,omitempty"`
	Auth            string        `json:"auth,omitempty"`

	size int
}

// TraceConfig describes what is traced.
type TraceConfig struct {
	// Hostnames to trace (required).
	Hostnames []string `json:"hostnames"`
	// ClientIPs restricts the trace to these addresses (IPs or CIDRs). If empty,
	// the requests of all clients are traced.
	ClientIPs []string `json:"client_ips"`
	// Minutes is the duration of the trace (default 30, max 60).
	Minutes int `json:"minutes"`
}

// TraceSeen summarizes requests which reached the gateway while the trace was
// running, but were not recorded because they didn't match the filter. It
// helps to find out why nothing is recorded (wrong client address, ...).
type TraceSeen struct {
	Hostname string    `json:"hostname"`
	Client   string    `json:"client"`
	Reason   string    `json:"reason"`
	Count    int       `json:"count"`
	Last     time.Time `json:"last"`
}

// TraceStatus is the current state of the trace.
type TraceStatus struct {
	Active    bool      `json:"active"`
	StartedAt time.Time `json:"started_at,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	Hostnames []string  `json:"hostnames"`
	ClientIPs []string  `json:"client_ips"`
	Entries   int       `json:"entries"`
	// Seen is the number of requests which reached the traced routes (and
	// the auth server) since the start, whether they matched or not.
	Seen      int         `json:"seen"`
	Unmatched []TraceSeen `json:"unmatched"`
}

// TraceStore holds the configuration of the current trace and the recorded
// entries (a bounded ring buffer).
type TraceStore struct {
	mu        sync.Mutex
	started   time.Time
	expires   time.Time
	hostnames map[string]bool
	clients   []netip.Prefix
	entries   []*TraceEntry
	bytes     int
	nextID    int64
	seen      int
	unmatched map[string]*TraceSeen
}

const traceMaxUnmatched = 50

func NewTraceStore() *TraceStore {
	return &TraceStore{nextID: 1}
}

func normalizeTraceHostname(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

func parseTraceClient(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("invalid client address %q", s)
		}
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("invalid client address %q", s)
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// Start starts a new trace session and discards the old entries.
func (s *TraceStore) Start(cfg TraceConfig) error {
	hostnames := map[string]bool{}
	for _, h := range cfg.Hostnames {
		if h = normalizeTraceHostname(strings.TrimSpace(h)); h != "" {
			hostnames[h] = true
		}
	}
	if len(hostnames) == 0 {
		return fmt.Errorf("at least one hostname is required")
	}
	var clients []netip.Prefix
	for _, c := range cfg.ClientIPs {
		if strings.TrimSpace(c) == "" {
			continue
		}
		p, err := parseTraceClient(c)
		if err != nil {
			return err
		}
		clients = append(clients, p)
	}
	duration := time.Duration(cfg.Minutes) * time.Minute
	if duration <= 0 {
		duration = TraceDefaultDuration
	}
	if duration > TraceMaxDuration {
		duration = TraceMaxDuration
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = time.Now()
	s.expires = s.started.Add(duration)
	s.hostnames = hostnames
	s.clients = clients
	s.entries = nil
	s.bytes = 0
	s.seen = 0
	s.unmatched = map[string]*TraceSeen{}
	return nil
}

// Stop ends the current trace session. The recorded entries are kept.
func (s *TraceStore) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expires = time.Time{}
}

// Clear removes all recorded entries.
func (s *TraceStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = nil
	s.bytes = 0
}

func (s *TraceStore) activeLocked(now time.Time) bool {
	return now.Before(s.expires)
}

// expireLocked drops old entries after the retention time.
func (s *TraceStore) expireLocked(now time.Time) {
	if !s.activeLocked(now) && len(s.entries) > 0 && !s.expires.IsZero() && now.After(s.expires.Add(traceRetention)) {
		s.entries = nil
		s.bytes = 0
	}
}

func (s *TraceStore) Status() TraceStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.expireLocked(now)
	st := TraceStatus{
		Active:    s.activeLocked(now),
		Hostnames: make([]string, 0, len(s.hostnames)),
		ClientIPs: make([]string, 0, len(s.clients)),
		Entries:   len(s.entries),
	}
	for h := range s.hostnames {
		st.Hostnames = append(st.Hostnames, h)
	}
	sort.Strings(st.Hostnames)
	for _, c := range s.clients {
		st.ClientIPs = append(st.ClientIPs, c.String())
	}
	st.Seen = s.seen
	st.Unmatched = make([]TraceSeen, 0, len(s.unmatched))
	for _, u := range s.unmatched {
		st.Unmatched = append(st.Unmatched, *u)
	}
	sort.Slice(st.Unmatched, func(i, j int) bool { return st.Unmatched[i].Last.After(st.Unmatched[j].Last) })
	if !s.started.IsZero() {
		st.StartedAt = s.started
		st.ExpiresAt = s.expires
	}
	return st
}

// Entries returns copies of all entries with an ID greater than sinceID.
func (s *TraceStore) Entries(sinceID int64) []TraceEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked(time.Now())
	result := make([]TraceEntry, 0, len(s.entries))
	for _, e := range s.entries {
		if e.ID > sinceID {
			result = append(result, *e)
		}
	}
	return result
}

// matches checks the filter. If the request doesn't match, the reason is
// returned.
func (s *TraceStore) matches(hostname string, client netip.Addr) (ok bool, reason string) {
	if !s.hostnames[hostname] {
		return false, "hostname not selected"
	}
	if len(s.clients) == 0 {
		return true, ""
	}
	for _, p := range s.clients {
		if p.Contains(client) {
			return true, ""
		}
	}
	return false, "client address not in filter"
}

func (s *TraceStore) noteUnmatchedLocked(now time.Time, hostname, client, reason string) {
	key := hostname + "|" + client
	u := s.unmatched[key]
	if u == nil {
		if len(s.unmatched) >= traceMaxUnmatched {
			// drop the least recently seen
			var oldest string
			for k, v := range s.unmatched {
				if oldest == "" || v.Last.Before(s.unmatched[oldest].Last) {
					oldest = k
				}
			}
			delete(s.unmatched, oldest)
		}
		u = &TraceSeen{Hostname: hostname, Client: client, Reason: reason}
		s.unmatched[key] = u
	}
	u.Count++
	u.Last = now
	u.Reason = reason
}

// begin registers a new pending entry, if the request is to be traced.
func (s *TraceStore) begin(c *gin.Context) *TraceEntry {
	now := time.Now()
	hostname := normalizeTraceHostname(c.Request.Host)

	var client netip.Addr
	if host, _, err := net.SplitHostPort(c.Request.RemoteAddr); err == nil {
		client, _ = netip.ParseAddr(host)
	}
	client = client.Unmap()

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.activeLocked(now) {
		return nil
	}
	s.seen++
	if ok, reason := s.matches(hostname, client); !ok {
		s.noteUnmatchedLocked(now, hostname, client.String(), reason)
		return nil
	}

	r := c.Request
	e := &TraceEntry{
		ID:             s.nextID,
		Time:           now,
		Hostname:       hostname,
		Client:         client.String(),
		Method:         r.Method,
		URI:            maskTraceURI(r.RequestURI),
		Proto:          r.Proto,
		RequestHeaders: maskTraceHeaders(r.Header),
		Pending:        true,
	}
	s.nextID++
	if r.TLS != nil {
		e.TLS = describeTLS(r)
	}
	e.size = entrySize(e)
	s.entries = append(s.entries, e)
	s.bytes += e.size
	s.evictLocked()
	return e
}

func (s *TraceStore) evictLocked() {
	drop := 0
	for drop < len(s.entries)-1 && (len(s.entries)-drop > traceMaxEntries || s.bytes > traceMaxBytes) {
		s.bytes -= s.entries[drop].size
		drop++
	}
	if drop > 0 {
		s.entries = append([]*TraceEntry(nil), s.entries[drop:]...)
	}
}

// Middleware returns a gin middleware recording the matching requests. It
// must be installed before the authentication, so that the redirects and
// denials are recorded, too.
func (s *TraceStore) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		entry := s.begin(c)
		if entry == nil {
			c.Next()
			return
		}

		start := time.Now()
		w := &traceStoreWriter{ResponseWriter: c.Writer}
		w.onHijack = func() {
			s.mu.Lock()
			entry.Upgraded = true
			entry.Status = http.StatusSwitchingProtocols
			s.mu.Unlock()
		}
		c.Writer = w

		defer func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			entry.Pending = false
			entry.DurationMs = time.Since(start).Milliseconds()
			if !entry.Upgraded {
				entry.Status = c.Writer.Status()
			}
			entry.ResponseHeaders = maskTraceHeaders(c.Writer.Header())
			if cls, ok := c.Get("metric_classification"); ok {
				entry.Classification, _ = cls.(string)
			}
			if a, ok := c.Get("trace_auth"); ok {
				entry.Auth, _ = a.(string)
			}
			s.bytes -= entry.size
			entry.size = entrySize(entry)
			s.bytes += entry.size
			s.evictLocked()
		}()

		c.Next()
	}
}

// traceStoreWriter notes when the connection is taken over (WebSocket).
type traceStoreWriter struct {
	gin.ResponseWriter
	onHijack func()
}

func (w *traceStoreWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := w.ResponseWriter.Hijack()
	if err == nil {
		w.onHijack()
	}
	return conn, rw, err
}

func describeTLS(r *http.Request) string {
	var parts []string
	switch r.TLS.Version {
	case 0x0301:
		parts = append(parts, "TLS1.0")
	case 0x0302:
		parts = append(parts, "TLS1.1")
	case 0x0303:
		parts = append(parts, "TLS1.2")
	case 0x0304:
		parts = append(parts, "TLS1.3")
	}
	if r.TLS.NegotiatedProtocol != "" {
		parts = append(parts, r.TLS.NegotiatedProtocol)
	}
	if r.TLS.DidResume {
		parts = append(parts, "resumed")
	}
	if len(r.TLS.VerifiedChains) > 0 && len(r.TLS.VerifiedChains[0]) > 0 {
		parts = append(parts, "mtls:"+r.TLS.VerifiedChains[0][0].Subject.CommonName)
	}
	return strings.Join(parts, " ")
}

func entrySize(e *TraceEntry) int {
	n := 256 + len(e.URI) + len(e.Hostname) + len(e.TLS)
	for _, h := range e.RequestHeaders {
		n += len(h.Name) + len(h.Value) + 32
	}
	for _, h := range e.ResponseHeaders {
		n += len(h.Name) + len(h.Value) + 32
	}
	return n
}

// --- masking -----------------------------------------------------------------

var sensitiveParam = regexp.MustCompile(`(?i)secret|token|code|key|pass|auth|session|state|nonce|sig`)

// maskTraceQuery masks the values of sensitive query parameters.
func maskTraceQuery(query string) string {
	if query == "" {
		return query
	}
	parts := strings.Split(query, "&")
	for i, part := range parts {
		name, value, hasValue := strings.Cut(part, "=")
		if !hasValue {
			continue
		}
		if n, err := url.QueryUnescape(name); err == nil {
			name = n
		}
		if sensitiveParam.MatchString(name) {
			parts[i] = part[:strings.Index(part, "=")+1] + fmt.Sprintf("<%d bytes>", len(value))
		}
	}
	return strings.Join(parts, "&")
}

// maskTraceURI masks secrets in a request URI or Location/Referer value:
// the path segment following "/secret/" and sensitive query parameters.
func maskTraceURI(uri string) string {
	path, query, hasQuery := strings.Cut(uri, "?")
	if i := strings.Index(path, "/secret/"); i >= 0 {
		rest := path[i+len("/secret/"):]
		secret, tail, _ := strings.Cut(rest, "/")
		if tail != "" || strings.HasSuffix(rest, "/") {
			tail = "/" + tail
		}
		path = path[:i] + "/secret/" + fmt.Sprintf("<%d bytes>", len(secret)) + tail
	}
	if hasQuery {
		return path + "?" + maskTraceQuery(query)
	}
	return path
}

func maskCookieHeader(value string) string {
	parts := strings.Split(value, ";")
	for i, part := range parts {
		name, val, hasValue := strings.Cut(strings.TrimSpace(part), "=")
		if hasValue {
			parts[i] = fmt.Sprintf("%s=<%d bytes>", name, len(val))
		}
	}
	return strings.Join(parts, "; ")
}

// maskSetCookieHeader masks the value of a Set-Cookie header, but keeps the
// attributes (Max-Age, Expires, ...), as they are important for debugging.
func maskSetCookieHeader(value string) string {
	first, attrs, hasAttrs := strings.Cut(value, ";")
	name, val, hasValue := strings.Cut(first, "=")
	if hasValue {
		first = fmt.Sprintf("%s=<%d bytes>", name, len(val))
	}
	if hasAttrs {
		return first + ";" + attrs
	}
	return first
}

func maskTraceHeaderValue(name, value string) string {
	switch http.CanonicalHeaderKey(name) {
	case "Cookie":
		value = maskCookieHeader(value)
	case "Set-Cookie":
		value = maskSetCookieHeader(value)
	case "Authorization", "Proxy-Authorization":
		scheme, rest, found := strings.Cut(value, " ")
		if found {
			value = fmt.Sprintf("%s <%d bytes>", scheme, len(rest))
		} else {
			value = fmt.Sprintf("<%d bytes>", len(value))
		}
	case "Location", "Referer", "Content-Location", "Origin":
		value = maskTraceURI(value)
	}
	if len(value) > traceMaxValueLength {
		value = value[:traceMaxValueLength] + "…"
	}
	return value
}

func maskTraceHeaders(header http.Header) []TraceHeader {
	names := make([]string, 0, len(header))
	for name := range header {
		names = append(names, name)
	}
	sort.Strings(names)
	result := make([]TraceHeader, 0, len(names))
	for _, name := range names {
		for _, value := range header[name] {
			result = append(result, TraceHeader{Name: name, Value: maskTraceHeaderValue(name, value)})
		}
	}
	return result
}
