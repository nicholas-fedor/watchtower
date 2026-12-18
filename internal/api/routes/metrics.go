package routes

import (
	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"

	"github.com/nicholas-fedor/watchtower/internal/api/handlers/metrics"
)

func registerMetricsRoute(app *fiber.App, api huma.API, auth fiber.Handler, opts Options) {
	if opts.DefaultMetrics == nil {
		return
	}

	handler := metrics.New(opts.Logger)
	app.Get(handler.Path, auth, handler.Handle)

	describe(api, requireToken(handler.Operation(), apiTokenScheme))

	statusHandler := metrics.NewStatusHandler(opts.Logger, opts.DefaultMetrics().GetLastScan)
	huma.Register(api, secured(statusHandler.Operation(), auth, handlerTimeout), statusHandler.Handle)
}
