//go:build windows

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVaultInitSaveFailureDoesNotReportSuccess(t *testing.T) {
	dir := withTempConfigDir(t)
	if err := cmdVaultInit(nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "servers.json.age")
	if err := os.Chmod(path, 0400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0600) })
	var initErr error
	out := captureStdout(t, func() { initErr = cmdVaultInit(nil) })
	if initErr == nil {
		t.Fatal("vault init succeeded with read-only vault")
	}
	if strings.Contains(out, "Vault initialized") || strings.Contains(out, "created") {
		t.Fatalf("success reported on failure: %q", out)
	}
}
