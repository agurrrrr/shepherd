package server

import (
	"errors"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/agurrrrr/shepherd/internal/clisetup"
	"github.com/agurrrrr/shepherd/internal/config"
)

// cliReadWait is how long one output request waits for new output.
const cliReadWait = 20 * time.Second

// refreshModelsAfterSetup reads the model list again after an install or login,
// because both can change which models the CLI offers.
func refreshModelsAfterSetup(provider string) {
	switch {
	case config.HasCLIModelList(provider):
		config.RefreshCLIModels(provider)
	case provider == "grok":
		config.RefreshGrokModels()
	}
}

func failCLISetup(c *fiber.Ctx, err error) error {
	status := fiber.StatusInternalServerError
	switch {
	case errors.Is(err, clisetup.ErrNotFound):
		status = fiber.StatusNotFound
	case errors.Is(err, clisetup.ErrBusy), errors.Is(err, clisetup.ErrEnded):
		status = fiber.StatusConflict
	case errors.Is(err, clisetup.ErrMethod), errors.Is(err, clisetup.ErrMissing):
		status = fiber.StatusBadRequest
	}
	return fail(c, status, err.Error())
}

// GET /api/config/cli/:provider/status
func (s *Server) handleCLIStatus(c *fiber.Ctx) error {
	provider := c.Params("provider")
	if !clisetup.Known(provider) {
		return fail(c, fiber.StatusBadRequest, "unknown provider: "+provider)
	}
	return success(c, clisetup.GetStatus(provider))
}

// POST /api/config/cli/:provider/install
func (s *Server) handleCLIInstall(c *fiber.Ctx) error {
	provider := c.Params("provider")
	if !clisetup.Known(provider) {
		return fail(c, fiber.StatusBadRequest, "unknown provider: "+provider)
	}
	info, err := clisetup.StartInstall(provider)
	if err != nil {
		return failCLISetup(c, err)
	}
	return success(c, info)
}

// POST /api/config/cli/:provider/login  {"method": "..."}
func (s *Server) handleCLILogin(c *fiber.Ctx) error {
	provider := c.Params("provider")
	if !clisetup.Known(provider) {
		return fail(c, fiber.StatusBadRequest, "unknown provider: "+provider)
	}
	var body struct {
		Method string `json:"method"`
	}
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}
	info, err := clisetup.StartLogin(provider, body.Method)
	if err != nil {
		return failCLISetup(c, err)
	}
	return success(c, info)
}

// GET /api/config/cli-sessions/:id?offset=N
// Long poll: answers when there is new output or the session ended. The output
// holds login links and codes, so it never goes through the shared SSE hub.
func (s *Server) handleCLISessionRead(c *fiber.Ctx) error {
	out, err := clisetup.Read(c.Params("id"), int64(c.QueryInt("offset", 0)), cliReadWait)
	if err != nil {
		return failCLISetup(c, err)
	}
	return success(c, map[string]interface{}{
		"data":      out.Data, // base64 in JSON
		"next":      out.Next,
		"reset":     out.Reset,
		"done":      out.Done,
		"exit_code": out.ExitCode,
		"stopped":   out.Stopped,
		"error":     out.Error,
	})
}

// POST /api/config/cli-sessions/:id/input  {"data": "..."}
func (s *Server) handleCLISessionInput(c *fiber.Ctx) error {
	var body struct {
		Data string `json:"data"`
	}
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}
	if err := clisetup.Input(c.Params("id"), []byte(body.Data)); err != nil {
		return failCLISetup(c, err)
	}
	return success(c, nil)
}

// POST /api/config/cli-sessions/:id/resize  {"cols": N, "rows": N}
func (s *Server) handleCLISessionResize(c *fiber.Ctx) error {
	var body struct {
		Cols uint16 `json:"cols"`
		Rows uint16 `json:"rows"`
	}
	if err := c.BodyParser(&body); err != nil {
		return fail(c, fiber.StatusBadRequest, "invalid request body")
	}
	if err := clisetup.Resize(c.Params("id"), body.Cols, body.Rows); err != nil {
		return failCLISetup(c, err)
	}
	return success(c, nil)
}

// DELETE /api/config/cli-sessions/:id
func (s *Server) handleCLISessionStop(c *fiber.Ctx) error {
	if err := clisetup.Stop(c.Params("id")); err != nil {
		return failCLISetup(c, err)
	}
	return success(c, nil)
}
