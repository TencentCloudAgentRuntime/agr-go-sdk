package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrivateWireBoundaryRejectsRootWireImport(t *testing.T) {
	for name, imported := range map[string]string{
		"connect":   "connectrpc.com/connect",
		"generated": "github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/gen/process",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeFixture(t, root, "wire.go", "package agr\nimport _ \""+imported+"\"\n")
			failures := privateWireBoundaryFailures(root)
			if !containsFailure(failures, "imports private wire package") {
				t.Fatalf("failures = %v", failures)
			}
		})
	}
}

func TestPrivateWireBoundaryAllowsDataPlaneGeneratedImport(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "internal/dataplane/files.go", `package dataplane
import _ "github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/gen/filesystem"
`)
	if failures := privateWireBoundaryFailures(root); len(failures) != 0 {
		t.Fatalf("failures = %v", failures)
	}
}

func TestPrivateWireBoundaryRejectsGeneratedImportOutsideDataPlane(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "internal/other/wire.go", `package other
import _ "github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/gen/process"
`)
	failures := privateWireBoundaryFailures(root)
	if !containsFailure(failures, "outside internal/dataplane") {
		t.Fatalf("failures = %v", failures)
	}
}

func TestPrivateWireBoundaryRejectsClientEscapeHatches(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "internal/dataplane/client.go", `package dataplane
type Client struct{}
func (*Client) BaseURL() string { return "" }
func Request[T any](*Client, *T, string) {}
`)
	failures := privateWireBoundaryFailures(root)
	if !containsFailure(failures, "Client.BaseURL") || !containsFailure(failures, "escape hatch Request") {
		t.Fatalf("failures = %v", failures)
	}
}

func TestPrivateWireBoundaryRejectsRootConnectionMaterial(t *testing.T) {
	t.Run("endpoint and dataplane.New", func(t *testing.T) {
		root := t.TempDir()
		writeFixture(t, root, "runtime.go", `package agr
import wire "github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/dataplane"
var _ = wire.New("https://49983-instance.region.tencentags.com", "token", nil)
`)
		failures := privateWireBoundaryFailures(root)
		if !containsFailure(failures, "runtime endpoint outside internal/dataplane") || !containsFailure(failures, "constructs a raw data-plane client") {
			t.Fatalf("failures = %v", failures)
		}
	})
	t.Run("dataplane.NewDirect alone", func(t *testing.T) {
		root := t.TempDir()
		writeFixture(t, root, "direct.go", `package agr
import wire "github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/dataplane"
var _ = wire.NewDirect("https://example.invalid", "token", nil, nil)
`)
		failures := privateWireBoundaryFailures(root)
		if !containsFailure(failures, "constructs a raw data-plane client") {
			t.Fatalf("NewDirect failure missing: %v", failures)
		}
	})
}

func TestDocumentAndPathChecksSkipWorktreeGitFile(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, ".git", "gitdir: /data/"+"workspace/main/.git/worktrees/feature\n")
	writeFixture(t, root, "README.md", "# Test\n")
	if failures := documentAndPathFailures(root); len(failures) != 0 {
		t.Fatalf("worktree .git file caused failures = %v", failures)
	}
	writeFixture(t, root, "notes.txt", "leaked /data/"+"workspace/path\n")
	failures := documentAndPathFailures(root)
	if !containsFailure(failures, "notes.txt contains local path") {
		t.Fatalf("failures = %v, want notes.txt local path failure", failures)
	}
}

func TestArchitectureBoundaryRejectsUnapprovedAndForbiddenRootFiles(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "runtime_stream.go", "package agr\n")
	failures := architectureBoundaryFailures(root)
	if !containsFailure(failures, "not an approved public-root") || !containsFailure(failures, "forbidden private-implementation filename") {
		t.Fatalf("failures = %v", failures)
	}
}

func TestArchitectureBoundaryAllowsSessionsFacadeButRejectsAnotherRootFile(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "sessions.go", "package agr\n")
	if failures := architectureBoundaryFailures(root); len(failures) != 0 {
		t.Fatalf("sessions facade failures = %v", failures)
	}
	writeFixture(t, root, "session_transport.go", "package agr\n")
	failures := architectureBoundaryFailures(root)
	if !containsFailure(failures, "not an approved public-root") {
		t.Fatalf("failures = %v", failures)
	}
}

func TestArchitectureBoundaryAllowsRegistriesFacadeButRejectsAnotherRootFile(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "registries.go", "package agr\n")
	if failures := architectureBoundaryFailures(root); len(failures) != 0 {
		t.Fatalf("registries facade failures = %v", failures)
	}
	writeFixture(t, root, "registry_transport.go", "package agr\n")
	failures := architectureBoundaryFailures(root)
	if !containsFailure(failures, "not an approved public-root") || !containsFailure(failures, "forbidden private-implementation filename") {
		t.Fatalf("failures = %v", failures)
	}
}

func TestArchitectureBoundaryRejectsRootCloudSDKImport(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "client.go", `package agr
import _ "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/ags/v20250920"
`)
	failures := architectureBoundaryFailures(root)
	if !containsFailure(failures, "imports concrete Cloud or wire package") {
		t.Fatalf("failures = %v", failures)
	}
}

func TestArchitectureBoundaryRejectsInternalReverseImport(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "internal/runtime/sandbox.go", `package runtime
import _ "github.com/TencentCloudAgentRuntime/agr-go-sdk"
`)
	failures := architectureBoundaryFailures(root)
	if !containsFailure(failures, "imports the public root package") {
		t.Fatalf("failures = %v", failures)
	}
}

func TestArchitectureBoundaryAcceptsApprovedFacadeAndInternalDirection(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "client.go", `package agr
import _ "github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/controlplane"
`)
	writeFixture(t, root, "internal/runtime/sandbox.go", `package runtime
import _ "github.com/TencentCloudAgentRuntime/agr-go-sdk/internal/model"
`)
	if failures := architectureBoundaryFailures(root); len(failures) != 0 {
		t.Fatalf("failures = %v", failures)
	}
}

func writeFixture(t *testing.T, root, name, contents string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func containsFailure(failures []string, fragment string) bool {
	for _, failure := range failures {
		if strings.Contains(failure, fragment) {
			return true
		}
	}
	return false
}
