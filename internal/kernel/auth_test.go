package kernel

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"omni-bot/internal/ai"
)

func TestWebUIStaticSecretAuth(t *testing.T) {
	ctx := t.Context()
	rt, err := NewRuntime(ctx, RuntimeOptions{
		DataDir:        t.TempDir(),
		InitialAI:      ai.NewRegistry(),
		DisableAsyncBg: true,
		WebUISecret:    "test-static-secret-42",
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close(t.Context()) })
	rt.authFailDelay = 0

	spaStub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>omni-bot</html>"))
	})
	srv := httptest.NewServer(rt.Handler(spaStub))
	t.Cleanup(srv.Close)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New: %v", err)
	}
	client := &http.Client{Jar: jar}

	// 1. Static SPA root stays reachable so browser can render the unlock gate.
	resp, err := client.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}

	// 2. Auth status reports enabled=true, authenticated=false before login.
	resp, err = client.Get(srv.URL + "/api/auth/status")
	if err != nil {
		t.Fatalf("GET /api/auth/status: %v", err)
	}
	var status APIAuthStatus
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatalf("decode auth status: %v", err)
	}
	_ = resp.Body.Close()
	if !status.Enabled || status.Authenticated {
		t.Fatalf("unexpected initial auth status: %+v", status)
	}

	// 3. Protected API and /ws reject unauthenticated requests with 401.
	resp, err = client.Get(srv.URL + "/api/dashboard")
	if err != nil {
		t.Fatalf("GET /api/dashboard unauth: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /api/dashboard status = %d, want 401", resp.StatusCode)
	}

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	if _, wsResp, err := websocket.Dial(ctx, wsURL, nil); err == nil {
		t.Fatal("expected unauthenticated WS dial to fail")
	} else if wsResp != nil && wsResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /ws status = %d, want 401", wsResp.StatusCode)
	}

	// 4. Bearer token works for both API and /ws (adapter path).
	bearerReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/dashboard", nil)
	bearerReq.Header.Set("Authorization", "Bearer test-static-secret-42")
	resp, err = http.DefaultClient.Do(bearerReq)
	if err != nil {
		t.Fatalf("bearer GET /api/dashboard: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bearer /api/dashboard status = %d, want 200", resp.StatusCode)
	}

	wsConn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer test-static-secret-42"}},
	})
	if err != nil {
		t.Fatalf("bearer WS dial failed: %v", err)
	}
	_ = wsConn.CloseNow()

	// 5. Wrong secret fails login with 401.
	resp, err = client.Post(srv.URL+"/api/auth/login", "application/json", bytes.NewBufferString(`{"secret":"wrong"}`))
	if err != nil {
		t.Fatalf("POST /api/auth/login wrong: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong login status = %d, want 401", resp.StatusCode)
	}

	// 6. Correct secret sets HttpOnly cookie and unlocks /api/* and /api/auth/status.
	resp, err = client.Post(srv.URL+"/api/auth/login", "application/json", bytes.NewBufferString(`{"secret":"test-static-secret-42"}`))
	if err != nil {
		t.Fatalf("POST /api/auth/login valid: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid login status = %d, want 200", resp.StatusCode)
	}

	resp, err = client.Get(srv.URL + "/api/dashboard")
	if err != nil {
		t.Fatalf("cookie GET /api/dashboard: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cookie /api/dashboard status = %d, want 200", resp.StatusCode)
	}

	// 7. Logout clears cookie and re-locks API.
	resp, err = client.Post(srv.URL+"/api/auth/logout", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /api/auth/logout: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("logout status = %d, want 200", resp.StatusCode)
	}

	resp, err = client.Get(srv.URL + "/api/dashboard")
	if err != nil {
		t.Fatalf("post-logout GET /api/dashboard: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("post-logout /api/dashboard status = %d, want 401", resp.StatusCode)
	}
}
