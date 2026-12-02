package native

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

const maxEmbedRespBytes = 64 << 20

type HTTPEmbedder struct {
	config EmbeddingConfig
	client *http.Client
}

var _ Embedder = (*HTTPEmbedder)(nil)

func NewHTTPEmbedder(cfg EmbeddingConfig) *HTTPEmbedder {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	return &HTTPEmbedder{config: cfg, client: &http.Client{Timeout: cfg.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func (e *HTTPEmbedder) Info() EmbeddingSpaceInfo {
	c := e.config
	info := EmbeddingSpaceInfo{Provider: c.Provider, Model: c.Model, Dims: c.Dims, MRLSupported: c.MRLSupported, Egress: EmbeddingEgressDisabled}
	if c.BaseURL == "" || c.Model == "" {
		return info
	}
	endpoint, err := url.Parse(c.BaseURL)
	if err != nil {
		return info
	}
	info.Egress = EmbeddingEgressRemote
	host := endpoint.Hostname()
	if strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback() {
		info.Egress = EmbeddingEgressLocal
	}
	if info.Provider == "" {
		info.Provider = strings.TrimRight(c.BaseURL, "/")
	}
	return info
}
func (e *HTTPEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	c := e.config
	if c.BaseURL == "" || c.Model == "" {
		return nil, ErrEmbedderUnavailable
	}
	if len(texts) == 0 {
		return [][]float32{}, nil
	}
	endpoint, err := url.Parse(c.BaseURL)
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.User != nil {
		return nil, errors.New("invalid embedding endpoint")
	}
	endpoint.Path = strings.TrimRight(endpoint.Path, "/")
	if endpoint.Path == "" {
		endpoint.Path = "/v1"
	}
	if !strings.HasSuffix(endpoint.Path, "/embeddings") {
		endpoint.Path += "/embeddings"
	}
	key := c.APIKey
	if key == "" && c.APIKeyFile != "" {
		key, err = readPrivateKeyFile(c.APIKeyFile)
		if err != nil {
			return nil, err
		}
	}
	body, err := json.Marshal(struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}{c.Model, texts})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, embeddingTransportError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode >= 500 && resp.StatusCode < 600) {
		return nil, fmt.Errorf("%w: HTTP %d", ErrEmbedderUnavailable, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embeddings HTTP %d", resp.StatusCode)
	}
	var reply struct {
		Model string `json:"model"`
		Data  []struct {
			Index  *int       `json:"index"`
			Vector []*float32 `json:"embedding"`
		} `json:"data"`
	}
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, maxEmbedRespBytes+1))
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: read embeddings response: %w", ErrEmbedderUnavailable, err)
	}
	if len(responseBody) > maxEmbedRespBytes {
		return nil, errors.New("embeddings response exceeds size limit")
	}
	if err := json.Unmarshal(responseBody, &reply); err != nil {
		return nil, err
	}
	if reply.Model != c.Model {
		return nil, errors.New("embedding model mismatch")
	}
	if len(reply.Data) != len(texts) {
		return nil, errors.New("embedding count mismatch")
	}
	vectors := make([][]float32, len(texts))
	for _, item := range reply.Data {
		if item.Index == nil || *item.Index < 0 || *item.Index >= len(texts) || vectors[*item.Index] != nil {
			return nil, errors.New("invalid embedding index")
		}
		vector := make([]float32, len(item.Vector))
		for i, value := range item.Vector {
			if value == nil {
				return nil, errors.New("null embedding element")
			}
			vector[i] = *value
		}
		vectors[*item.Index] = vector
	}
	return validateEmbeddings(vectors, len(texts), e.Info())
}

func readPrivateKeyFile(path string) (string, error) {
	const maxKeySize = 4 << 10
	valid := func(info os.FileInfo) bool {
		return info.Mode() == 0o600 && info.Size() >= 1 && info.Size() <= maxKeySize
	}
	initial, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !valid(initial) {
		return "", errors.New("embedding key must be a private regular file within the size limit")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !valid(info) || !os.SameFile(initial, info) {
		return "", errors.New("embedding key must be a private regular file within the size limit")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxKeySize+1))
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(data))
	if len(data) > maxKeySize || key == "" || strings.ContainsFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return "", errors.New("invalid embedding key")
	}
	return key, nil
}

func embeddingTransportError(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	var op *net.OpError
	var dns *net.DNSError
	var network net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &op) || errors.As(err, &dns) || errors.As(err, &network) && network.Timeout() {
		return fmt.Errorf("%w: %w", ErrEmbedderUnavailable, err)
	}
	return err
}

func vectorNorm(vector []float32) (float64, error) {
	var norm float64
	for _, value := range vector {
		f := float64(value)
		if math.IsInf(f, 0) || math.IsNaN(f) {
			return 0, errors.New("non-finite embedding element")
		}
		norm += f * f
	}
	norm = math.Sqrt(norm)
	if norm <= 1e-9 {
		return 0, errors.New("zero-norm embedding")
	}
	return norm, nil
}

func validateEmbeddings(vectors [][]float32, count int, info EmbeddingSpaceInfo) ([][]float32, error) {
	if len(vectors) != count {
		return nil, errors.New("embedding count mismatch")
	}
	if count == 0 {
		return vectors, nil
	}
	originalDims := len(vectors[0])
	for _, vector := range vectors {
		if len(vector) != originalDims {
			return nil, errors.New("inconsistent embedding dimensions")
		}
		if _, err := vectorNorm(vector); err != nil {
			return nil, err
		}
	}
	dims := originalDims
	if info.Dims > 0 && info.Dims != dims {
		if !info.MRLSupported || info.Dims > dims {
			return nil, errors.New("embedding dimension mismatch")
		}
		dims = info.Dims
	}
	if _, err := vecTable(dims); err != nil {
		return nil, err
	}
	if dims == originalDims {
		return vectors, nil
	}
	out := make([][]float32, len(vectors))
	for i, vector := range vectors {
		clipped := vector[:dims]
		norm, err := vectorNorm(clipped)
		if err != nil {
			return nil, err
		}
		out[i] = make([]float32, dims)
		for j, value := range clipped {
			out[i][j] = float32(float64(value) / norm)
		}
	}
	return out, nil
}
