package routes

import (
	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"

	"github.com/nicholas-fedor/watchtower/internal/api/auth"
	"github.com/nicholas-fedor/watchtower/internal/api/handlers/events"
)

func registerEventsRoute(app *fiber.App, api huma.API, opts Options) {
	handler := events.NewHandler(opts.Logger, opts.EventBroadcaster, opts.CORSAllowedOrigins)

	app.Get(handler.Path, auth.NewEventsMiddleware(opts.Logger, opts.EventsToken), handler.Handle())

	describe(api, requireToken(handler.Operation(api.OpenAPI().Components.Schemas), eventsTokenScheme))
}
