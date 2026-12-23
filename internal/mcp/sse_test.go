package mcp

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/server"
)

const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

func setAuthEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, k := range []string{"MCP_API_KEY", "OIDC_INTROSPECTION_URL", "OIDC_CLIENT_ID", "OIDC_CLIENT_SECRET", "ALLOW_NO_AUTH"} {
		t.Setenv(k, env[k])
	}
}

func startSSE(t *testing.T, env map[string]string) string {
	t.Helper()
	setAuthEnv(t, env)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	s := &PortainerMCPServer{srv: server.NewMCPServer("test", "1")}
	errs := make(chan error, 1)
	go func() { errs <- s.StartSSE(addr) }()
	for i := 0; i < 100; i++ {
		select {
		case err := <-errs:
			t.Fatalf("server exited: %v", err)
		default:
		}
		if c, err := net.Dial("tcp", addr); err == nil {
			c.Close()
			return addr
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("server did not start")
	return ""
}

func status(t *testing.T, addr, auth string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/mcp", strings.NewReader(initBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestStartSSERefusesWithoutAuth(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"nothing set":         {},
		"OIDC without secret": {"OIDC_INTROSPECTION_URL": "http://127.0.0.1:9/", "OIDC_CLIENT_ID": "x"},
	} {
		t.Run(name, func(t *testing.T) {
			setAuthEnv(t, env)
			s := &PortainerMCPServer{srv: server.NewMCPServer("test", "1")}
			errs := make(chan error, 1)
			go func() { errs <- s.StartSSE("127.0.0.1:0") }()
			select {
			case err := <-errs:
				if err == nil || !strings.Contains(err.Error(), "refusing to start") {
					t.Fatalf("unexpected error: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("server started without auth")
			}
		})
	}
}

func TestStartSSEChecksAuth(t *testing.T) {
	introspection := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("token") == "good" {
			w.Write([]byte(`{"active":true}`))
			return
		}
		w.Write([]byte(`{"active":false}`))
	}))
	defer introspection.Close()

	for name, tc := range map[string]struct {
		env  map[string]string
		good string
	}{
		"static key only": {map[string]string{"MCP_API_KEY": "secret"}, "Bearer secret"},
		"OIDC only": {map[string]string{
			"OIDC_INTROSPECTION_URL": introspection.URL, "OIDC_CLIENT_ID": "c", "OIDC_CLIENT_SECRET": "s",
		}, "Bearer good"},
	} {
		t.Run(name, func(t *testing.T) {
			addr := startSSE(t, tc.env)
			for _, auth := range []string{"", "Bearer ", "Bearer bad"} {
				if got := status(t, addr, auth); got != http.StatusUnauthorized {
					t.Errorf("auth %q: got %d, want 401", auth, got)
				}
			}
			if got := status(t, addr, tc.good); got != http.StatusOK {
				t.Errorf("valid auth: got %d, want 200", got)
			}
		})
	}
}

func TestStartSSEAllowNoAuthIsExplicit(t *testing.T) {
	addr := startSSE(t, map[string]string{"ALLOW_NO_AUTH": "true"})
	if got := status(t, addr, ""); got != http.StatusOK {
		t.Errorf("got %d, want 200", got)
	}
}
