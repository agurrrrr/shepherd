package server

import (
	"errors"
	"net"
	"net/url"
	"strings"
	"sync"
	"unicode"

	"github.com/agurrrrr/shepherd/internal/config"
	"github.com/gofiber/fiber/v2"
	"golang.org/x/crypto/bcrypt"
)

const minSetupPasswordLen = 8

var authSetupMu sync.Mutex

func authConfigured() bool {
	return config.GetString("auth_username") != "" && config.GetString("auth_password_hash") != ""
}

// isLocalBrowser reports whether the request comes straight from a browser on
// this computer. A loopback address alone is not enough: a reverse proxy on
// the host and any website the user has open also connect from loopback.
func isLocalBrowser(c *fiber.Ctx) bool {
	if !c.Context().RemoteIP().IsLoopback() {
		return false
	}
	for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Real-Ip"} {
		if c.Get(h) != "" {
			return false
		}
	}
	host := string(c.Request().Host())
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	if ip := net.ParseIP(strings.Trim(name, "[]")); name != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return false
	}
	if origin := c.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != host {
			return false
		}
	}
	return true
}

// GET /api/auth/status
// Tells the login screen whether to offer the first account.
func (s *Server) handleAuthStatus(c *fiber.Ctx) error {
	configured := authConfigured()
	return success(c, fiber.Map{
		"configured": configured,
		"can_setup":  !configured && isLocalBrowser(c),
	})
}

// POST /api/auth/setup
// Creates the first account, so that a user who started Shepherd with a double
// click needs no terminal. Works once, and only from this computer.
func (s *Server) handleAuthSetup(c *fiber.Ctx) error {
	if !isLocalBrowser(c) {
		return fail(c, fiber.StatusForbidden, "the first account can only be created on the computer that runs Shepherd")
	}
	var req LoginRequest
	if err := c.BodyParser(&req); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}
	name := strings.TrimSpace(req.Username)
	switch {
	case name == "":
		return fail(c, fiber.StatusBadRequest, "username is required")
	case strings.ContainsFunc(name, unicode.IsSpace):
		return fail(c, fiber.StatusBadRequest, "username must not contain spaces")
	case len(name) > 64:
		return fail(c, fiber.StatusBadRequest, "username must be at most 64 characters")
	case len([]rune(req.Password)) < minSetupPasswordLen:
		return fail(c, fiber.StatusBadRequest, "password must be at least 8 characters")
	}

	authSetupMu.Lock()
	defer authSetupMu.Unlock()
	if authConfigured() {
		return fail(c, fiber.StatusConflict, "an account already exists")
	}
	hash, err := HashPassword(req.Password)
	if errors.Is(err, bcrypt.ErrPasswordTooLong) {
		return fail(c, fiber.StatusBadRequest, "password must be at most 72 bytes")
	}
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to hash password")
	}
	secret, err := GenerateJWTSecret()
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to generate JWT secret")
	}
	if err := persistConfig(map[string]interface{}{
		"auth_username":      name,
		"auth_password_hash": hash,
		"auth_jwt_secret":    secret,
	}); err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to save config: "+err.Error())
	}
	tokens, err := issueTokens(name, secret)
	if err != nil {
		return fail(c, fiber.StatusInternalServerError, "failed to generate token")
	}
	return c.JSON(tokens)
}
