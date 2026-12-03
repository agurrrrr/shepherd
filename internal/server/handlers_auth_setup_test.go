package server

import (
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/spf13/viper"
)

// A real listener: the loopback check reads the address of the connection.
func startSetupServer(t *testing.T) string {
	t.Helper()
	withAuthTestEnv(t)
	viper.Set("auth_username", "")
	viper.Set("auth_password_hash", "")
	s := &Server{}
	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	app.Get("/api/auth/status", s.handleAuthStatus)
	app.Post("/api/auth/setup", s.handleAuthSetup)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = app.Listener(ln) }()
	t.Cleanup(func() { _ = app.Shutdown() })
	return "http://" + ln.Addr().String()
}

func postSetup(t *testing.T, base, body string, edit func(*http.Request)) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/api/auth/setup", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if edit != nil {
		edit(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestAuthSetupCreatesOneAccount(t *testing.T) {
	base := startSetupServer(t)
	const good = `{"username":"me","password":"long-enough"}`

	for name, edit := range map[string]func(*http.Request){
		"reverse proxy": func(r *http.Request) { r.Header.Set("X-Forwarded-For", "1.2.3.4") },
		"public host":   func(r *http.Request) { r.Host = "shepherd.example.com" },
		"other website": func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
	} {
		if got := postSetup(t, base, good, edit); got != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", name, got)
		}
	}
	for _, bad := range []string{`{"username":"","password":"long-enough"}`, `{"username":"a b","password":"long-enough"}`, `{"username":"me","password":"short"}`} {
		if got := postSetup(t, base, bad, nil); got != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", bad, got)
		}
	}
	if viper.GetString("auth_username") != "" {
		t.Fatal("a refused request created an account")
	}

	if got := postSetup(t, base, good, func(r *http.Request) { r.Header.Set("Origin", base) }); got != http.StatusOK {
		t.Fatalf("status %d", got)
	}
	if viper.GetString("auth_username") != "me" || ComparePassword(viper.GetString("auth_password_hash"), "long-enough") != nil {
		t.Fatal("the account is not stored")
	}
	if got := postSetup(t, base, `{"username":"other","password":"long-enough"}`, nil); got != http.StatusConflict {
		t.Fatalf("second setup: status %d, want 409", got)
	}
}
