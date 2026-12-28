package agr

import (
	"bytes"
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
	seenProtos     []int
	files          map[string][]byte
	watchBlock     chan struct{}
	processBlock   chan struct{}
	connectRelease chan struct{}
	readBlock      chan struct{}
	stall401       chan struct{}
	stall200Write  chan struct{}
	redirectTarget string
	redirectCode   int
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
		env.seenProtos = append(env.seenProtos, r.ProtoMajor)
		wantToken := env.expectedToken
		redirectTarget := env.redirectTarget
		redirectCode := env.redirectCode
		stall401 := env.stall401
		env.mu.Unlock()

		if redirectTarget != "" {
			http.Redirect(w, r, redirectTarget, redirectCode)
			return
		}
		if wantToken != "" && gotToken != wantToken {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "invalid-token-secret-body-"+gotToken)
			if stall401 != nil {
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				select {
				case <-r.Context().Done():
				case <-stall401:
				}
			}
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
		readBlock := e.readBlock
		e.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		if readBlock != nil {
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-readBlock:
			}
		}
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
		stall200Write := e.stall200Write
		e.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		// Intentionally include a trailing newline after JSON to verify
		// HTTP/1.1 keep-alive draining works cleanly.
		_, _ = fmt.Fprintf(w, "[{\"name\":\"%s\",\"type\":\"file\",\"path\":\"%s\"}]\n", path[strings.LastIndex(path, "/")+1:], path)
		if stall200Write != nil {
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-stall200Write:
			}
		}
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

func newTCP4Client(env *directEnvdServer, enableHTTP2 bool) (*http.Client, *atomic.Int32, *[]bool, *sync.Mutex) {
	var dials atomic.Int32
	var mu sync.Mutex
	var dialedIPv4 []bool
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		TLSClientConfig:   &tls.Config{RootCAs: env.caPool, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2: enableHTTP2,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			if addr != env.hostWithPort {
				return nil, fmt.Errorf("unexpected dial addr %q, want %q", addr, env.hostWithPort)
			}
			conn, err := dialer.DialContext(ctx, "tcp4", env.server.Listener.Addr().String())
			if err != nil {
				return nil, err
			}
			dials.Add(1)
			tcpAddr, ok := conn.RemoteAddr().(*net.TCPAddr)
			mu.Lock()
			dialedIPv4 = append(dialedIPv4, ok && tcpAddr.IP.To4() != nil)
			mu.Unlock()
			return conn, nil
		},
	}
	return &http.Client{Transport: transport, Timeout: 5 * time.Second}, &dials, &dialedIPv4, &mu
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
	for i, isV4 := range *networks {
		if !isV4 {
			t.Fatalf("dial %d did not connect over IPv4", i)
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
	for _, token := range env.seenTokens {
		if token != "e2b-gateway-token-1" {
			t.Fatalf("X-Access-Token = %q, want e2b-gateway-token-1", token)
		}
	}
	sawRootAuth, sawUserAuth := false, false
	for _, auth := range env.seenAuths {
		switch auth {
		case "Basic cm9vdDo=":
			sawRootAuth = true
		case "Basic dXNlcjo=":
			sawUserAuth = true
		default:
			t.Fatalf("unexpected Authorization header %q", auth)
		}
	}
	if !sawRootAuth || !sawUserAuth {
		t.Fatalf("expected both root and user auth headers, got root=%v user=%v", sawRootAuth, sawUserAuth)
	}
	if httpClient.Timeout != 5*time.Second {
		t.Fatalf("caller HTTPClient.Timeout was mutated: %v", httpClient.Timeout)
	}
}

func TestSandboxConnectionReusesPoolAcrossTokenRotation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		enableHTTP2 bool
		wantProto   int
	}{
		{name: "http11", enableHTTP2: false, wantProto: 1},
		{name: "http2", enableHTTP2: true, wantProto: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newDirectEnvdServer(t, "49983-pool.envd.example.test", "token-v1", tc.enableHTTP2)
			httpClient, dials, _, _ := newTCP4Client(env, tc.enableHTTP2)

			var currentToken atomic.Value
			currentToken.Store("token-v1")
			var providerCalls atomic.Int32

			conn, err := NewSandboxConnection(SandboxConnectionOptions{
				Host: env.hostWithPort,
				TokenProvider: SandboxTokenProviderFunc(func(context.Context) (string, error) {
					providerCalls.Add(1)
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

			// Commands.Start completion must also return the HTTP/1.1 connection cleanly to the pool.
			ctxStart, reusedStart := traceReused(context.Background())
			startedHandle, err := conn.Commands().Start(ctxStart, "echo ok", StartOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if res, err := startedHandle.Wait(context.Background()); err != nil || res.ExitCode != 0 {
				t.Fatalf("Commands.Start Wait = %#v, %v", res, err)
			}
			_ = startedHandle.Close()
			if !*reusedStart {
				t.Fatal("Commands.Start did not reuse connection pool")
			}

			// Server expires token -> verify HTTP GET 401, ConnectRPC Unary 401 (plain-text),
			// and ConnectRPC Streaming 401 all map to non-retryable Unauthenticated with zero retries
			// and keep the single pooled connection alive!
			env.setExpectedToken("token-v3")

			assert401NoRetry := func(label string, call func(context.Context) error) {
				t.Helper()
				env.mu.Lock()
				beforeReq := env.requestCount
				env.mu.Unlock()
				beforeProv := providerCalls.Load()

				ctxCall, reusedCall := traceReused(context.Background())
				callErr := call(ctxCall)
				var failure *Error
				if !errors.As(callErr, &failure) || failure.Code != Unauthenticated || failure.Retryable {
					t.Fatalf("%s expired token error = %#v", label, callErr)
				}
				if strings.Contains(callErr.Error(), "token-v2") || strings.Contains(callErr.Error(), "invalid-token-secret-body") {
					t.Fatalf("%s 401 error leaked secret or body: %v", label, callErr)
				}
				if !*reusedCall {
					t.Fatalf("%s 401 request did not reuse connection pool", label)
				}
				env.mu.Lock()
				reqDelta := env.requestCount - beforeReq
				env.mu.Unlock()
				provDelta := providerCalls.Load() - beforeProv
				if reqDelta != 1 || provDelta != 1 {
					t.Fatalf("%s 401 triggered retry: reqDelta=%d provDelta=%d, want 1/1", label, reqDelta, provDelta)
				}
			}

			assert401NoRetry("ReadText", func(ctx context.Context) error {
				_, err := conn.Files().ReadText(ctx, "/workspace/hello.txt", ReadOptions{}, 1024)
				return err
			})
			assert401NoRetry("ConnectUnaryStat", func(ctx context.Context) error {
				_, err := conn.Files().Stat(ctx, "/workspace/hello.txt", StatOptions{})
				return err
			})
			assert401NoRetry("ConnectStreamRun", func(ctx context.Context) error {
				_, err := conn.Commands().Run(ctx, "echo ok", CommandOptions{})
				return err
			})

			// Refresh token -> next call succeeds and STILL reuses the exact same connection!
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
			env.mu.Lock()
			for i, proto := range env.seenProtos {
				if proto != tc.wantProto {
					t.Fatalf("request %d used HTTP/%d, want HTTP/%d", i, proto, tc.wantProto)
				}
			}
			env.mu.Unlock()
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
		{name: "typed nil struct provider", opts: SandboxConnectionOptions{Host: "example.test", TokenProvider: (*stubTokenProvider)(nil)}, reason: "TOKEN_REQUIRED"},
		{name: "both static and provider", opts: SandboxConnectionOptions{Host: "example.test", AccessToken: validToken, TokenProvider: SandboxTokenProviderFunc(func(context.Context) (string, error) { return validToken, nil })}, reason: "TOKEN_SOURCE_CONFLICT"},
		{name: "blank token", opts: SandboxConnectionOptions{Host: "example.test", AccessToken: "   "}, reason: "TOKEN_INVALID"},
		{name: "leading space token", opts: SandboxConnectionOptions{Host: "example.test", AccessToken: " token"}, reason: "TOKEN_INVALID"},
		{name: "trailing space token", opts: SandboxConnectionOptions{Host: "example.test", AccessToken: "token "}, reason: "TOKEN_INVALID"},
		{name: "embedded space token", opts: SandboxConnectionOptions{Host: "example.test", AccessToken: "tok en"}, reason: "TOKEN_INVALID"},
		{name: "non-ascii token", opts: SandboxConnectionOptions{Host: "example.test", AccessToken: "tok\xc3\xa9n"}, reason: "TOKEN_INVALID"},
		{name: "utf8 bom token", opts: SandboxConnectionOptions{Host: "example.test", AccessToken: "\xef\xbb\xbfabc"}, reason: "TOKEN_INVALID"},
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

	// Wrapped context errors must strip secret messages from Cause / GoString / JSON / Unwrap.
	for _, tc := range []struct {
		name     string
		sentinel error
		wantCode ErrorCode
	}{
		{name: "wrapped deadline", sentinel: context.DeadlineExceeded, wantCode: DeadlineExceeded},
		{name: "wrapped canceled", sentinel: context.Canceled, wantCode: Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := "provider-redacted-detail"
			c, err := NewSandboxConnection(SandboxConnectionOptions{
				Host: "example.test",
				TokenProvider: SandboxTokenProviderFunc(func(context.Context) (string, error) {
					return "", fmt.Errorf("provider %s: %w", marker, tc.sentinel)
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()

			_, err = c.Files().Stat(context.Background(), "/workspace/hello.txt", StatOptions{})
			var sdkErr *Error
			if !errors.As(err, &sdkErr) || sdkErr.Code != tc.wantCode || !errors.Is(err, tc.sentinel) {
				t.Fatalf("wrapped context error = %#v, want %s", err, tc.wantCode)
			}
			encoded, _ := json.Marshal(sdkErr)
			for label, text := range map[string]string{
				"Error":    sdkErr.Error(),
				"GoString": fmt.Sprintf("%#v", sdkErr),
				"JSON":     string(encoded),
				"Unwrap":   fmt.Sprint(errors.Unwrap(sdkErr)),
			} {
				if strings.Contains(text, marker) {
					t.Fatalf("%s leaked wrapped provider detail: %q", label, text)
				}
			}
		})
	}

	// Empty and invalid tokens returned dynamically map to Unauthenticated.
	for _, tc := range []struct {
		name       string
		token      string
		wantReason string
	}{
		{name: "empty", token: "", wantReason: "TOKEN_MISSING"},
		{name: "leading space", token: " bad", wantReason: "TOKEN_INVALID"},
		{name: "non-ascii", token: "tok\x80en", wantReason: "TOKEN_INVALID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewSandboxConnection(SandboxConnectionOptions{
				Host: "example.test",
				TokenProvider: SandboxTokenProviderFunc(func(context.Context) (string, error) {
					return tc.token, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_, err = c.Files().Stat(context.Background(), "/workspace/hello.txt", StatOptions{})
			var sdkErr *Error
			if !errors.As(err, &sdkErr) || sdkErr.Code != Unauthenticated || sdkErr.Reason != tc.wantReason || sdkErr.Retryable {
				t.Fatalf("dynamic token %q error = %#v, want Unauthenticated/%s", tc.token, err, tc.wantReason)
			}
		})
	}

	// Blocking TokenProvider honors RequestTimeout on both Stat and Watch, and observes caller Deadline().
	var observedDeadline atomic.Bool
	timeoutConn, err := NewSandboxConnection(SandboxConnectionOptions{
		Host: "example.test",
		TokenProvider: SandboxTokenProviderFunc(func(ctx context.Context) (string, error) {
			if _, ok := ctx.Deadline(); ok {
				observedDeadline.Store(true)
			}
			<-ctx.Done()
			return "", errors.New("provider failed after timeout")
		}),
		RequestTimeout: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer timeoutConn.Close()

	callerCtx, callerCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer callerCancel()
	if _, err := timeoutConn.Files().Stat(callerCtx, "/workspace/hello.txt", StatOptions{}); !errors.As(err, &failure) || failure.Code != DeadlineExceeded {
		t.Fatalf("Stat blocking provider error = %#v, want DeadlineExceeded", err)
	}
	if !observedDeadline.Load() {
		t.Fatal("TokenProvider did not observe caller context Deadline()")
	}
	if _, err := timeoutConn.Files().Watch(context.Background(), "/workspace", WatchOptions{}); !errors.As(err, &failure) || failure.Code != DeadlineExceeded {
		t.Fatalf("Watch blocking provider error = %#v, want DeadlineExceeded", err)
	}
}

type stubTokenProvider struct{ token string }

func (p *stubTokenProvider) RetrieveToken(context.Context) (string, error) { return p.token, nil }

func TestSandboxConnectionHTTP2LargeStreamingWrite401AndStalledDrain(t *testing.T) {
	t.Run("http2 large streaming write 401", func(t *testing.T) {
		env := newDirectEnvdServer(t, "49983-write401.envd.example.test", "valid-token", true)
		httpClient, _, _, _ := newTCP4Client(env, true)
		conn, err := NewSandboxConnection(SandboxConnectionOptions{
			Host:        env.hostWithPort,
			AccessToken: "expired-token",
			HTTPClient:  httpClient,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		// Non-seekable >128 KiB reader triggers HTTP/2 RST_STREAM on early 401.
		large := io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("z"), 256<<10)))
		_, err = conn.Files().Write(context.Background(), "/workspace/big.bin", large, WriteOptions{})
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != Unauthenticated || failure.Reason != "HTTP_401" || failure.Retryable {
			t.Fatalf("HTTP/2 large Write 401 error = %#v, want non-retryable Unauthenticated/HTTP_401", err)
		}
	})

	t.Run("stalled 401 and stalled 200 write complete within drain budget", func(t *testing.T) {
		env := newDirectEnvdServer(t, "49983-stall.envd.example.test", "good-token", false)
		env.stall401 = make(chan struct{})
		env.stall200Write = make(chan struct{})
		defer close(env.stall401)
		defer close(env.stall200Write)

		httpClient, _, _, _ := newTCP4Client(env, false)
		token := "bad-token"
		conn, err := NewSandboxConnection(SandboxConnectionOptions{
			Host: env.hostWithPort,
			TokenProvider: SandboxTokenProviderFunc(func(context.Context) (string, error) {
				return token, nil
			}),
			HTTPClient:     httpClient,
			RequestTimeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		start := time.Now()
		_, err = conn.Files().ReadText(context.Background(), "/workspace/hello.txt", ReadOptions{}, 1024)
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != Unauthenticated || failure.Reason != "HTTP_401" {
			t.Fatalf("stalled 401 error = %#v", err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("stalled 401 blocked for %v", time.Since(start))
		}

		token = "good-token"
		start = time.Now()
		info, err := conn.Files().Write(context.Background(), "/workspace/ok.txt", strings.NewReader("ok"), WriteOptions{})
		if err != nil || info.Path != "/workspace/ok.txt" {
			t.Fatalf("stalled 200 Write = %#v, %v", info, err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("stalled 200 Write blocked for %v", time.Since(start))
		}
	})
}

func TestSandboxConnectionRejectsRedirectsAndPreservesCallerCheckRedirect(t *testing.T) {
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("redirect target must never be contacted")
		w.WriteHeader(http.StatusOK)
	}))
	defer redirectTarget.Close()

	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
			env := newDirectEnvdServer(t, "49983-redir.envd.example.test", "secret-token", true)
			env.redirectTarget = redirectTarget.URL
			env.redirectCode = status

			httpClient, _, _, _ := newTCP4Client(env, true)
			callerRedirectCalled := false
			origCheck := func(*http.Request, []*http.Request) error {
				callerRedirectCalled = true
				return nil
			}
			httpClient.CheckRedirect = origCheck

			conn, err := NewSandboxConnection(SandboxConnectionOptions{
				Host:        env.hostWithPort,
				AccessToken: "secret-token",
				HTTPClient:  httpClient,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			_, err = conn.Files().ReadText(context.Background(), "/workspace/hello.txt", ReadOptions{}, 1024)
			var failure *Error
			if !errors.As(err, &failure) || failure.Reason != fmt.Sprintf("HTTP_%d", status) {
				t.Fatalf("redirect %d error = %#v", status, err)
			}
			if callerRedirectCalled {
				t.Fatal("caller CheckRedirect was invoked")
			}
			// Verify caller's httpClient.CheckRedirect was not overwritten.
			if err := httpClient.CheckRedirect(nil, nil); err != nil || !callerRedirectCalled {
				t.Fatalf("caller CheckRedirect was mutated: err=%v called=%v", err, callerRedirectCalled)
			}
		})
	}
}

func TestSandboxConnectionNilZeroValueAndConcurrentReadClose(t *testing.T) {
	var nilConn *SandboxConnection
	var zeroConn SandboxConnection
	for name, conn := range map[string]*SandboxConnection{"nil": nilConn, "zero": &zeroConn} {
		if err := conn.Close(); err != nil {
			t.Fatalf("%s Close = %v", name, err)
		}
		var failure *Error
		if _, err := conn.Files().Stat(context.Background(), "/tmp/a", StatOptions{}); !errors.As(err, &failure) || failure.Code != Conflict || failure.Reason != "CONNECTION_CLOSED" {
			t.Fatalf("%s Files().Stat = %#v", name, err)
		}
		if _, err := conn.Commands().Run(context.Background(), "echo", CommandOptions{}); !errors.As(err, &failure) || failure.Code != Conflict || failure.Reason != "CONNECTION_CLOSED" {
			t.Fatalf("%s Commands().Run = %#v", name, err)
		}
	}
	var nilFiles *Files
	var nilCommands *Commands
	var failure *Error
	if _, err := nilFiles.Stat(context.Background(), "/tmp/a", StatOptions{}); !errors.As(err, &failure) || failure.Code != Conflict {
		t.Fatalf("nilFiles.Stat = %#v", err)
	}
	if _, err := nilCommands.Run(context.Background(), "echo", CommandOptions{}); !errors.As(err, &failure) || failure.Code != Conflict {
		t.Fatalf("nilCommands.Run = %#v", err)
	}

	// Concurrent Close while Files().Read stream is actively reading must cleanly fail with CONNECTION_CLOSED.
	env := newDirectEnvdServer(t, "49983-readclose.envd.example.test", "read-token", true)
	env.readBlock = make(chan struct{})
	defer close(env.readBlock)
	httpClient, _, _, _ := newTCP4Client(env, true)

	conn, err := NewSandboxConnection(SandboxConnectionOptions{
		Host:        env.hostWithPort,
		AccessToken: "read-token",
		HTTPClient:  httpClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := conn.Files().Read(context.Background(), "/workspace/hello.txt", ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	first := make([]byte, 5)
	if _, err := io.ReadFull(reader, first); err != nil {
		t.Fatal(err)
	}

	readErrCh := make(chan error, 1)
	go func() {
		_, readErr := io.ReadAll(reader)
		readErrCh <- readErr
	}()
	time.Sleep(20 * time.Millisecond)
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	readErr := <-readErrCh
	if !errors.As(readErr, &failure) || failure.Code != Conflict || failure.Reason != "CONNECTION_CLOSED" {
		t.Fatalf("active Read after concurrent Close = %#v, want Conflict/CONNECTION_CLOSED", readErr)
	}
}

func TestSandboxConnectionDelayedEndStreamPreservesExitAndRejectsControls(t *testing.T) {
	hostname := "49983-endrace.envd.example.test"
	cert, pool := generateTestTLSConfig(t, hostname)
	subscribed := make(chan struct{})
	endSent := make(chan struct{})
	releaseStream := make(chan struct{})
	defer close(releaseStream)
	var inputCalls, signalCalls atomic.Int32

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/process.Process/Start":
			w.Header().Set("Content-Type", "application/connect+json")
			writeCommandFrame(w, 0, []byte(`{"event":{"start":{"pid":101}}}`))
			select {
			case <-subscribed:
			case <-r.Context().Done():
				return
			}
			writeCommandFrame(w, 0, []byte(`{"event":{"end":{"exitCode":7,"exited":true,"status":"exited"}}}`))
			close(endSent)
			// Delay Connect end-stream frame beyond the drain window.
			select {
			case <-r.Context().Done():
			case <-releaseStream:
			}
		case "/process.Process/SendInput":
			inputCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
		case "/process.Process/SendSignal":
			signalCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2", "http/1.1"}}
	server.StartTLS()
	defer server.Close()

	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	hostWithPort := net.JoinHostPort(hostname, port)
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	httpClient := &http.Client{Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", server.Listener.Addr().String())
		},
	}}

	conn, err := NewSandboxConnection(SandboxConnectionOptions{
		Host:        hostWithPort,
		AccessToken: "endrace-token",
		HTTPClient:  httpClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	handle, err := conn.Commands().Start(context.Background(), "delayed-end", StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	events := handle.Events()
	close(subscribed)
	<-endSent
	// Wait for CommandExit to be delivered on Events() while the HTTP stream is still open!
	select {
	case ev := <-events:
		if ev.Type != CommandExit || ev.Exit == nil || ev.Exit.Code != 7 {
			t.Fatalf("unexpected event = %#v, want CommandExit(7)", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("CommandExit was delayed behind tail-frame drain")
	}

	// While the trailing Connect end-stream frame is still pending, Write/Signal must
	// immediately fail with Conflict/COMMAND_ENDED and send zero remote RPCs.
	var failure *Error
	if err := handle.Write(context.Background(), []byte("late")); !errors.As(err, &failure) || failure.Code != Conflict || failure.Reason != "COMMAND_ENDED" {
		t.Fatalf("Write after ProcessEnd = %#v, want Conflict/COMMAND_ENDED", err)
	}
	if err := handle.Signal(context.Background(), SignalTERM); !errors.As(err, &failure) || failure.Code != Conflict || failure.Reason != "COMMAND_ENDED" {
		t.Fatalf("Signal after ProcessEnd = %#v, want Conflict/COMMAND_ENDED", err)
	}
	if inputCalls.Load() != 0 || signalCalls.Load() != 0 {
		t.Fatalf("control RPC sent after ProcessEnd: inputs=%d signals=%d", inputCalls.Load(), signalCalls.Load())
	}

	// Close() racing with tail-frame drain must preserve the exit code in Wait()!
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	res, err := handle.Wait(context.Background())
	if err != nil || res.ExitCode != 7 {
		t.Fatalf("Wait after ProcessEnd+Close = %#v, %v; want ExitCode=7, nil", res, err)
	}
}

func TestSandboxConnectionShortBudgetAndStalledJSON401PreserveUnauthenticated(t *testing.T) {
	t.Run("stalled JSON 401 on Connect unary completes within drain budget", func(t *testing.T) {
		hostname := "49983-json401.envd.example.test"
		cert, pool := generateTestTLSConfig(t, hostname)
		stalled := make(chan struct{})
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"code":"unauthenticated","message":"partial`)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-stalled:
			}
		}))
		server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"}}
		server.StartTLS()
		defer server.Close()
		defer close(stalled)

		_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		httpClient := &http.Client{Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "tcp4", server.Listener.Addr().String())
			},
		}}

		conn, err := NewSandboxConnection(SandboxConnectionOptions{
			Host:           net.JoinHostPort(hostname, port),
			AccessToken:    "expired-token",
			HTTPClient:     httpClient,
			RequestTimeout: 500 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		start := time.Now()
		_, err = conn.Files().Stat(context.Background(), "/workspace/hello.txt", StatOptions{})
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != Unauthenticated || failure.Retryable {
			t.Fatalf("stalled JSON 401 Stat = %#v, want non-retryable Unauthenticated", err)
		}
		if time.Since(start) >= 350*time.Millisecond {
			t.Fatalf("stalled JSON 401 consumed request timeout instead of 100ms drain budget: %v", time.Since(start))
		}
	})

	t.Run("short RequestTimeout under 100ms still preserves 401 over DeadlineExceeded", func(t *testing.T) {
		hostname := "49983-short401.envd.example.test"
		cert, pool := generateTestTLSConfig(t, hostname)
		stalled := make(chan struct{})
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"code":"unauthenticated","message":"stall`)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-stalled:
			}
		}))
		server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"}}
		server.StartTLS()
		defer server.Close()
		defer close(stalled)

		_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		httpClient := &http.Client{Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "tcp4", server.Listener.Addr().String())
			},
		}}

		conn, err := NewSandboxConnection(SandboxConnectionOptions{
			Host:           net.JoinHostPort(hostname, port),
			AccessToken:    "expired-token",
			HTTPClient:     httpClient,
			RequestTimeout: 45 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		var failure *Error
		if _, err := conn.Files().ReadText(context.Background(), "/workspace/hello.txt", ReadOptions{}, 1024); !errors.As(err, &failure) || failure.Code != Unauthenticated {
			t.Fatalf("short-budget ReadText 401 = %#v, want Unauthenticated", err)
		}
		if _, err := conn.Files().Write(context.Background(), "/workspace/a.txt", strings.NewReader("hi"), WriteOptions{}); !errors.As(err, &failure) || failure.Code != Unauthenticated {
			t.Fatalf("short-budget Write 401 = %#v, want Unauthenticated", err)
		}
		if _, err := conn.Files().Stat(context.Background(), "/workspace/hello.txt", StatOptions{}); !errors.As(err, &failure) || failure.Code != Unauthenticated {
			t.Fatalf("short-budget Stat 401 = %#v, want Unauthenticated", err)
		}
		if _, err := conn.Commands().Run(context.Background(), "echo hi", CommandOptions{}); !errors.As(err, &failure) || failure.Code != Unauthenticated {
			t.Fatalf("short-budget Commands.Run 401 = %#v, want Unauthenticated", err)
		}
	})

	t.Run("exact 4096-byte chunked HTTP/1.1 401 body still reuses pool", func(t *testing.T) {
		hostname := "49983-exact4k.envd.example.test"
		cert, pool := generateTestTLSConfig(t, hostname)
		exact4k := bytes.Repeat([]byte("e"), 4096)
		var expectToken atomic.Value
		expectToken.Store("new-token")
		var newConns atomic.Int32

		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Access-Token") != expectToken.Load().(string) {
				// Force Transfer-Encoding: chunked by flushing headers before writing exact 4096 bytes.
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusUnauthorized)
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				_, _ = w.Write(exact4k)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok")
		}))
		server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"}}
		server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				newConns.Add(1)
			}
		}
		server.StartTLS()
		defer server.Close()

		_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
		var dials atomic.Int32
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		httpClient := &http.Client{Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				dials.Add(1)
				return dialer.DialContext(ctx, "tcp4", server.Listener.Addr().String())
			},
		}}

		var token atomic.Value
		token.Store("old-token")
		conn, err := NewSandboxConnection(SandboxConnectionOptions{
			Host: net.JoinHostPort(hostname, port),
			TokenProvider: SandboxTokenProviderFunc(func(context.Context) (string, error) {
				return token.Load().(string), nil
			}),
			HTTPClient: httpClient,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		var failure *Error
		if _, err := conn.Files().ReadText(context.Background(), "/a", ReadOptions{}, 1024); !errors.As(err, &failure) || failure.Code != Unauthenticated {
			t.Fatalf("exact 4096-byte 401 = %#v, want Unauthenticated", err)
		}

		token.Store("new-token")
		var reused bool
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
		})
		if text, err := conn.Files().ReadText(ctx, "/a", ReadOptions{}, 1024); err != nil || text != "ok" {
			t.Fatalf("post-4k-401 ReadText = %q, %v", text, err)
		}
		if !reused || dials.Load() != 1 || newConns.Load() != 1 {
			t.Fatalf("exact 4096-byte chunked 401 failed pool reuse: reused=%v dials=%d conns=%d", reused, dials.Load(), newConns.Load())
		}
	})
}

func TestSandboxConnectionPostStartUnaryRPCsHonorRequestTimeout(t *testing.T) {
	t.Run("CommandHandle Write and Signal honor RequestTimeout on blocked TokenProvider", func(t *testing.T) {
		env := newDirectEnvdServer(t, "49983-ctrlto.envd.example.test", "ctrl-token", true)
		env.processBlock = make(chan struct{})
		defer close(env.processBlock)
		httpClient, _, _, _ := newTCP4Client(env, true)

		var blockProvider atomic.Bool
		conn, err := NewSandboxConnection(SandboxConnectionOptions{
			Host: env.hostWithPort,
			TokenProvider: SandboxTokenProviderFunc(func(ctx context.Context) (string, error) {
				if blockProvider.Load() {
					<-ctx.Done()
					return "", ctx.Err()
				}
				return "ctrl-token", nil
			}),
			HTTPClient:     httpClient,
			RequestTimeout: 60 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		handle, err := conn.Commands().Start(context.Background(), "block", StartOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer handle.Close()

		blockProvider.Store(true)
		var failure *Error
		start := time.Now()
		if err := handle.Write(context.Background(), []byte("x")); !errors.As(err, &failure) || failure.Code != DeadlineExceeded {
			t.Fatalf("Write blocked provider = %#v, want DeadlineExceeded", err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("Write blocked for %v", time.Since(start))
		}
		start = time.Now()
		if err := handle.Signal(context.Background(), SignalTERM); !errors.As(err, &failure) || failure.Code != DeadlineExceeded {
			t.Fatalf("Signal blocked provider = %#v, want DeadlineExceeded", err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("Signal blocked for %v", time.Since(start))
		}

		// Verify writeGate was released so a subsequent Write succeeds once provider recovers.
		blockProvider.Store(false)
		if err := handle.Write(context.Background(), []byte("recovered")); err != nil {
			t.Fatalf("Write after timeout recovery failed: %v", err)
		}
	})

	t.Run("CommandHandle Write/Signal and Watch IncludeEntry Stat honor RequestTimeout on stalled peer", func(t *testing.T) {
		hostname := "49983-ackto.envd.example.test"
		cert, pool := generateTestTLSConfig(t, hostname)
		release := make(chan struct{})
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/process.Process/Start":
				w.Header().Set("Content-Type", "application/connect+json")
				writeCommandFrame(w, 0, []byte(`{"event":{"start":{"pid":101}}}`))
				select {
				case <-r.Context().Done():
				case <-release:
				}
			case "/process.Process/SendInput", "/process.Process/SendSignal", "/filesystem.Filesystem/Stat":
				// Stall until client RequestTimeout cancels the RPC.
				select {
				case <-r.Context().Done():
				case <-release:
				}
			case "/filesystem.Filesystem/WatchDir":
				w.Header().Set("Content-Type", "application/connect+json")
				writeCommandFrame(w, 0, []byte(`{"start":{}}`))
				writeCommandFrame(w, 0, []byte(`{"filesystem":{"name":"a.txt","type":"EVENT_TYPE_WRITE"}}`))
				select {
				case <-r.Context().Done():
				case <-release:
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		server.EnableHTTP2 = true
		server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2", "http/1.1"}}
		server.StartTLS()
		defer server.Close()
		defer close(release)

		_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		httpClient := &http.Client{Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "tcp4", server.Listener.Addr().String())
			},
		}}

		conn, err := NewSandboxConnection(SandboxConnectionOptions{
			Host:           net.JoinHostPort(hostname, port),
			AccessToken:    "ackto-token",
			HTTPClient:     httpClient,
			RequestTimeout: 60 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		handle, err := conn.Commands().Start(context.Background(), "sleep", StartOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer handle.Close()

		var failure *Error
		if err := handle.Write(context.Background(), []byte("hi")); !errors.As(err, &failure) || failure.Code != DeadlineExceeded {
			t.Fatalf("Write stalled ACK = %#v, want DeadlineExceeded", err)
		}
		if err := handle.Signal(context.Background(), SignalTERM); !errors.As(err, &failure) || failure.Code != DeadlineExceeded {
			t.Fatalf("Signal stalled ACK = %#v, want DeadlineExceeded", err)
		}

		watch, err := conn.Files().Watch(context.Background(), "/workspace", WatchOptions{IncludeEntry: true})
		if err != nil {
			t.Fatal(err)
		}
		defer watch.Close()
		select {
		case ev := <-watch.Events():
			if ev.Path != "/workspace/a.txt" || ev.Entry != nil {
				t.Fatalf("watch event with stalled Stat = %#v, want path=/workspace/a.txt Entry=nil", ev)
			}
		case <-time.After(time.Second):
			t.Fatal("Watch IncludeEntry Stat hung indefinitely despite RequestTimeout")
		}
	})
}

func TestSandboxConnectionConnectUnaryNon2xxMatrixConsistentAcrossBudgets(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		wantCode  ErrorCode
		retryable bool
	}{
		{name: "400", status: http.StatusBadRequest, wantCode: Internal, retryable: false},
		{name: "401", status: http.StatusUnauthorized, wantCode: Unauthenticated, retryable: false},
		{name: "403", status: http.StatusForbidden, wantCode: PermissionDenied, retryable: false},
		{name: "404", status: http.StatusNotFound, wantCode: Protocol, retryable: false},
		{name: "429", status: http.StatusTooManyRequests, wantCode: Unavailable, retryable: true},
		{name: "500", status: http.StatusInternalServerError, wantCode: Internal, retryable: false},
		{name: "503", status: http.StatusServiceUnavailable, wantCode: Unavailable, retryable: true},
		{name: "302", status: http.StatusFound, wantCode: Internal, retryable: false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			hostname := fmt.Sprintf("49983-stalled-%s.envd.example.test", tc.name)
			cert, pool := generateTestTLSConfig(t, hostname)
			stalled := make(chan struct{})
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status == http.StatusFound {
					w.Header().Set("Location", "https://redirect.example.test/denied")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"code":"incomplete`)
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				select {
				case <-r.Context().Done():
				case <-stalled:
				}
			}))
			server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"}}
			server.StartTLS()
			defer server.Close()
			defer close(stalled)

			_, port, err := net.SplitHostPort(server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			hostWithPort := net.JoinHostPort(hostname, port)

			runWithTimeout := func(timeout time.Duration) *Error {
				dialer := &net.Dialer{Timeout: 5 * time.Second}
				httpClient := &http.Client{Transport: &http.Transport{
					TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
					DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
						return dialer.DialContext(ctx, "tcp4", server.Listener.Addr().String())
					},
				}}
				conn, err := NewSandboxConnection(SandboxConnectionOptions{
					Host:           hostWithPort,
					AccessToken:    "matrix-token",
					HTTPClient:     httpClient,
					RequestTimeout: timeout,
				})
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()

				_, statErr := conn.Files().Stat(context.Background(), "/workspace/hello.txt", StatOptions{})
				var failure *Error
				if !errors.As(statErr, &failure) {
					t.Fatalf("timeout=%v Stat error = %#v, want *Error", timeout, statErr)
				}
				if failure.Code != tc.wantCode || failure.Retryable != tc.retryable {
					t.Fatalf("timeout=%v Stat error = %#v, want Code=%s Retryable=%v", timeout, failure, tc.wantCode, tc.retryable)
				}

				if tc.status == http.StatusNotFound {
					exists, existsErr := conn.Files().Exists(context.Background(), "/workspace/hello.txt", ExistsOptions{})
					var existsFailure *Error
					if exists || !errors.As(existsErr, &existsFailure) || existsFailure.Code != Protocol {
						t.Fatalf("timeout=%v Files.Exists on stalled HTTP 404 = (%v, %#v), want (false, Protocol)", timeout, exists, existsErr)
					}
				}
				return failure
			}

			shortErr := runWithTimeout(45 * time.Millisecond)
			longErr := runWithTimeout(time.Second)
			if shortErr.Code != longErr.Code || shortErr.Retryable != longErr.Retryable || shortErr.Reason != longErr.Reason {
				t.Fatalf("short vs long budget mismatch: short=%#v long=%#v", shortErr, longErr)
			}
		})
	}
}

func TestSandboxConnectionInFlightControlsAbortOnProcessEndDuringTailDrain(t *testing.T) {
	hostname := "49983-inflight-end.envd.example.test"
	cert, pool := generateTestTLSConfig(t, hostname)
	sendEnd := make(chan struct{})
	releaseStream := make(chan struct{})
	defer close(releaseStream)
	var inputCalls, signalCalls atomic.Int32

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/process.Process/Start":
			w.Header().Set("Content-Type", "application/connect+json")
			writeCommandFrame(w, 0, []byte(`{"event":{"start":{"pid":303}}}`))
			select {
			case <-sendEnd:
			case <-r.Context().Done():
				return
			}
			writeCommandFrame(w, 0, []byte(`{"event":{"end":{"exitCode":0,"exited":true,"status":"exited"}}}`))
			// Keep the stream open past ProcessEnd so drainAndClose sits in the 100ms window.
			select {
			case <-r.Context().Done():
			case <-releaseStream:
			}
		case "/process.Process/SendInput":
			inputCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
		case "/process.Process/SendSignal":
			signalCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2", "http/1.1"}}
	server.StartTLS()
	defer server.Close()

	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	httpClient := &http.Client{Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", server.Listener.Addr().String())
		},
	}}

	var blockControls atomic.Bool
	entered := make(chan struct{}, 2)
	releaseProvider := make(chan struct{})
	conn, err := NewSandboxConnection(SandboxConnectionOptions{
		Host:       net.JoinHostPort(hostname, port),
		HTTPClient: httpClient,
		TokenProvider: SandboxTokenProviderFunc(func(_ context.Context) (string, error) {
			if !blockControls.Load() {
				return "live-token", nil
			}
			// Deliberately ignore ctx.Done() and return a valid token once released
			// after CommandExit to prove resolveToken + ctrlCtx prevent any wire RPC.
			entered <- struct{}{}
			<-releaseProvider
			return "live-token", nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	handle, err := conn.Commands().Start(context.Background(), "work", StartOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer handle.Close()
	events := handle.Events()

	// Start in-flight Write and Signal BEFORE ProcessEnd so both pass h.active()
	// and block inside TokenProvider.
	blockControls.Store(true)
	writeErrCh := make(chan error, 1)
	signalErrCh := make(chan error, 1)
	go func() { writeErrCh <- handle.Write(context.Background(), []byte("late-input")) }()
	go func() { signalErrCh <- handle.Signal(context.Background(), SignalTERM) }()
	<-entered
	<-entered

	// Deliver ProcessEnd while keeping the Connect tail frame delayed.
	close(sendEnd)
	select {
	case ev := <-events:
		if ev.Type != CommandExit || ev.Exit == nil || ev.Exit.Code != 0 {
			t.Fatalf("unexpected event = %#v, want CommandExit(0)", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for CommandExit")
	}

	// Unblock TokenProvider during the tail-frame drain window; both in-flight
	// calls must abort with Canceled (matching TestConformanceCommandEndBeforeInputACK)
	// and send zero remote RPCs.
	close(releaseProvider)
	var failure *Error
	if err := <-writeErrCh; !errors.As(err, &failure) || failure.Code != Canceled {
		t.Fatalf("in-flight Write after ProcessEnd = %#v, want Canceled", err)
	}
	if err := <-signalErrCh; !errors.As(err, &failure) || failure.Code != Canceled {
		t.Fatalf("in-flight Signal after ProcessEnd = %#v, want Canceled", err)
	}
	if inputCalls.Load() != 0 || signalCalls.Load() != 0 {
		t.Fatalf("in-flight control RPC leaked after ProcessEnd: inputs=%d signals=%d", inputCalls.Load(), signalCalls.Load())
	}
}

func TestSandboxConnectionWatchIncludeEntryCancelOnFullBufferPreservesReason(t *testing.T) {
	runCase := func(t *testing.T, cancelBy string, wantCode ErrorCode, wantReason string) {
		t.Helper()
		hostname := fmt.Sprintf("49983-watchcancel-%s.envd.example.test", cancelBy)
		cert, pool := generateTestTLSConfig(t, hostname)
		statEntered := make(chan struct{})
		releaseWatch := make(chan struct{})
		defer close(releaseWatch)
		var statCalls atomic.Int32

		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/filesystem.Filesystem/WatchDir":
				w.Header().Set("Content-Type", "application/connect+json")
				writeCommandFrame(w, 0, []byte(`{"start":{}}`))
				writeCommandFrame(w, 0, []byte(`{"filesystem":{"name":"first.txt","type":"EVENT_TYPE_WRITE"}}`))
				writeCommandFrame(w, 0, []byte(`{"filesystem":{"name":"second.txt","type":"EVENT_TYPE_WRITE"}}`))
				select {
				case <-r.Context().Done():
				case <-releaseWatch:
				}
			case "/filesystem.Filesystem/Stat":
				if statCalls.Add(1) == 1 {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"entry":{"name":"first.txt","path":"/workspace/first.txt","type":"FILE_TYPE_FILE","size":1}}`)
					return
				}
				close(statEntered)
				<-r.Context().Done()
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		server.EnableHTTP2 = true
		server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2", "http/1.1"}}
		server.StartTLS()
		defer server.Close()

		_, port, err := net.SplitHostPort(server.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		dialer := &net.Dialer{Timeout: 5 * time.Second}
		httpClient := &http.Client{Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "tcp4", server.Listener.Addr().String())
			},
		}}

		conn, err := NewSandboxConnection(SandboxConnectionOptions{
			Host:           net.JoinHostPort(hostname, port),
			AccessToken:    "watchcancel-token",
			HTTPClient:     httpClient,
			RequestTimeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		watchCtx, cancelWatch := context.WithCancel(context.Background())
		defer cancelWatch()
		watch, err := conn.Files().Watch(watchCtx, "/workspace", WatchOptions{IncludeEntry: true, Buffer: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer watch.Close()

		// Wait until first.txt fills the 1-slot buffer and second.txt is blocked in StatFile.
		select {
		case <-statEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("second watch event did not enter StatFile")
		}

		switch cancelBy {
		case "conn-close":
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
		case "ctx-cancel":
			cancelWatch()
		case "handle-close":
			if err := watch.Close(); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("unknown cancel mode %q", cancelBy)
		}

		// Drain buffered event and wait for Events() channel to close.
		done := make(chan struct{})
		go func() {
			for range watch.Events() {
			}
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("watch.Events() did not close after cancellation")
		}

		var failure *Error
		if err := watch.Err(); !errors.As(err, &failure) || failure.Code != wantCode || (wantReason != "" && failure.Reason != wantReason) {
			t.Fatalf("watch.Err() on %s with full buffer = %#v, want Code=%s Reason=%q (not WATCH_BUFFER_FULL)", cancelBy, err, wantCode, wantReason)
		}
	}

	t.Run("conn close", func(t *testing.T) {
		runCase(t, "conn-close", Conflict, "CONNECTION_CLOSED")
	})
	t.Run("caller cancel", func(t *testing.T) {
		runCase(t, "ctx-cancel", Canceled, "")
	})
	t.Run("handle close", func(t *testing.T) {
		runCase(t, "handle-close", Canceled, "")
	})
}
