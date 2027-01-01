package apiclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/haloydev/haloy/internal/constants"
	"github.com/haloydev/haloy/internal/helpers"
)

var ErrNotFound = errors.New("resource not found")

// APIClient handles communication with the haloy API
type APIClient struct {
	client   *http.Client
	baseURL  string
	apiToken string

	healthy          atomic.Bool   // set once a health check has succeeded
	rateLimitBackoff time.Duration // first wait after a 429, doubled each retry
}

const (
	rateLimitMaxRetries     = 3
	rateLimitInitialBackoff = time.Second
)

func New(url, token string) (*APIClient, error) {
	return NewWithTimeout(url, token, 30*time.Second)
}

func NewWithTimeout(url, token string, timeout time.Duration) (*APIClient, error) {
	normalizedUrl, err := helpers.NormalizeServerURL(url)
	if err != nil {
		return nil, fmt.Errorf("failed to normalize url: %w", err)
	}
	serverUrl := helpers.BuildServerURL(normalizedUrl)

	cli := &APIClient{
		client: &http.Client{
			CheckRedirect: refuseRedirect,
			Transport: &http.Transport{
				DialContext:           newDialer(serverUrl).DialContext,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: timeout,
				ExpectContinueTimeout: 1 * time.Second,
				MaxIdleConns:          10,
				IdleConnTimeout:       90 * time.Second,
			},
		},
		baseURL:          serverUrl,
		apiToken:         token,
		rateLimitBackoff: rateLimitInitialBackoff,
	}

	return cli, nil
}

// newDialer returns the dialer for requests to baseURL. Requests carry the API
// token, so plain HTTP is limited to private addresses.
func newDialer(baseURL string) *net.Dialer {
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	if strings.HasPrefix(baseURL, "http://") {
		dialer.Control = helpers.RequirePrivateAddr
	}
	return dialer
}

// refuseRedirect rejects every redirect. The API never redirects, and following
// one could send the API token over plain HTTP: Go keeps the Authorization
// header when only the scheme or port changes.
func refuseRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("refusing redirect to %s://%s; the server address must point directly to the Haloy API", req.URL.Scheme, req.URL.Host)
}

func (c *APIClient) setAuthHeader(req *http.Request) {
	if c.apiToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiToken)
	}
}

// doRetryRateLimited sends the request built by newRequest, and sends it again
// after a wait if the server answers 429. That is safe for any method: the
// server's rate limiter rejects a request before its handler runs. newRequest is
// called for every attempt, so that each one gets a fresh body.
func (c *APIClient) doRetryRateLimited(ctx context.Context, newRequest func() (*http.Request, error)) (*http.Response, error) {
	backoff := c.rateLimitBackoff
	for attempt := 0; ; attempt++ {
		req, err := newRequest()
		if err != nil {
			return nil, err
		}
		resp, err := c.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("failed to send request: %w", err)
		}
		if resp.StatusCode != http.StatusTooManyRequests || attempt == rateLimitMaxRetries {
			return resp, nil
		}
		resp.Body.Close()

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

// ensureHealthy checks that the server is available, until a check succeeds.
// Repeating the check before every request would use up the rate limit.
func (c *APIClient) ensureHealthy(ctx context.Context) error {
	if c.healthy.Load() {
		return nil
	}
	if err := c.HealthCheck(ctx); err != nil {
		return fmt.Errorf("server not available at %s: %w", c.baseURL, err)
	}
	c.healthy.Store(true)
	return nil
}

func (c *APIClient) HealthCheck(ctx context.Context) error {
	// Health endpoint doesn't require auth
	resp, err := c.doRetryRateLimited(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", c.baseURL+"/health", nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create health check request: %w", err)
		}
		return req, nil
	})
	if err != nil {
		return fmt.Errorf("server not reachable: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("server returned status %d", resp.StatusCode)
	}

	return nil
}

func (c *APIClient) Get(ctx context.Context, path string, v any) error {
	if err := c.ensureHealthy(ctx); err != nil {
		return err
	}

	url := fmt.Sprintf("%s/v1/%s", c.baseURL, path)
	resp, err := c.doRetryRateLimited(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create GET request: %w", err)
		}
		c.setAuthHeader(req)
		return req, nil
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		if resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("authentication failed - check your %s", constants.EnvVarAPIToken)
		}

		if resp.StatusCode == http.StatusNotFound {
			return ErrNotFound
		}

		return fmt.Errorf("GET request failed with status %d", resp.StatusCode)
	}

	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		return fmt.Errorf("failed to decode response: %w", err)
	}

	return nil
}

func (c *APIClient) Post(ctx context.Context, path string, request, response any) error {
	if err := c.ensureHealthy(ctx); err != nil {
		return err
	}

	var jsonData []byte
	var err error

	// Handle nil request for endpoints that don't need request body
	if request != nil {
		jsonData, err = json.Marshal(request)
		if err != nil {
			return fmt.Errorf("failed to marshal request: %w", err)
		}
	}

	url := fmt.Sprintf("%s/v1/%s", c.baseURL, path)
	resp, err := c.doRetryRateLimited(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(jsonData))
		if err != nil {
			return nil, fmt.Errorf("failed to create request: %w", err)
		}

		// Only set Content-Type if we have a request body
		if request != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		c.setAuthHeader(req)
		return req, nil
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		bodyBytes, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			return fmt.Errorf("POST request failed with status %d (unable to read error details: %v)", resp.StatusCode, readErr)
		}

		errorMessage := strings.TrimSpace(string(bodyBytes))
		if errorMessage == "" {
			errorMessage = "no error details provided"
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("authentication failed - check your %s", constants.EnvVarAPIToken)
		}
		return fmt.Errorf("POST request failed with status %d: %s", resp.StatusCode, errorMessage)
	}

	if response != nil {
		if err := json.NewDecoder(resp.Body).Decode(response); err != nil {
			return fmt.Errorf("failed to decode response: %w", err)
		}
	}

	return nil
}

// GetJSON sends a GET request and decodes the JSON response into a new Resp value.
func (c *APIClient) GetJSON[Resp any](ctx context.Context, path string) (Resp, error) {
	var resp Resp
	err := c.Get(ctx, path, &resp)
	return resp, err
}

// PostJSON sends a JSON POST request and decodes the JSON response into a new Resp value.
// Resp is listed first so callers only specify the response type while Req is inferred.
func (c *APIClient) PostJSON[Resp, Req any](ctx context.Context, path string, request Req) (Resp, error) {
	var resp Resp
	err := c.Post(ctx, path, request, &resp)
	return resp, err
}

// PostFile uploads a file using multipart form data.
// The multipart body is streamed from disk so large files are never buffered in memory.
func (c *APIClient) PostFile(ctx context.Context, path, fieldName, filePath string) error {
	if err := c.ensureHealthy(ctx); err != nil {
		return err
	}

	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat file: %w", err)
	}

	// Buffer only the multipart framing, so the total length is known up front.
	// Without a length the server skips its disk space check.
	var framing bytes.Buffer
	writer := multipart.NewWriter(&framing)
	if _, err := writer.CreateFormFile(fieldName, filepath.Base(filePath)); err != nil {
		return fmt.Errorf("failed to create form file: %w", err)
	}
	headerLen := framing.Len()
	if err := writer.Close(); err != nil {
		return fmt.Errorf("failed to close multipart writer: %w", err)
	}
	header, trailer := framing.Bytes()[:headerLen], framing.Bytes()[headerLen:]

	url := fmt.Sprintf("%s/v1/%s", c.baseURL, path)
	resp, err := c.doRetryRateLimited(ctx, func() (*http.Request, error) {
		// Each attempt reads the file through its own offset, as the previous
		// attempt may still be reading when its response arrives.
		content := io.NewSectionReader(file, 0, info.Size())
		body := io.MultiReader(bytes.NewReader(header), content, bytes.NewReader(trailer))
		req, err := http.NewRequestWithContext(ctx, "POST", url, body)
		if err != nil {
			return nil, fmt.Errorf("failed to create request: %w", err)
		}
		req.ContentLength = int64(framing.Len()) + info.Size()

		req.Header.Set("Content-Type", writer.FormDataContentType())
		c.setAuthHeader(req)
		return req, nil
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		bodyBytes, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			return fmt.Errorf("file upload failed with status %d (unable to read error details: %v)", resp.StatusCode, readErr)
		}

		errorMessage := strings.TrimSpace(string(bodyBytes))
		if errorMessage == "" {
			errorMessage = "no error details provided"
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("authentication failed - check your %s", constants.EnvVarAPIToken)
		}
		return fmt.Errorf("file upload failed with status %d: %s", resp.StatusCode, errorMessage)
	}

	return nil
}

// Generic streaming method that handles any SSE endpoint
func (c *APIClient) Stream(ctx context.Context, path string, handler func(data string) bool) error {
	// Create transport that forces HTTP/1.1 to avoid HTTP/2 stream cancellation
	streamingTransport := &http.Transport{
		DialContext:       newDialer(c.baseURL).DialContext,
		ForceAttemptHTTP2: false, // Force HTTP/1.1
		TLSNextProto:      make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
		IdleConnTimeout:   0,     // No idle timeout
		DisableKeepAlives: false, // Keep connections alive
	}
	streamingClient := &http.Client{Timeout: 0, Transport: streamingTransport, CheckRedirect: refuseRedirect}

	url := fmt.Sprintf("%s/v1/%s", c.baseURL, path)
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return fmt.Errorf("failed to create SSE request: %w", err)
	}

	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Connection", "keep-alive")
	c.setAuthHeader(req)

	resp, err := streamingClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to connect to stream: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("authentication failed for stream - check your %s", constants.EnvVarAPIToken)
		}
		bodyBytes, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			return fmt.Errorf("stream returned status %d (unable to read error details: %v)", resp.StatusCode, readErr)
		}
		errorMessage := strings.TrimSpace(string(bodyBytes))
		if errorMessage != "" {
			return fmt.Errorf("stream returned status %d: %s", resp.StatusCode, errorMessage)
		}
		return fmt.Errorf("stream returned status %d", resp.StatusCode)
	}

	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		line := scanner.Text()

		// Skip empty lines and SSE comment lines
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}

		// Parse SSE data lines
		if data, ok := strings.CutPrefix(line, "data: "); ok {

			// Call the handler function to process the data
			shouldStop := handler(data)

			// If handler returns true, stop streaming
			if shouldStop {
				return nil
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("error reading stream: %w", err)
	}

	return nil
}

// NewRequest creates an authenticated request with the base URL and auth header set.
// Callers can customize the request (add headers, etc.) before calling Do.
func (c *APIClient) NewRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	url := fmt.Sprintf("%s/v1/%s", c.baseURL, path)
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	c.setAuthHeader(req)
	return req, nil
}

// Do executes a request using the client's http.Client.
// Use with NewRequest for custom requests that don't fit Get/Post patterns.
func (c *APIClient) Do(req *http.Request) (*http.Response, error) {
	return c.client.Do(req)
}
