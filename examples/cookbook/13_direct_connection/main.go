// Direct SandboxConnection with an IPv4-only HTTP transport and token rotation.
// Set AGR_SANDBOX_HOST (hostname or host:port, without scheme) and
// AGR_SANDBOX_TOKEN (for example an AGS instance token or E2B gateway token).
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	agr "github.com/TencentCloudAgentRuntime/agr-go-sdk"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() (err error) {
	host := os.Getenv("AGR_SANDBOX_HOST")
	initialToken := os.Getenv("AGR_SANDBOX_TOKEN")
	if host == "" || initialToken == "" {
		return errors.New("AGR_SANDBOX_HOST and AGR_SANDBOX_TOKEN are required")
	}

	// Force IPv4 dialing only for this sandbox HTTP client without changing
	// http.DefaultTransport or disabling TLS SNI / certificate verification.
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	transport.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, "tcp4", addr)
	}
	httpClient := &http.Client{Transport: transport}

	// Store the active token in an atomic value so callers can rotate tokens
	// without tearing down the underlying HTTP connection pool.
	var currentToken atomic.Value
	currentToken.Store(initialToken)

	conn, err := agr.NewSandboxConnection(agr.SandboxConnectionOptions{
		Host: host,
		TokenProvider: agr.SandboxTokenProviderFunc(func(context.Context) (string, error) {
			return currentToken.Load().(string), nil
		}),
		HTTPClient: httpClient,
	})
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, conn.Close())
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	demoPath := fmt.Sprintf("/tmp/agr-direct-demo-%d.txt", time.Now().UnixNano())
	info, err := conn.Files().Write(ctx, demoPath, strings.NewReader("hello direct runtime"), agr.WriteOptions{})
	if err != nil {
		return err
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		err = errors.Join(err, conn.Files().Remove(cleanup, info.Path, agr.RemoveOptions{}))
	}()

	text, err := conn.Files().ReadText(ctx, info.Path, agr.ReadOptions{}, 1024)
	if err != nil {
		return err
	}
	result, err := conn.Commands().Run(ctx, "/bin/sh", agr.CommandOptions{
		Args: []string{"-c", "printf 'direct-ok'"},
	})
	if err != nil {
		return err
	}
	fmt.Printf("file=%s content=%q exit=%d stdout=%s\n", info.Path, text, result.ExitCode, result.Stdout)
	return nil
}
