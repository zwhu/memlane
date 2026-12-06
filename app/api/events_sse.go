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

	"github.com/zwhu/memlane/internal/controlplane"
)

const (
	defaultSSEInitialBackoff = 500 * time.Millisecond
	defaultSSEMaxBackoff     = 30 * time.Second
	defaultSSEMaxLineBytes   = 64 * 1024
)

type GatewayEvent struct {
	Seq         uint64 `json:"seq"`
	DaemonEpoch string `json:"daemon_epoch"`
	Kind        string `json:"kind"`
	ProjectID   string `json:"project_id,omitempty"`
	DatasetID   string `json:"dataset_id,omitempty"`
	RawID       string `json:"-"`
}

type EventConnected struct {
	DaemonEpoch string `json:"daemon_epoch"`
	HeadSeq     uint64 `json:"head_seq"`
}

type EventResync struct {
	DaemonEpoch string `json:"daemon_epoch"`
	HeadSeq     uint64 `json:"head_seq"`
	Reason      string `json:"reason"`
}

type EventStreamConfig struct {
	BaseURL             string
	ManagementToken     string
	ManagementTokenFile string
	HTTPClient          *http.Client

	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	MaxLineBytes   int

	OnConnected    func(EventConnected)
	OnDisconnected func()
	OnEvent        func(GatewayEvent)
	OnResync       func(EventResync)
}

type EventStreamClient struct {
	baseURL        string
	token          string
	tokenFile      string
	http           *http.Client
	initialBackoff time.Duration
	maxBackoff     time.Duration
	maxLineBytes   int

	onConnected    func(EventConnected)
	onDisconnected func()
	onEvent        func(GatewayEvent)
	onResync       func(EventResync)

	mu          sync.Mutex
	lastEventID string
	lastEpoch   string
}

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
	maxLineBytes := cfg.MaxLineBytes
	if maxLineBytes <= 0 {
		maxLineBytes = defaultSSEMaxLineBytes
	}
	return &EventStreamClient{
		baseURL: u.Scheme + "://" + u.Host, token: token, tokenFile: strings.TrimSpace(cfg.ManagementTokenFile),
		http: &hc, initialBackoff: initialBackoff, maxBackoff: maxBackoff, maxLineBytes: maxLineBytes,
		onConnected: cfg.OnConnected, onDisconnected: cfg.OnDisconnected, onEvent: cfg.OnEvent, onResync: cfg.OnResync,
	}, nil
}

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

func (c *EventStreamClient) LastEventID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastEventID
}

func (c *EventStreamClient) Run(ctx context.Context) {
	if ctx == nil {
		return
	}
	backoff := c.initialBackoff
	for ctx.Err() == nil {
		healthy := c.connectOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if c.onDisconnected != nil {
			c.onDisconnected()
		}
		if healthy {
			backoff = c.initialBackoff
		}
		if !sleepWithContext(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, c.maxBackoff)
	}
}

func (c *EventStreamClient) resolveToken() (string, error) {
	if c.token != "" {
		return c.token, nil
	}
	if c.tokenFile != "" {
		return controlplane.ReadPrivateToken(c.tokenFile, 1, true)
	}
	return "", nil
}

func (c *EventStreamClient) connectOnce(ctx context.Context) bool {
	token, err := c.resolveToken()
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/events", nil)
	if err != nil {
		return false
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
		return false
	}
	defer resp.Body.Close()
	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(ct, "text/event-stream") {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false
	}
	return c.consumeStream(ctx, resp.Body)
}

type sseFrame struct{ id, event, data string }

func (c *EventStreamClient) consumeStream(ctx context.Context, body io.Reader) bool {
	reader, started := bufio.NewReader(body), time.Now()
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
		frame, dataLines = sseFrame{}, dataLines[:0]

		switch cur.event {
		case "connected":
			var conn EventConnected
			if cur.data != "" {
				_ = json.Unmarshal([]byte(cur.data), &conn)
			}
			sawConnected = true
			c.mu.Lock()
			prevEpoch, prevID := c.lastEpoch, c.lastEventID
			if prevEpoch == "" && conn.DaemonEpoch != "" {
				c.lastEpoch = conn.DaemonEpoch
			}
			if prevID == "" && conn.DaemonEpoch != "" {
				c.lastEventID = fmt.Sprintf("%s:%d", conn.DaemonEpoch, conn.HeadSeq)
			}
			c.mu.Unlock()
			if prevEpoch != "" && conn.DaemonEpoch != "" && conn.DaemonEpoch != prevEpoch {
				pendingEpochResync = &EventResync{DaemonEpoch: conn.DaemonEpoch, HeadSeq: conn.HeadSeq, Reason: "daemon_epoch_changed"}
			}
			if c.onConnected != nil {
				c.onConnected(conn)
			}
		case "resync_required":
			var resync EventResync
			if cur.data != "" {
				_ = json.Unmarshal([]byte(cur.data), &resync)
			}
			pendingEpochResync, sawPayload = nil, true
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
			if cur.data != "" && json.Unmarshal([]byte(cur.data), &ev) != nil {
				return
			}
			if ev.Kind == "" {
				ev.Kind = cur.event
			}
			ev.RawID, sawPayload = cur.id, true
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
			return sawConnected
		}
		line, err := readBoundedLine(reader, c.maxLineBytes)
		if err != nil {
			if len(line) > 0 {
				parseSSELine(line, &frame, &dataLines)
			}
			dispatch()
			flushPendingEpochResync()
			return sawConnected && (sawPayload || time.Since(started) >= c.initialBackoff)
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
		field, value = line, ""
	} else {
		value = strings.TrimPrefix(value, " ")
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
		if err != nil || !isPrefix {
			return b.String(), err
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
