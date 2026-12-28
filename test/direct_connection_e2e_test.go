package e2e_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agr "github.com/TencentCloudAgentRuntime/agr-go-sdk"
	ags "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/ags/v20250920"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/profile"
)

func requireDirectSandboxEnvironment(t *testing.T) cloudEnvironment {
	t.Helper()
	if os.Getenv("AGS_E2E") != "1" {
		t.Fatal("real direct SandboxConnection E2E requires AGS_E2E=1")
	}
	for _, name := range []string{"TENCENTCLOUD_SECRET_ID", "TENCENTCLOUD_SECRET_KEY", "AGS_E2E_REGION", "AGS_E2E_TOOL_ID"} {
		if os.Getenv(name) == "" {
			t.Fatalf("real direct SandboxConnection E2E requires %s", name)
		}
	}
	return cloudEnvironment{
		region: os.Getenv("AGS_E2E_REGION"),
		toolID: os.Getenv("AGS_E2E_TOOL_ID"),
	}
}

func acquireDirectSandboxToken(ctx context.Context, region, instanceID string) (string, error) {
	secretID := os.Getenv("TENCENTCLOUD_SECRET_ID")
	secretKey := os.Getenv("TENCENTCLOUD_SECRET_KEY")
	sessionToken := os.Getenv("TENCENTCLOUD_TOKEN")
	var cred common.CredentialIface
	if sessionToken != "" {
		cred = common.NewTokenCredential(secretID, secretKey, sessionToken)
	} else {
		cred = common.NewCredential(secretID, secretKey)
	}
	cpf := profile.NewClientProfile()
	if endpoint := os.Getenv("AGS_E2E_CONTROL_ENDPOINT"); endpoint != "" {
		if parsed, err := url.Parse(endpoint); err == nil && parsed.Host != "" {
			cpf.HttpProfile.Endpoint = parsed.Host
		} else {
			cpf.HttpProfile.Endpoint = endpoint
		}
	}
	client, err := ags.NewClient(cred, region, cpf)
	if err != nil {
		return "", err
	}
	req := ags.NewAcquireSandboxInstanceTokenRequest()
	req.InstanceId = common.StringPtr(instanceID)
	resp, err := client.AcquireSandboxInstanceTokenWithContext(ctx, req)
	if err != nil {
		return "", err
	}
	if resp == nil || resp.Response == nil || resp.Response.Token == nil || *resp.Response.Token == "" {
		return "", errors.New("AcquireSandboxInstanceToken returned empty token")
	}
	return *resp.Response.Token, nil
}

func TestDirectSandboxConnectionCloudJourney(t *testing.T) {
	environment := requireDirectSandboxEnvironment(t)
	options := []agr.ClientOption{agr.WithRegion(environment.region)}
	if endpoint := os.Getenv("AGS_E2E_CONTROL_ENDPOINT"); endpoint != "" {
		options = append(options, agr.WithControlPlaneEndpoint(endpoint))
	}
	if domain := os.Getenv("AGR_SANDBOX_DOMAIN"); domain != "" {
		options = append(options, agr.WithSandboxDomain(domain))
	}
	client, err := agr.NewClient(options...)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	timeout := 5 * time.Minute
	sb, err := client.Sandboxes().Create(ctx, agr.CreateOptions{
		Tool:     agr.ToolRef{ID: environment.toolID},
		Timeout:  &timeout,
		AuthMode: agr.SandboxAuthDefault,
		Metadata: map[string]string{
			"agr-sdk-e2e": "direct-connection",
		},
	})
	if err != nil {
		cleanupAcceptedCreate(t, client.Sandboxes(), err)
		t.Fatal(err)
	}
	defer deleteAndConfirm(t, client.Sandboxes(), sb)

	envdHost, err := sb.GetHost(49983)
	if err != nil {
		t.Fatal(err)
	}
	// Close the managed local handle to prove SandboxConnection operates independently.
	if err := sb.Close(); err != nil {
		t.Fatal(err)
	}

	token1, err := acquireDirectSandboxToken(ctx, environment.region, sb.ID())
	if err != nil {
		t.Fatalf("acquire initial instance token: %v", err)
	}

	// Build a custom IPv4-only transport preserving Host, TLS SNI, and system CA validation.
	var dials atomic.Int32
	var dialMu sync.Mutex
	var dialedIPv4 []bool
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	transport.DialContext = func(dialCtx context.Context, _, addr string) (net.Conn, error) {
		conn, dialErr := dialer.DialContext(dialCtx, "tcp4", addr)
		if dialErr != nil {
			return nil, dialErr
		}
		dials.Add(1)
		tcpAddr, ok := conn.RemoteAddr().(*net.TCPAddr)
		dialMu.Lock()
		dialedIPv4 = append(dialedIPv4, ok && tcpAddr.IP.To4() != nil)
		dialMu.Unlock()
		return conn, nil
	}
	httpClient := &http.Client{Transport: transport}

	var currentToken atomic.Value
	currentToken.Store(token1)

	direct, err := agr.NewSandboxConnection(agr.SandboxConnectionOptions{
		Host: envdHost,
		TokenProvider: agr.SandboxTokenProviderFunc(func(context.Context) (string, error) {
			return currentToken.Load().(string), nil
		}),
		HTTPClient: httpClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()

	var reusedCount atomic.Int32
	tracedCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Reused {
				reusedCount.Add(1)
			}
		},
	})

	dir := "/tmp/agr-direct-e2e"
	filePath := dir + "/payload.txt"
	_, _ = direct.Files().MakeDir(tracedCtx, dir, agr.MakeDirOptions{User: agr.Root})

	written, err := direct.Files().Write(tracedCtx, filePath, strings.NewReader("direct-e2e-payload"), agr.WriteOptions{User: agr.Root})
	if err != nil || written.Path == "" {
		t.Fatalf("direct Files.Write = %+v, %v", written, err)
	}
	stat, err := direct.Files().Stat(tracedCtx, filePath, agr.StatOptions{User: agr.Root})
	if err != nil || stat.Size != int64(len("direct-e2e-payload")) {
		t.Fatalf("direct Files.Stat = %+v, %v", stat, err)
	}
	exists, err := direct.Files().Exists(tracedCtx, filePath, agr.ExistsOptions{User: agr.Root})
	if err != nil || !exists {
		t.Fatalf("direct Files.Exists = %v, %v", exists, err)
	}
	entries, err := direct.Files().List(tracedCtx, dir, agr.FileListOptions{User: agr.Root})
	if err != nil || len(entries) == 0 {
		t.Fatalf("direct Files.List = %+v, %v", entries, err)
	}
	text, err := direct.Files().ReadText(tracedCtx, filePath, agr.ReadOptions{User: agr.Root}, 1024)
	if err != nil || text != "direct-e2e-payload" {
		t.Fatalf("direct Files.ReadText = %q, %v", text, err)
	}
	reader, err := direct.Files().Read(tracedCtx, filePath, agr.ReadOptions{User: agr.Root})
	if err != nil {
		t.Fatalf("direct Files.Read: %v", err)
	}
	raw, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil || string(raw) != "direct-e2e-payload" {
		t.Fatalf("direct Files.Read body = %q, readErr=%v, closeErr=%v", raw, readErr, closeErr)
	}

	cmdRes, err := direct.Commands().Run(tracedCtx, "sh", agr.CommandOptions{
		Args: []string{"-lc", "printf direct-cmd-ok"},
		User: agr.Root,
	})
	if err != nil || cmdRes.ExitCode != 0 || string(cmdRes.Stdout) != "direct-cmd-ok" {
		t.Fatalf("direct Commands.Run = %+v, %v", cmdRes, err)
	}
	handle, err := direct.Commands().Start(tracedCtx, "sh", agr.StartOptions{
		Args: []string{"-lc", "printf direct-start-ok"},
		User: agr.Root,
	})
	if err != nil {
		t.Fatalf("direct Commands.Start: %v", err)
	}
	startRes, err := handle.Wait(tracedCtx)
	_ = handle.Close()
	if err != nil || startRes.ExitCode != 0 || string(startRes.Stdout) != "direct-start-ok" {
		t.Fatalf("direct Commands.Start Wait = %+v, %v", startRes, err)
	}
	if _, err := direct.Commands().List(tracedCtx, agr.CommandListOptions{User: agr.Root}); err != nil {
		t.Fatalf("direct Commands.List: %v", err)
	}

	phase1Dials := dials.Load()
	phase1Reused := reusedCount.Load()
	if phase1Reused == 0 {
		t.Fatalf("phase 1 (pre-rotation) expected connection reuse, got dials=%d reused=%d", phase1Dials, phase1Reused)
	}

	// Inject an invalid synthetic token to verify real gateway 401 -> Unauthenticated (non-retryable, redacted).
	bogusToken := "invalid-e2e-probe-token"
	currentToken.Store(bogusToken)
	_, err = direct.Files().ReadText(tracedCtx, filePath, agr.ReadOptions{User: agr.Root}, 1024)
	var failure *agr.Error
	if !errors.As(err, &failure) || failure.Code != agr.Unauthenticated || failure.Retryable {
		t.Fatalf("invalid token ReadText error = %#v, want non-retryable Unauthenticated", err)
	}
	if strings.Contains(err.Error(), bogusToken) {
		t.Fatalf("401 error leaked synthetic token: %v", err)
	}

	// Capture phase 2 baseline after the 401 probe completes so the post-rotation
	// reuse check specifically proves calls using token2 reused the pool.
	beforePhase2Dials := dials.Load()
	beforePhase2Reused := reusedCount.Load()
	probe401Dials := beforePhase2Dials - phase1Dials
	probe401Reused := beforePhase2Reused - phase1Reused

	// Rotate to a freshly acquired token and confirm the same connection continues working.
	token2, err := acquireDirectSandboxToken(ctx, environment.region, sb.ID())
	if err != nil {
		t.Fatalf("acquire rotated instance token: %v", err)
	}
	currentToken.Store(token2)
	if _, err := direct.Files().Stat(tracedCtx, filePath, agr.StatOptions{User: agr.Root}); err != nil {
		t.Fatalf("Files.Stat after token rotation: %v", err)
	}
	if res, err := direct.Commands().Run(tracedCtx, "sh", agr.CommandOptions{Args: []string{"-lc", "printf rotated-ok"}, User: agr.Root}); err != nil || res.ExitCode != 0 || string(res.Stdout) != "rotated-ok" {
		t.Fatalf("Commands.Run after token rotation = %+v, %v", res, err)
	}

	phase2Dials := dials.Load() - beforePhase2Dials
	phase2Reused := reusedCount.Load() - beforePhase2Reused
	if phase2Reused == 0 {
		t.Fatalf("phase 2 (post-401 rotation) expected connection reuse, got dialDelta=%d reusedDelta=%d", phase2Dials, phase2Reused)
	}

	// Close the first SandboxConnection and verify a second static-token connection sharing
	// the same HTTPClient continues working cleanly.
	if err := direct.Close(); err != nil {
		t.Fatalf("direct.Close: %v", err)
	}
	beforePhase3Dials := dials.Load()
	beforePhase3Reused := reusedCount.Load()
	second, err := agr.NewSandboxConnection(agr.SandboxConnectionOptions{
		Host:        envdHost,
		AccessToken: token2,
		HTTPClient:  httpClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if err := second.Files().Remove(tracedCtx, filePath, agr.RemoveOptions{User: agr.Root}); err != nil {
		t.Fatalf("second connection Files.Remove: %v", err)
	}

	phase3Dials := dials.Load() - beforePhase3Dials
	phase3Reused := reusedCount.Load() - beforePhase3Reused
	if phase3Reused == 0 {
		t.Fatalf("phase 3 (post-Close shared transport) expected connection reuse, got dialDelta=%d reusedDelta=%d", phase3Dials, phase3Reused)
	}

	if dials.Load() == 0 {
		t.Fatal("custom tcp4 dialer was not invoked")
	}
	dialMu.Lock()
	for i, isV4 := range dialedIPv4 {
		if !isV4 {
			t.Fatalf("dial %d did not connect over IPv4", i)
		}
	}
	dialMu.Unlock()
	t.Logf("direct cloud E2E completed: total(dials=%d reused=%d) phase1(%d/%d) probe401(%d/%d) phase2(%d/%d) phase3(%d/%d)",
		dials.Load(), reusedCount.Load(), phase1Dials, phase1Reused, probe401Dials, probe401Reused, phase2Dials, phase2Reused, phase3Dials, phase3Reused)
}
