package routes

import (
	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"

	"github.com/nicholas-fedor/watchtower/internal/api/handlers/health"
)

func registerHealthRoute(app *fiber.App, api huma.API, opts Options) {
	liveness := health.NewLivenessHandler()
	readiness := health.NewReadinessHandler(opts.Client)
	startup := health.NewStartupHandler()

	app.Get(liveness.Path, liveness.Handle)
	app.Get(readiness.Path, readiness.Handle)
	app.Get(startup.Path, startup.Handle)

	describe(api, liveness.Operation(), readiness.Operation(), startup.Operation())
}
