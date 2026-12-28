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
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	filesystemconnect "github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/gen/filesystem/filesystemconnect"
	processconnect "github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/gen/process/processconnect"
)

const (
	drainBodyLimit   int64 = 4096
	non2xxReadLimit  int64 = 64 << 10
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
	rpcOpts := []connect.ClientOption{
		connect.WithProtoJSON(),
		connect.WithInterceptors(preserveNon2xxInterceptor()),
	}
	return &Client{
		baseURL:     baseURL,
		accessToken: accessToken,
		httpClient:  client,
		filesystem:  filesystemconnect.NewFilesystemClient(client, baseURL, rpcOpts...),
		process:     processconnect.NewProcessClient(client, baseURL, rpcOpts...),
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
	rpcOpts := []connect.ClientOption{
		connect.WithProtoJSON(),
		connect.WithInterceptors(preserveNon2xxInterceptor()),
	}
	return &Client{
		baseURL:       baseURL,
		accessToken:   accessToken,
		tokenProvider: tokenProvider,
		httpClient:    client,
		filesystem:    filesystemconnect.NewFilesystemClient(client, baseURL, rpcOpts...),
		process:       processconnect.NewProcessClient(client, baseURL, rpcOpts...),
	}
}

type non2xxStatusKey struct{}

type non2xxRecorder struct {
	status atomic.Int32
}

func preserveNon2xxInterceptor() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			rec := &non2xxRecorder{}
			ctx = context.WithValue(ctx, non2xxStatusKey{}, rec)
			resp, err := next(ctx, req)
			if err != nil {
				if status := int(rec.status.Load()); status != 0 &&
					errors.Is(context.Cause(ctx), context.DeadlineExceeded) &&
					isContextOrDeadlineConnectError(err) {
					return nil, connectHTTPError(status)
				}
			}
			return resp, err
		}
	}
}

func isContextOrDeadlineConnectError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var rpc *connect.Error
	if errors.As(err, &rpc) {
		return rpc.Code() == connect.CodeCanceled || rpc.Code() == connect.CodeDeadlineExceeded
	}
	return false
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
	non2xx := resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices
	if non2xx {
		if rec, ok := req.Context().Value(non2xxStatusKey{}).(*non2xxRecorder); ok && rec != nil {
			rec.status.Store(int32(resp.StatusCode))
		}
	}
	body := &boundedBody{
		ReadCloser:   resp.Body,
		parentCtx:    req.Context(),
		cancel:       cancel,
		drainOnClose: non2xx,
	}
	if non2xx {
		body.remaining = non2xxReadLimit
		body.timer = time.AfterFunc(drainBodyTimeout, func() {
			body.timedOut.Store(true)
			body.cancel()
		})
	}
	resp.Body = body
	return resp, nil
}

type boundedBody struct {
	io.ReadCloser
	parentCtx    context.Context
	cancel       context.CancelFunc
	drainOnClose bool
	remaining    int64
	timer        *time.Timer
	timedOut     atomic.Bool
	once         sync.Once
	closeErr     error
}

func (b *boundedBody) Read(p []byte) (int, error) {
	if !b.drainOnClose {
		return b.ReadCloser.Read(p)
	}
	if b.timedOut.Load() || b.remaining <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.ReadCloser.Read(p)
	b.remaining -= int64(n)
	if err != nil && (b.timedOut.Load() || errors.Is(err, context.DeadlineExceeded) ||
		(b.parentCtx != nil && errors.Is(context.Cause(b.parentCtx), context.DeadlineExceeded))) {
		b.timedOut.Store(true)
		return n, io.EOF
	}
	if err == nil && b.remaining <= 0 {
		return n, io.EOF
	}
	return n, err
}

func (b *boundedBody) drainAndClose() error {
	b.once.Do(func() {
		if b.timer == nil {
			b.timer = time.AfterFunc(drainBodyTimeout, func() {
				b.timedOut.Store(true)
				b.cancel()
			})
		}
		if !b.timedOut.Load() {
			// Read drainBodyLimit+1 so an exact 4096-byte chunked body still
			// observes io.EOF and returns the HTTP/1.1 connection to the pool.
			_, _ = io.Copy(io.Discard, io.LimitReader(b.ReadCloser, drainBodyLimit+1))
		}
		b.timer.Stop()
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
		if b.timer != nil {
			b.timer.Stop()
		}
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
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if c.tokenProvider != nil {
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
		if err := ctx.Err(); err != nil {
			return "", err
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
