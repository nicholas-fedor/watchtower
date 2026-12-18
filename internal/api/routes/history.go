package routes

import (
	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"

	"github.com/nicholas-fedor/watchtower/internal/api/handlers/history"
)

func registerHistoryRoute(api huma.API, auth fiber.Handler, opts Options) {
	if opts.DefaultMetrics == nil {
		return
	}

	handler := history.New(opts.Logger, opts.DefaultMetrics().GetHistory)
	huma.Register(api, secured(handler.Operation(), auth, handlerTimeout), handler.Handle)
}
