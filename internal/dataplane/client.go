// Package dataplane contains the private runtime wire adapter. It deliberately
// keeps instance access material and generated protocol clients out of the
// public ags package contract.
package dataplane

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	filesystemconnect "github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/gen/filesystem/filesystemconnect"
	processconnect "github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/gen/process/processconnect"
)

const (
	drainBodyLimit   int64 = 4096
	drainBodyTimeout       = 100 * time.Millisecond
)

// AccessTokenSource obtains connection material for one Sandbox generation.
// Implementations remain behind internal package boundaries.
type AccessTokenSource interface {
	AcquireToken(context.Context, string) (string, error)
}

// CloudConnector resolves Cloud-managed Sandbox connection material without
// exposing the endpoint or instance token to the root SDK package.
type CloudConnector struct {
	domain     string
	source     AccessTokenSource
	httpClient *http.Client
}

// NewCloudConnector creates a private connector for one Client identity.
func NewCloudConnector(domain string, source AccessTokenSource, httpClient *http.Client) *CloudConnector {
	return &CloudConnector{domain: domain, source: source, httpClient: httpClient}
}

// Connect resolves an instance token and creates an immutable wire client.
func (c *CloudConnector) Connect(ctx context.Context, instanceID string) (*Client, error) {
	if c == nil || c.source == nil {
		return nil, protocolError("TOKEN_SOURCE_MISSING")
	}
	accessToken, err := c.source.AcquireToken(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	if accessToken == "" {
		return nil, protocolError("TOKEN_MISSING")
	}
	httpClient := &http.Client{}
	if c.httpClient != nil {
		*httpClient = *c.httpClient
		httpClient.Timeout = 0
	}
	baseURL := fmt.Sprintf("https://49983-%s.%s", instanceID, c.domain)
	return New(baseURL, accessToken, httpClient), nil
}

// Client owns one generation's private endpoint, instance token or dynamic
// token source, HTTP client, and generated RPC clients. It never exposes
// access tokens to its caller.
type Client struct {
	baseURL       string
	accessToken   string
	tokenProvider func(context.Context) (string, error)
	httpClient    *http.Client
	filesystem    filesystemconnect.FilesystemClient
	process       processconnect.ProcessClient
}

// New creates a private wire client. The caller owns lifecycle cancellation;
// Client owns only immutable connection material.
func New(baseURL, accessToken string, httpClient *http.Client) *Client {
	client := &http.Client{}
	if httpClient != nil {
		*client = *httpClient
	}
	client.Transport = wrapTransport(client.Transport)
	return &Client{
		baseURL:     baseURL,
		accessToken: accessToken,
		httpClient:  client,
		filesystem:  filesystemconnect.NewFilesystemClient(client, baseURL, connect.WithProtoJSON()),
		process:     processconnect.NewProcessClient(client, baseURL, connect.WithProtoJSON()),
	}
}

// NewDirect creates a private wire client for an existing runtime endpoint. It
// shallow-copies httpClient to disable redirects and clear Client.Timeout for
// streaming calls while preserving the underlying Transport connection pool.
func NewDirect(baseURL, accessToken string, tokenProvider func(context.Context) (string, error), httpClient *http.Client) *Client {
	client := &http.Client{}
	if httpClient != nil {
		*client = *httpClient
	}
	client.Timeout = 0
	client.Transport = wrapTransport(client.Transport)
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Client{
		baseURL:       baseURL,
		accessToken:   accessToken,
		tokenProvider: tokenProvider,
		httpClient:    client,
		filesystem:    filesystemconnect.NewFilesystemClient(client, baseURL, connect.WithProtoJSON()),
		process:       processconnect.NewProcessClient(client, baseURL, connect.WithProtoJSON()),
	}
}

type drainTransport struct {
	base http.RoundTripper
}

func wrapTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if _, ok := base.(*drainTransport); ok {
		return base
	}
	return &drainTransport{base: base}
}

func (t *drainTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	reqCtx, cancel := context.WithCancel(req.Context())
	resp, err := t.base.RoundTrip(req.WithContext(reqCtx))
	if err != nil {
		cancel()
		return nil, err
	}
	if resp == nil || resp.Body == nil {
		cancel()
		return resp, nil
	}
	drainOnClose := resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices
	resp.Body = &boundedBody{
		ReadCloser:   resp.Body,
		cancel:       cancel,
		drainOnClose: drainOnClose,
	}
	return resp, nil
}

type boundedBody struct {
	io.ReadCloser
	cancel       context.CancelFunc
	drainOnClose bool
	once         sync.Once
	closeErr     error
}

func (b *boundedBody) drainAndClose() error {
	b.once.Do(func() {
		timer := time.AfterFunc(drainBodyTimeout, b.cancel)
		_, _ = io.Copy(io.Discard, io.LimitReader(b.ReadCloser, drainBodyLimit))
		timer.Stop()
		b.closeErr = b.ReadCloser.Close()
		b.cancel()
	})
	return b.closeErr
}

func (b *boundedBody) Close() error {
	if b.drainOnClose {
		return b.drainAndClose()
	}
	b.once.Do(func() {
		b.closeErr = b.ReadCloser.Close()
		b.cancel()
	})
	return b.closeErr
}

// NormalizeUser maps the SDK's empty/default identity to the runtime username.
func NormalizeUser(user string) string {
	if user == "" || user == "USER" {
		return "user"
	}
	if user == "ROOT" {
		return "root"
	}
	return user
}

func request[T any](ctx context.Context, client *Client, message *T, user string) (*connect.Request[T], error) {
	req := connect.NewRequest(message)
	if err := client.setHeaders(ctx, req.Header(), user); err != nil {
		return nil, err
	}
	return req, nil
}

func (c *Client) setHeaders(ctx context.Context, header http.Header, user string) error {
	token, err := c.resolveToken(ctx)
	if err != nil {
		return err
	}
	setAuthHeaders(header, token, user)
	return nil
}

func setAuthHeaders(header http.Header, token, user string) {
	user = NormalizeUser(user)
	header.Set("X-Access-Token", token)
	header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":")))
}

func (c *Client) resolveToken(ctx context.Context) (string, error) {
	if c.tokenProvider != nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		token, err := c.tokenProvider(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return "", context.Canceled
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return "", context.DeadlineExceeded
			}
			return "", authError("TOKEN_PROVIDER_FAILED")
		}
		if token == "" {
			return "", authError("TOKEN_MISSING")
		}
		if !validAccessToken(token) {
			return "", authError("TOKEN_INVALID")
		}
		return token, nil
	}
	if c.accessToken == "" {
		return "", authError("TOKEN_MISSING")
	}
	if !validAccessToken(c.accessToken) {
		return "", authError("TOKEN_INVALID")
	}
	return c.accessToken, nil
}

func validAccessToken(token string) bool {
	if token == "" {
		return false
	}
	for i := 0; i < len(token); i++ {
		if token[i] <= 0x20 || token[i] >= 0x7f {
			return false
		}
	}
	return true
}
