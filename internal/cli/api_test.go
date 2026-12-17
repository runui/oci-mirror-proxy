package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runui/oci-mirror-proxy/internal/admin"
	"github.com/runui/oci-mirror-proxy/internal/app"
	"github.com/runui/oci-mirror-proxy/internal/config"
)

func TestDownloadCommandsOverIPC(t *testing.T) {
	cfg := config.Default()
	reg := cfg.Registries["docker.io"]
	reg.Upstreams = []config.Upstream{{URL: "https://fast.example"}}
	cfg.Registries["docker.io"] = reg
	cfg.ApplyDefaults()
	socket := startTestAPI(t, writeConfig(t, cfg))
	for _, tc := range []struct{ command, flag, want string }{
		{"downloads", "--json", `"downloads":[]`},
		{"status", "--verbose", "PROBES OK/TOTAL"},
		{"status", "--json", `"downloaded_bytes":0`},
	} {
		code, out, stderr := run(t, tc.command, tc.flag, "--admin-socket", socket)
		if code != 0 || !strings.Contains(out, tc.want) || (tc.flag == "--json" && !json.Valid([]byte(out))) {
			t.Fatalf("%s %s returned %d: %s %s", tc.command, tc.flag, code, out, stderr)
		}
	}
}

// startTestAPI exercises real IPC without coupling client selection to YAML.
func startTestAPI(t *testing.T, main string) string {
	t.Helper()
	svc, err := app.New(t.Context(), app.Options{ConfigPath: main})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	dir, err := os.MkdirTemp("", "omp-api-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "a.sock")
	listener, err := admin.Listen(socket)
	if err != nil {
		t.Fatal(err)
	}
	server := admin.NewHTTPServer(svc)
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	t.Setenv("OCI_MIRROR_PROXY_CONFIG_HOME", t.TempDir())
	return socket
}
