package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	defaultSSEInitialBackoff        = 500 * time.Millisecond
	defaultSSEMaxBackoff            = 30 * time.Second
	defaultSSEDisconnectThreshold   = 3
	defaultSSEPollInterval          = 5 * time.Second
	defaultSSEFallbackRetryInterval = 30 * time.Second
	defaultSSEMaxLineBytes          = 64 * 1024
)

var errSSEUnsupported = errors.New("sse endpoint unsupported")

// GatewayEvent is a redacted real-time change notification received from GET /api/events.
type GatewayEvent struct {
	Seq         uint64 `json:"seq"`
	DaemonEpoch string `json:"daemon_epoch"`
	Kind        string `json:"kind"`
	ProjectID   string `json:"project_id,omitempty"`
	DatasetID   string `json:"dataset_id,omitempty"`
	RawID       string `json:"-"`
}

// EventConnected is the initial handshake frame emitted on GET /api/events.
type EventConnected struct {
	DaemonEpoch string `json:"daemon_epoch"`
	HeadSeq     uint64 `json:"head_seq"`
}

// EventResync signals that the client missed events or crossed a daemon epoch boundary
// and must perform a full state resynchronization.
type EventResync struct {
	DaemonEpoch string `json:"daemon_epoch"`
	HeadSeq     uint64 `json:"head_seq"`
	Reason      string `json:"reason"`
}

// EventStreamConfig configures an authenticated SSE client with automatic Last-Event-ID
// replay, exponential backoff reconnection, and polling fallback.
type EventStreamConfig struct {
	BaseURL             string
	ManagementToken     string
	ManagementTokenFile string
	HTTPClient          *http.Client

	InitialBackoff        time.Duration
	MaxBackoff            time.Duration
	DisconnectThreshold   int
	PollInterval          time.Duration
	FallbackRetryInterval time.Duration
	MaxLineBytes          int

	OnConnected  func(EventConnected)
	OnEvent      func(GatewayEvent)
	OnResync     func(EventResync)
	OnPoll       func(context.Context)
	OnModeChange func(fallback bool, reason string)
}

// EventStreamClient maintains an authenticated SSE connection to GET /api/events,
// falls back to polling when SSE is unsupported or repeatedly unavailable, and
// probes periodically to recover SSE.
type EventStreamClient struct {
	baseURL               string
	token                 string
	tokenFile             string
	http                  *http.Client
	initialBackoff        time.Duration
	maxBackoff            time.Duration
	disconnectThreshold   int
	pollInterval          time.Duration
	fallbackRetryInterval time.Duration
	maxLineBytes          int

	onConnected  func(EventConnected)
	onEvent      func(GatewayEvent)
	onResync     func(EventResync)
	onPoll       func(context.Context)
	onModeChange func(fallback bool, reason string)

	mu          sync.Mutex
	lastEventID string
	lastEpoch   string
	inFallback  bool
}

// NewEventStreamClient validates cfg and creates an EventStreamClient.
func NewEventStreamClient(cfg EventStreamConfig) (*EventStreamClient, error) {
	u, err := url.Parse(strings.TrimSpace(cfg.BaseURL))
	if err != nil || !isLoopbackOrigin(u) {
		return nil, errors.New("gateway URL must be a loopback HTTP or HTTPS origin")
	}
	token := strings.TrimSpace(cfg.ManagementToken)
	if strings.ContainsFunc(token, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return nil, errors.New("invalid gateway credential")
	}

	var hc http.Client
	if cfg.HTTPClient != nil {
		hc = *cfg.HTTPClient
	}
	// Long-lived SSE streams must not be aborted by a per-request timeout;
	// cancellation is driven by the caller's context.
	hc.Timeout = 0
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	initialBackoff := cfg.InitialBackoff
	if initialBackoff <= 0 {
		initialBackoff = defaultSSEInitialBackoff
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultSSEMaxBackoff
	}
	if maxBackoff < initialBackoff {
		maxBackoff = initialBackoff
	}
	disconnectThreshold := cfg.DisconnectThreshold
	if disconnectThreshold <= 0 {
		disconnectThreshold = defaultSSEDisconnectThreshold
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultSSEPollInterval
	}
	fallbackRetry := cfg.FallbackRetryInterval
	if fallbackRetry <= 0 {
		fallbackRetry = defaultSSEFallbackRetryInterval
	}
	maxLineBytes := cfg.MaxLineBytes
	if maxLineBytes <= 0 {
		maxLineBytes = defaultSSEMaxLineBytes
	}

	return &EventStreamClient{
		baseURL:               u.Scheme + "://" + u.Host,
		token:                 token,
		tokenFile:             strings.TrimSpace(cfg.ManagementTokenFile),
		http:                  &hc,
		initialBackoff:        initialBackoff,
		maxBackoff:            maxBackoff,
		disconnectThreshold:   disconnectThreshold,
		pollInterval:          pollInterval,
		fallbackRetryInterval: fallbackRetry,
		maxLineBytes:          maxLineBytes,
		onConnected:           cfg.OnConnected,
		onEvent:               cfg.OnEvent,
		onResync:              cfg.OnResync,
		onPoll:                cfg.OnPoll,
		onModeChange:          cfg.OnModeChange,
	}, nil
}

// NewEventStream creates an EventStreamClient sharing the Client's origin, token, and transport.
func (c *Client) NewEventStream(cfg EventStreamConfig) (*EventStreamClient, error) {
	if strings.TrimSpace(cfg.BaseURL) == "" {
		cfg.BaseURL = c.baseURL
	}
	if strings.TrimSpace(cfg.ManagementToken) == "" && strings.TrimSpace(cfg.ManagementTokenFile) == "" {
		cfg.ManagementToken = c.token
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = c.http
	}
	return NewEventStreamClient(cfg)
}

// InFallback reports whether the client is currently operating in polling fallback mode.
func (c *EventStreamClient) InFallback() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inFallback
}

// LastEventID returns the most recently tracked SSE event identifier.
func (c *EventStreamClient) LastEventID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastEventID
}

// Run streams events from GET /api/events until ctx is cancelled, automatically
// reconnecting with Last-Event-ID and falling back to polling when needed.
func (c *EventStreamClient) Run(ctx context.Context) {
	if ctx == nil {
		return
	}
	backoff := c.initialBackoff
	consecutiveFailures := 0

	for {
		if ctx.Err() != nil {
			return
		}
		res := c.connectOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(res.err, errSSEUnsupported) {
			consecutiveFailures = c.disconnectThreshold
			c.setFallback(true, "sse_unsupported")
			c.runFallbackLoop(ctx)
			continue
		}
		if res.healthy {
			consecutiveFailures = 0
			backoff = c.initialBackoff
		} else {
			consecutiveFailures++
		}
		if c.InFallback() || consecutiveFailures >= c.disconnectThreshold {
			c.setFallback(true, "disconnect_threshold")
			c.runFallbackLoop(ctx)
			continue
		}
		if !sleepWithContext(ctx, backoff) {
			return
		}
		backoff *= 2
		if backoff > c.maxBackoff {
			backoff = c.maxBackoff
		}
	}
}

type sseConnectResult struct {
	healthy bool
	err     error
}

func (c *EventStreamClient) resolveToken() (string, error) {
	if c.token != "" {
		return c.token, nil
	}
	if c.tokenFile != "" {
		return readToken(c.tokenFile)
	}
	return "", nil
}

func (c *EventStreamClient) setFallback(fallback bool, reason string) {
	c.mu.Lock()
	changed := c.inFallback != fallback
	c.inFallback = fallback
	c.mu.Unlock()
	if changed && c.onModeChange != nil {
		c.onModeChange(fallback, reason)
	}
}

func (c *EventStreamClient) runFallbackLoop(ctx context.Context) {
	pollTicker := time.NewTicker(c.pollInterval)
	defer pollTicker.Stop()
	retryTimer := time.NewTimer(c.fallbackRetryInterval)
	defer retryTimer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-retryTimer.C:
			return
		case <-pollTicker.C:
			if c.onPoll != nil && ctx.Err() == nil {
				c.onPoll(ctx)
			}
		}
	}
}

func (c *EventStreamClient) connectOnce(ctx context.Context) sseConnectResult {
	token, err := c.resolveToken()
	if err != nil {
		return sseConnectResult{err: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/events", nil)
	if err != nil {
		return sseConnectResult{err: err}
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Memlane-Token", token)
	}
	if lastID := c.LastEventID(); lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return sseConnectResult{err: err}
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return sseConnectResult{err: errSSEUnsupported}
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return sseConnectResult{err: fmt.Errorf("sse status %d", resp.StatusCode)}
	}
	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if !strings.HasPrefix(ct, "text/event-stream") {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return sseConnectResult{err: errSSEUnsupported}
	}

	return c.consumeStream(ctx, resp.Body)
}

type sseFrame struct {
	id    string
	event string
	data  string
}

func (c *EventStreamClient) consumeStream(ctx context.Context, body io.Reader) sseConnectResult {
	reader := bufio.NewReader(body)
	started := time.Now()
	var (
		frame              sseFrame
		dataLines          []string
		sawConnected       bool
		sawPayload         bool
		pendingEpochResync *EventResync
	)

	flushPendingEpochResync := func() {
		if pendingEpochResync == nil {
			return
		}
		resync := *pendingEpochResync
		pendingEpochResync = nil
		c.mu.Lock()
		if resync.DaemonEpoch != "" {
			c.lastEpoch = resync.DaemonEpoch
			c.lastEventID = fmt.Sprintf("%s:%d", resync.DaemonEpoch, resync.HeadSeq)
		}
		c.mu.Unlock()
		if c.onResync != nil {
			c.onResync(resync)
		}
	}

	dispatch := func() {
		if frame.id == "" && frame.event == "" && len(dataLines) == 0 {
			return
		}
		frame.data = strings.Join(dataLines, "\n")
		cur := frame
		frame = sseFrame{}
		dataLines = dataLines[:0]

		switch cur.event {
		case "connected":
			var conn EventConnected
			if cur.data != "" {
				_ = json.Unmarshal([]byte(cur.data), &conn)
			}
			sawConnected = true
			c.setFallback(false, "sse_connected")

			c.mu.Lock()
			prevEpoch := c.lastEpoch
			prevID := c.lastEventID
			if prevEpoch == "" && conn.DaemonEpoch != "" {
				c.lastEpoch = conn.DaemonEpoch
			}
			if prevID == "" && conn.DaemonEpoch != "" {
				c.lastEventID = fmt.Sprintf("%s:%d", conn.DaemonEpoch, conn.HeadSeq)
			}
			c.mu.Unlock()

			if prevEpoch != "" && conn.DaemonEpoch != "" && conn.DaemonEpoch != prevEpoch {
				pendingEpochResync = &EventResync{
					DaemonEpoch: conn.DaemonEpoch,
					HeadSeq:     conn.HeadSeq,
					Reason:      "daemon_epoch_changed",
				}
			}
			if c.onConnected != nil {
				c.onConnected(conn)
			}
		case "resync_required":
			var resync EventResync
			if cur.data != "" {
				_ = json.Unmarshal([]byte(cur.data), &resync)
			}
			pendingEpochResync = nil
			sawPayload = true
			c.mu.Lock()
			if resync.DaemonEpoch != "" {
				c.lastEpoch = resync.DaemonEpoch
				c.lastEventID = fmt.Sprintf("%s:%d", resync.DaemonEpoch, resync.HeadSeq)
			} else if cur.id != "" {
				c.lastEventID = cur.id
			}
			c.mu.Unlock()
			if c.onResync != nil {
				c.onResync(resync)
			}
		default:
			flushPendingEpochResync()
			var ev GatewayEvent
			if cur.data != "" {
				if err := json.Unmarshal([]byte(cur.data), &ev); err != nil {
					return
				}
			}
			if ev.Kind == "" {
				ev.Kind = cur.event
			}
			ev.RawID = cur.id
			sawPayload = true
			c.mu.Lock()
			if cur.id != "" {
				c.lastEventID = cur.id
			} else if ev.DaemonEpoch != "" && ev.Seq > 0 {
				c.lastEventID = fmt.Sprintf("%s:%d", ev.DaemonEpoch, ev.Seq)
			}
			if ev.DaemonEpoch != "" {
				c.lastEpoch = ev.DaemonEpoch
			}
			c.mu.Unlock()
			if c.onEvent != nil {
				c.onEvent(ev)
			}
		}
	}

	for {
		if ctx.Err() != nil {
			return sseConnectResult{healthy: sawConnected, err: ctx.Err()}
		}
		line, err := readBoundedLine(reader, c.maxLineBytes)
		if err != nil {
			if len(line) > 0 {
				parseSSELine(line, &frame, &dataLines)
			}
			dispatch()
			flushPendingEpochResync()
			healthy := sawConnected && (sawPayload || time.Since(started) >= c.initialBackoff)
			return sseConnectResult{healthy: healthy, err: err}
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			dispatch()
			continue
		}
		parseSSELine(line, &frame, &dataLines)
	}
}

func parseSSELine(line string, frame *sseFrame, dataLines *[]string) {
	if strings.HasPrefix(line, ":") {
		return
	}
	field, value, found := strings.Cut(line, ":")
	if !found {
		field = line
		value = ""
	} else if strings.HasPrefix(value, " ") {
		value = value[1:]
	}
	switch field {
	case "id":
		if !strings.ContainsRune(value, '\x00') {
			frame.id = value
		}
	case "event":
		frame.event = value
	case "data":
		*dataLines = append(*dataLines, value)
	}
}

func readBoundedLine(r *bufio.Reader, maxBytes int) (string, error) {
	var b strings.Builder
	for {
		chunk, isPrefix, err := r.ReadLine()
		if len(chunk) > 0 {
			if b.Len()+len(chunk) > maxBytes {
				return "", errors.New("sse line exceeds maximum length")
			}
			b.Write(chunk)
		}
		if err != nil {
			return b.String(), err
		}
		if !isPrefix {
			return b.String(), nil
		}
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
