package agr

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
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	fsproto "github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/gen/filesystem"
	fsconnect "github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/gen/filesystem/filesystemconnect"
	processproto "github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/gen/process"
	processconnect "github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/gen/process/processconnect"
)

type directEnvdServer struct {
	server         *httptest.Server
	host           string
	hostWithPort   string
	caPool         *x509.CertPool
	mu             sync.Mutex
	expectedToken  string
	requestCount   int
	seenSNIs       []string
	seenHosts      []string
	seenTokens     []string
	seenAuths      []string
	files          map[string][]byte
	watchBlock     chan struct{}
	processBlock   chan struct{}
	connectRelease chan struct{}
	gotInput       chan []byte
	gotSignal      chan processproto.Signal
	newConns       atomic.Int32
}

func newDirectEnvdServer(t *testing.T, hostname, initialToken string, enableHTTP2 bool) *directEnvdServer {
	t.Helper()
	cert, pool := generateTestTLSConfig(t, hostname)
	env := &directEnvdServer{
		host:          hostname,
		caPool:        pool,
		expectedToken: initialToken,
		files:         map[string][]byte{"/workspace/hello.txt": []byte("hello world")},
		gotInput:      make(chan []byte, 4),
		gotSignal:     make(chan processproto.Signal, 4),
	}

	mux := http.NewServeMux()
	fsPath, fsHandler := fsconnect.NewFilesystemHandler(&directFilesystemHandler{env: env})
	mux.Handle(fsPath, fsHandler)
	procPath, procHandler := processconnect.NewProcessHandler(&directProcessHandler{env: env})
	mux.Handle(procPath, procHandler)
	mux.HandleFunc("/files", env.handleFilesHTTP)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		env.requestCount++
		if r.TLS != nil {
			env.seenSNIs = append(env.seenSNIs, r.TLS.ServerName)
		}
		env.seenHosts = append(env.seenHosts, r.Host)
		gotToken := r.Header.Get("X-Access-Token")
		env.seenTokens = append(env.seenTokens, gotToken)
		env.seenAuths = append(env.seenAuths, r.Header.Get("Authorization"))
		wantToken := env.expectedToken
		env.mu.Unlock()

		if wantToken != "" && gotToken != wantToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "invalid-token-secret-body-"+gotToken)
			return
		}
		mux.ServeHTTP(w, r)
	})

	server := httptest.NewUnstartedServer(handler)
	server.EnableHTTP2 = enableHTTP2
	nextProtos := []string{"http/1.1"}
	if enableHTTP2 {
		nextProtos = []string{"h2", "http/1.1"}
	}
	server.TLS = &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   nextProtos,
	}
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			env.newConns.Add(1)
		}
	}
	server.StartTLS()
	t.Cleanup(server.Close)

	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	env.server = server
	env.hostWithPort = net.JoinHostPort(hostname, port)
	return env
}

func (e *directEnvdServer) setExpectedToken(token string) {
	e.mu.Lock()
	e.expectedToken = token
	e.mu.Unlock()
}

func (e *directEnvdServer) handleFilesHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	switch r.Method {
	case http.MethodGet:
		e.mu.Lock()
		data, ok := e.files[path]
		e.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	case http.MethodPost:
		reader, err := r.MultipartReader()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		part, err := reader.NextPart()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, err := io.ReadAll(part)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		e.mu.Lock()
		e.files[path] = data
		e.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		// Intentionally include a trailing newline after JSON to verify
		// HTTP/1.1 keep-alive draining works cleanly.
		_, _ = fmt.Fprintf(w, "[{\"name\":\"%s\",\"type\":\"file\",\"path\":\"%s\"}]\n", path[strings.LastIndex(path, "/")+1:], path)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

type directFilesystemHandler struct {
	fsconnect.FilesystemHandler
	env *directEnvdServer
}

func (h *directFilesystemHandler) Stat(_ context.Context, req *connect.Request[fsproto.StatRequest]) (*connect.Response[fsproto.StatResponse], error) {
	h.env.mu.Lock()
	data, ok := h.env.files[req.Msg.Path]
	h.env.mu.Unlock()
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("not found"))
	}
	return connect.NewResponse(&fsproto.StatResponse{
		Entry: &fsproto.EntryInfo{
			Name: req.Msg.Path[strings.LastIndex(req.Msg.Path, "/")+1:],
			Path: req.Msg.Path,
			Type: fsproto.FileType_FILE_TYPE_FILE,
			Size: int64(len(data)),
		},
	}), nil
}

func (h *directFilesystemHandler) ListDir(_ context.Context, req *connect.Request[fsproto.ListDirRequest]) (*connect.Response[fsproto.ListDirResponse], error) {
	return connect.NewResponse(&fsproto.ListDirResponse{
		Entries: []*fsproto.EntryInfo{{Name: "hello.txt", Path: req.Msg.Path + "/hello.txt", Type: fsproto.FileType_FILE_TYPE_FILE, Size: 11}},
	}), nil
}

func (h *directFilesystemHandler) MakeDir(_ context.Context, req *connect.Request[fsproto.MakeDirRequest]) (*connect.Response[fsproto.MakeDirResponse], error) {
	return connect.NewResponse(&fsproto.MakeDirResponse{
		Entry: &fsproto.EntryInfo{Name: "sub", Path: req.Msg.Path, Type: fsproto.FileType_FILE_TYPE_DIRECTORY},
	}), nil
}

func (h *directFilesystemHandler) Move(_ context.Context, req *connect.Request[fsproto.MoveRequest]) (*connect.Response[fsproto.MoveResponse], error) {
	h.env.mu.Lock()
	if data, ok := h.env.files[req.Msg.Source]; ok {
		delete(h.env.files, req.Msg.Source)
		h.env.files[req.Msg.Destination] = data
	}
	h.env.mu.Unlock()
	return connect.NewResponse(&fsproto.MoveResponse{
		Entry: &fsproto.EntryInfo{Name: "moved.txt", Path: req.Msg.Destination, Type: fsproto.FileType_FILE_TYPE_FILE},
	}), nil
}

func (h *directFilesystemHandler) Remove(_ context.Context, req *connect.Request[fsproto.RemoveRequest]) (*connect.Response[fsproto.RemoveResponse], error) {
	h.env.mu.Lock()
	delete(h.env.files, req.Msg.Path)
	h.env.mu.Unlock()
	return connect.NewResponse(&fsproto.RemoveResponse{}), nil
}

func (h *directFilesystemHandler) WatchDir(ctx context.Context, _ *connect.Request[fsproto.WatchDirRequest], stream *connect.ServerStream[fsproto.WatchDirResponse]) error {
	if err := stream.Send(&fsproto.WatchDirResponse{Event: &fsproto.WatchDirResponse_Start{Start: &fsproto.WatchDirResponse_StartEvent{}}}); err != nil {
		return err
	}
	if h.env.watchBlock != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-h.env.watchBlock:
		}
	}
	return stream.Send(&fsproto.WatchDirResponse{
		Event: &fsproto.WatchDirResponse_Filesystem{
			Filesystem: &fsproto.FilesystemEvent{Name: "hello.txt", Type: fsproto.EventType_EVENT_TYPE_WRITE},
		},
	})
}

type directProcessHandler struct {
	processconnect.ProcessHandler
	env *directEnvdServer
}

func (h *directProcessHandler) Start(ctx context.Context, req *connect.Request[processproto.StartRequest], stream *connect.ServerStream[processproto.StartResponse]) error {
	if err := stream.Send(startResponse(101)); err != nil {
		return err
	}
	if req.Msg.GetProcess().GetCmd() == "block" && h.env.processBlock != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-h.env.processBlock:
		}
	}
	if err := stream.Send(dataResponse([]byte("cmd-out"), nil, nil)); err != nil {
		return err
	}
	if err := stream.Send(dataResponse(nil, []byte("cmd-err"), nil)); err != nil {
		return err
	}
	return stream.Send(endResponse(0))
}

func (h *directProcessHandler) List(_ context.Context, _ *connect.Request[processproto.ListRequest]) (*connect.Response[processproto.ListResponse], error) {
	cwd := "/workspace"
	return connect.NewResponse(&processproto.ListResponse{
		Processes: []*processproto.ProcessInfo{{
			Pid:    101,
			Config: &processproto.ProcessConfig{Cmd: "sh", Args: []string{"-c", "sleep 60"}, Cwd: &cwd},
		}},
	}), nil
}

func (h *directProcessHandler) Connect(ctx context.Context, req *connect.Request[processproto.ConnectRequest], stream *connect.ServerStream[processproto.ConnectResponse]) error {
	pid := req.Msg.GetProcess().GetPid()
	if err := stream.Send(&processproto.ConnectResponse{Event: &processproto.ProcessEvent{Event: &processproto.ProcessEvent_Start{Start: &processproto.ProcessEvent_StartEvent{Pid: pid}}}}); err != nil {
		return err
	}
	if h.env.connectRelease != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-h.env.connectRelease:
		}
	}
	if err := stream.Send(&processproto.ConnectResponse{Event: &processproto.ProcessEvent{Event: &processproto.ProcessEvent_Data{Data: &processproto.ProcessEvent_DataEvent{Output: &processproto.ProcessEvent_DataEvent_Stdout{Stdout: []byte("attached")}}}}}); err != nil {
		return err
	}
	return stream.Send(&processproto.ConnectResponse{Event: &processproto.ProcessEvent{Event: &processproto.ProcessEvent_End{End: &processproto.ProcessEvent_EndEvent{ExitCode: 0, Exited: true, Status: "exited"}}}})
}

func (h *directProcessHandler) SendInput(_ context.Context, req *connect.Request[processproto.SendInputRequest]) (*connect.Response[processproto.SendInputResponse], error) {
	h.env.gotInput <- append([]byte(nil), req.Msg.GetInput().GetStdin()...)
	return connect.NewResponse(&processproto.SendInputResponse{}), nil
}

func (h *directProcessHandler) SendSignal(_ context.Context, req *connect.Request[processproto.SendSignalRequest]) (*connect.Response[processproto.SendSignalResponse], error) {
	h.env.gotSignal <- req.Msg.GetSignal()
	return connect.NewResponse(&processproto.SendSignalResponse{}), nil
}

func generateTestTLSConfig(t *testing.T, dnsName string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "AGR Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return tls.Certificate{
		Certificate: [][]byte{leafDER, caDER},
		PrivateKey:  leafKey,
	}, pool
}

func newTCP4Client(env *directEnvdServer, enableHTTP2 bool) (*http.Client, *atomic.Int32, *[]string, *sync.Mutex) {
	var dials atomic.Int32
	var mu sync.Mutex
	var networks []string
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		TLSClientConfig:   &tls.Config{RootCAs: env.caPool, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2: enableHTTP2,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			if addr != env.hostWithPort {
				return nil, fmt.Errorf("unexpected dial addr %q, want %q", addr, env.hostWithPort)
			}
			dials.Add(1)
			mu.Lock()
			networks = append(networks, "tcp4")
			mu.Unlock()
			return dialer.DialContext(ctx, "tcp4", env.server.Listener.Addr().String())
		},
	}
	return &http.Client{Transport: transport, Timeout: 5 * time.Second}, &dials, &networks, &mu
}

func TestNewSandboxConnectionTCP4PreservesHostSNIAndRunsFilesAndCommands(t *testing.T) {
	// Direct connection must work with zero Cloud environment variables.
	t.Setenv("TENCENTCLOUD_SECRET_ID", "")
	t.Setenv("TENCENTCLOUD_SECRET_KEY", "")
	t.Setenv("TENCENTCLOUD_REGION", "")

	env := newDirectEnvdServer(t, "49983-direct.envd.example.test", "e2b-gateway-token-1", true)
	httpClient, dials, networks, netMu := newTCP4Client(env, true)

	conn, err := NewSandboxConnection(SandboxConnectionOptions{
		Host:        env.hostWithPort,
		AccessToken: "e2b-gateway-token-1",
		HTTPClient:  httpClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Construction must perform zero network or Cloud calls.
	env.mu.Lock()
	initialRequests := env.requestCount
	env.mu.Unlock()
	if initialRequests != 0 {
		t.Fatalf("NewSandboxConnection performed %d eager requests, want 0", initialRequests)
	}

	ctx := context.Background()
	text, err := conn.Files().ReadText(ctx, "/workspace/hello.txt", ReadOptions{}, 1024)
	if err != nil || text != "hello world" {
		t.Fatalf("ReadText = %q, %v", text, err)
	}
	written, err := conn.Files().Write(ctx, "/workspace/new.txt", strings.NewReader("updated"), WriteOptions{User: Root})
	if err != nil || written.Path != "/workspace/new.txt" {
		t.Fatalf("Write = %#v, %v", written, err)
	}
	stat, err := conn.Files().Stat(ctx, "/workspace/new.txt", StatOptions{})
	if err != nil || stat.Size != 7 {
		t.Fatalf("Stat = %#v, %v", stat, err)
	}
	exists, err := conn.Files().Exists(ctx, "/workspace/missing.txt", ExistsOptions{})
	if err != nil || exists {
		t.Fatalf("Exists(missing) = %v, %v", exists, err)
	}
	entries, err := conn.Files().List(ctx, "/workspace", FileListOptions{})
	if err != nil || len(entries) != 1 {
		t.Fatalf("List = %#v, %v", entries, err)
	}
	if _, err := conn.Files().MakeDir(ctx, "/workspace/sub", MakeDirOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Files().Move(ctx, "/workspace/new.txt", "/workspace/moved.txt", MoveOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := conn.Files().Remove(ctx, "/workspace/moved.txt", RemoveOptions{}); err != nil {
		t.Fatal(err)
	}
	watch, err := conn.Files().Watch(ctx, "/workspace", WatchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ev := <-watch.Events()
	if ev.Type != FileWrite || ev.Path != "/workspace/hello.txt" {
		t.Fatalf("watch event = %#v", ev)
	}
	_ = watch.Close()

	res, err := conn.Commands().Run(ctx, "echo ok", CommandOptions{})
	if err != nil || res.ExitCode != 0 || string(res.Stdout) != "cmd-out" || string(res.Stderr) != "cmd-err" {
		t.Fatalf("Commands.Run = %#v, %v", res, err)
	}
	procs, err := conn.Commands().List(ctx)
	if err != nil || len(procs) != 1 || procs[0].PID != 101 {
		t.Fatalf("Commands.List = %#v, %v", procs, err)
	}
	env.connectRelease = make(chan struct{})
	handle, err := conn.Commands().Connect(ctx, 101, ConnectCommandOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := handle.Write(ctx, []byte("hi\n")); err != nil {
		t.Fatal(err)
	}
	if got := string(<-env.gotInput); got != "hi\n" {
		t.Fatalf("stdin = %q", got)
	}
	if err := handle.Signal(ctx, SignalTERM); err != nil {
		t.Fatal(err)
	}
	if got := <-env.gotSignal; got != processproto.Signal_SIGNAL_SIGTERM {
		t.Fatalf("signal = %v", got)
	}
	close(env.connectRelease)
	attachedRes, err := handle.Wait(ctx)
	if err != nil || string(attachedRes.Stdout) != "attached" {
		t.Fatalf("attached Wait = %#v, %v", attachedRes, err)
	}
	_ = handle.Close()

	if dials.Load() == 0 {
		t.Fatal("custom tcp4 dialer was not invoked")
	}
	netMu.Lock()
	for _, network := range *networks {
		if network != "tcp4" {
			t.Fatalf("dial network = %q, want tcp4", network)
		}
	}
	netMu.Unlock()

	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.seenSNIs) == 0 || len(env.seenHosts) == 0 {
		t.Fatal("server recorded no TLS requests")
	}
	for _, sni := range env.seenSNIs {
		if sni != env.host {
			t.Fatalf("TLS SNI = %q, want %q", sni, env.host)
		}
	}
	for _, host := range env.seenHosts {
		if host != env.hostWithPort {
			t.Fatalf("HTTP Host = %q, want %q", host, env.hostWithPort)
		}
	}
	if httpClient.Timeout != 5*time.Second {
		t.Fatalf("caller HTTPClient.Timeout was mutated: %v", httpClient.Timeout)
	}
}

func TestSandboxConnectionReusesPoolAcrossTokenRotation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		enableHTTP2 bool
	}{
		{name: "http11", enableHTTP2: false},
		{name: "http2", enableHTTP2: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newDirectEnvdServer(t, "49983-pool.envd.example.test", "token-v1", tc.enableHTTP2)
			httpClient, dials, _, _ := newTCP4Client(env, tc.enableHTTP2)

			var currentToken atomic.Value
			currentToken.Store("token-v1")

			conn, err := NewSandboxConnection(SandboxConnectionOptions{
				Host: env.hostWithPort,
				TokenProvider: SandboxTokenProviderFunc(func(context.Context) (string, error) {
					return currentToken.Load().(string), nil
				}),
				HTTPClient: httpClient,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			traceReused := func(ctx context.Context) (context.Context, *bool) {
				var reused bool
				trace := &httptrace.ClientTrace{
					GotConn: func(info httptrace.GotConnInfo) {
						reused = info.Reused
					},
				}
				return httptrace.WithClientTrace(ctx, trace), &reused
			}

			// First call establishes one TCP+TLS connection.
			ctx1, reused1 := traceReused(context.Background())
			if _, err := conn.Files().Stat(ctx1, "/workspace/hello.txt", StatOptions{}); err != nil {
				t.Fatal(err)
			}
			if *reused1 {
				t.Fatal("first connection unexpectedly marked reused")
			}

			// Rotate token on both client and server; subsequent file and command calls reuse the pool.
			env.setExpectedToken("token-v2")
			currentToken.Store("token-v2")

			ctx2, reused2 := traceReused(context.Background())
			if _, err := conn.Files().ReadText(ctx2, "/workspace/hello.txt", ReadOptions{}, 1024); err != nil {
				t.Fatal(err)
			}
			if !*reused2 {
				t.Fatal("ReadText after token rotation did not reuse connection pool")
			}

			ctx3, reused3 := traceReused(context.Background())
			if _, err := conn.Files().Write(ctx3, "/workspace/rotated.txt", strings.NewReader("data"), WriteOptions{}); err != nil {
				t.Fatal(err)
			}
			if !*reused3 {
				t.Fatal("Write after token rotation did not reuse connection pool")
			}

			ctx4, reused4 := traceReused(context.Background())
			if _, err := conn.Commands().List(ctx4); err != nil {
				t.Fatal(err)
			}
			if !*reused4 {
				t.Fatal("Commands.List after Write did not reuse connection pool")
			}

			ctxRun, reusedRun := traceReused(context.Background())
			if res, err := conn.Commands().Run(ctxRun, "echo ok", CommandOptions{}); err != nil || res.ExitCode != 0 {
				t.Fatalf("Commands.Run = %#v, %v", res, err)
			}
			if !*reusedRun {
				t.Fatal("Commands.Run did not reuse connection pool")
			}

			// Server expires token -> 401 maps to Unauthenticated without retrying or leaking token.
			env.setExpectedToken("token-v3")
			ctx5, reused5 := traceReused(context.Background())
			_, err = conn.Files().ReadText(ctx5, "/workspace/hello.txt", ReadOptions{}, 1024)
			var failure *Error
			if !errors.As(err, &failure) || failure.Code != Unauthenticated || failure.Retryable {
				t.Fatalf("expired token error = %#v", err)
			}
			if strings.Contains(err.Error(), "token-v2") || strings.Contains(err.Error(), "invalid-token-secret-body") {
				t.Fatalf("401 error leaked secret or body: %v", err)
			}
			if !*reused5 {
				t.Fatal("401 request did not reuse connection pool")
			}

			// Refresh token -> next call succeeds and STILL reuses the drained connection!
			currentToken.Store("token-v3")
			ctx6, reused6 := traceReused(context.Background())
			if _, err := conn.Files().Stat(ctx6, "/workspace/hello.txt", StatOptions{}); err != nil {
				t.Fatal(err)
			}
			if !*reused6 {
				t.Fatal("Stat after 401 + token rotation did not reuse connection pool")
			}
			if got := dials.Load(); got != 1 {
				t.Fatalf("dial count = %d, want 1 (single pooled TCP/TLS connection)", got)
			}
			if got := env.newConns.Load(); got != 1 {
				t.Fatalf("server accepted %d connections, want 1", got)
			}
		})
	}
}

func TestSandboxConnectionReusesPoolAcrossStaticInstancesAndClosePreservesTransport(t *testing.T) {
	env := newDirectEnvdServer(t, "49983-shared.envd.example.test", "static-1", false)
	httpClient, dials, _, _ := newTCP4Client(env, false)

	first, err := NewSandboxConnection(SandboxConnectionOptions{
		Host:        env.hostWithPort,
		AccessToken: "static-1",
		HTTPClient:  httpClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Files().Stat(context.Background(), "/workspace/hello.txt", StatOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	// Rotate token and build a new SandboxConnection sharing the same caller HTTPClient.
	env.setExpectedToken("static-2")
	second, err := NewSandboxConnection(SandboxConnectionOptions{
		Host:        env.hostWithPort,
		AccessToken: "static-2",
		HTTPClient:  httpClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	var reused bool
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
	})
	if _, err := second.Files().Stat(ctx, "/workspace/hello.txt", StatOptions{}); err != nil {
		t.Fatal(err)
	}
	if !reused || dials.Load() != 1 || env.newConns.Load() != 1 {
		t.Fatalf("second connection reused=%v dials=%d serverConns=%d, want true/1/1", reused, dials.Load(), env.newConns.Load())
	}
}

func TestNewSandboxConnectionValidationAndRedaction(t *testing.T) {
	validToken := "token-example-value"

	for _, tc := range []struct {
		name   string
		opts   SandboxConnectionOptions
		reason string
	}{
		{name: "empty host", opts: SandboxConnectionOptions{AccessToken: validToken}, reason: "HOST_REQUIRED"},
		{name: "http scheme", opts: SandboxConnectionOptions{Host: "http://example.test", AccessToken: validToken}, reason: "HOST_INVALID"},
		{name: "https scheme", opts: SandboxConnectionOptions{Host: "https://example.test", AccessToken: validToken}, reason: "HOST_INVALID"},
		{name: "userinfo", opts: SandboxConnectionOptions{Host: "user:pass@example.test", AccessToken: validToken}, reason: "HOST_INVALID"},
		{name: "path", opts: SandboxConnectionOptions{Host: "example.test/files", AccessToken: validToken}, reason: "HOST_INVALID"},
		{name: "query", opts: SandboxConnectionOptions{Host: "example.test?x=1", AccessToken: validToken}, reason: "HOST_INVALID"},
		{name: "fragment", opts: SandboxConnectionOptions{Host: "example.test#frag", AccessToken: validToken}, reason: "HOST_INVALID"},
		{name: "whitespace", opts: SandboxConnectionOptions{Host: " example.test", AccessToken: validToken}, reason: "HOST_INVALID"},
		{name: "zero port", opts: SandboxConnectionOptions{Host: "example.test:0", AccessToken: validToken}, reason: "HOST_INVALID"},
		{name: "leading zero port", opts: SandboxConnectionOptions{Host: "example.test:08443", AccessToken: validToken}, reason: "HOST_INVALID"},
		{name: "high port", opts: SandboxConnectionOptions{Host: "example.test:70000", AccessToken: validToken}, reason: "HOST_INVALID"},
		{name: "non-numeric port", opts: SandboxConnectionOptions{Host: "example.test:https", AccessToken: validToken}, reason: "HOST_INVALID"},
		{name: "unclosed ipv6", opts: SandboxConnectionOptions{Host: "[::1", AccessToken: validToken}, reason: "HOST_INVALID"},
		{name: "ipv6 zone", opts: SandboxConnectionOptions{Host: "[fe80::1%eth0]:8443", AccessToken: validToken}, reason: "HOST_INVALID"},
		{name: "missing token", opts: SandboxConnectionOptions{Host: "example.test"}, reason: "TOKEN_REQUIRED"},
		{name: "typed nil provider", opts: SandboxConnectionOptions{Host: "example.test", TokenProvider: SandboxTokenProviderFunc(nil)}, reason: "TOKEN_REQUIRED"},
		{name: "both static and provider", opts: SandboxConnectionOptions{Host: "example.test", AccessToken: validToken, TokenProvider: SandboxTokenProviderFunc(func(context.Context) (string, error) { return validToken, nil })}, reason: "TOKEN_SOURCE_CONFLICT"},
		{name: "blank token", opts: SandboxConnectionOptions{Host: "example.test", AccessToken: "   "}, reason: "TOKEN_INVALID"},
		{name: "crlf token", opts: SandboxConnectionOptions{Host: "example.test", AccessToken: "abc\r\ndef"}, reason: "TOKEN_INVALID"},
		{name: "nul token", opts: SandboxConnectionOptions{Host: "example.test", AccessToken: "abc\x00def"}, reason: "TOKEN_INVALID"},
		{name: "negative timeout", opts: SandboxConnectionOptions{Host: "example.test", AccessToken: validToken, RequestTimeout: -time.Second}, reason: "TIMEOUT_OUT_OF_RANGE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewSandboxConnection(tc.opts)
			var failure *Error
			if !errors.As(err, &failure) || failure.Code != InvalidArgument || failure.Reason != tc.reason {
				t.Fatalf("error = %#v, want InvalidArgument/%s", err, tc.reason)
			}
		})
	}

	for _, validHost := range []string{
		"49983-instance.ap-guangzhou.tencentags.com",
		"49983-INSTANCE.Example.Test:8443",
		"127.0.0.1:49983",
		"[::1]:49983",
		"[::1]",
	} {
		conn, err := NewSandboxConnection(SandboxConnectionOptions{Host: validHost, AccessToken: validToken})
		if err != nil {
			t.Fatalf("valid host %q failed: %v", validHost, err)
		}
		_ = conn.Close()
	}

	secret := "direct-secret-token-never-print"
	opts := SandboxConnectionOptions{Host: "example.test", AccessToken: secret}
	encoded, err := json.Marshal(opts)
	if err != nil {
		t.Fatal(err)
	}
	text, err := opts.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	for label, rendered := range map[string]string{
		"String":   fmt.Sprint(opts),
		"GoString": fmt.Sprintf("%#v", opts),
		"JSON":     string(encoded),
		"Text":     string(text),
	} {
		if strings.Contains(rendered, secret) {
			t.Fatalf("%s leaked access token: %q", label, rendered)
		}
	}
}

func TestSandboxConnectionCloseInvalidatesActiveStreamsAndRejectsNewCalls(t *testing.T) {
	env := newDirectEnvdServer(t, "49983-close.envd.example.test", "close-token", true)
	env.watchBlock = make(chan struct{})
	env.processBlock = make(chan struct{})
	defer close(env.watchBlock)
	defer close(env.processBlock)

	httpClient, _, _, _ := newTCP4Client(env, true)
	conn, err := NewSandboxConnection(SandboxConnectionOptions{
		Host:        env.hostWithPort,
		AccessToken: "close-token",
		HTTPClient:  httpClient,
	})
	if err != nil {
		t.Fatal(err)
	}

	watch, err := conn.Files().Watch(context.Background(), "/workspace", WatchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := conn.Commands().Start(context.Background(), "block", StartOptions{})
	if err != nil {
		t.Fatal(err)
	}

	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	// Close is idempotent.
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	for range watch.Events() {
	}
	var failure *Error
	if err := watch.Err(); !errors.As(err, &failure) || failure.Code != Conflict || failure.Reason != "CONNECTION_CLOSED" {
		t.Fatalf("watch.Err after Close = %#v, want Conflict/CONNECTION_CLOSED", err)
	}

	if _, err := cmd.Wait(context.Background()); !errors.As(err, &failure) || failure.Code != Conflict || failure.Reason != "CONNECTION_CLOSED" {
		t.Fatalf("cmd.Wait after Close = %#v, want Conflict/CONNECTION_CLOSED", err)
	}

	if _, err := conn.Files().Stat(context.Background(), "/workspace/hello.txt", StatOptions{}); !errors.As(err, &failure) || failure.Code != Conflict || failure.Reason != "CONNECTION_CLOSED" {
		t.Fatalf("Files.Stat after Close = %#v, want Conflict/CONNECTION_CLOSED", err)
	}
	if _, err := conn.Commands().Run(context.Background(), "echo hi", CommandOptions{}); !errors.As(err, &failure) || failure.Code != Conflict || failure.Reason != "CONNECTION_CLOSED" {
		t.Fatalf("Commands.Run after Close = %#v, want Conflict/CONNECTION_CLOSED", err)
	}
}

func TestSandboxConnectionTokenProviderFailureMapping(t *testing.T) {
	conn, err := NewSandboxConnection(SandboxConnectionOptions{
		Host: "example.test",
		TokenProvider: SandboxTokenProviderFunc(func(context.Context) (string, error) {
			return "", errors.New("provider-secret-value")
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	_, err = conn.Files().Stat(context.Background(), "/workspace/hello.txt", StatOptions{})
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != Unauthenticated || failure.Reason != "TOKEN_PROVIDER_FAILED" || failure.Retryable {
		t.Fatalf("provider failure = %#v", err)
	}
	if strings.Contains(err.Error(), "provider-secret-value") {
		t.Fatalf("error leaked provider message: %v", err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = conn.Files().Stat(canceled, "/workspace/hello.txt", StatOptions{})
	if !errors.As(err, &failure) || failure.Code != Canceled {
		t.Fatalf("canceled provider error = %#v", err)
	}
}
