package routes

import (
	"encoding/json"
	"fmt"
	"sync"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"

	swaggo "github.com/gofiber/contrib/v3/swaggo"
)

// specFile is the file under /swagger/ that Swagger UI loads the OpenAPI
// document from.
const specFile = "doc.json"

// registerSwaggerRoute mounts Swagger UI under /swagger/* without API auth,
// with the API's OpenAPI document as /swagger/doc.json.
//
// Interactive Try it out against protected /v1/* routes still requires the
// API token via Swagger UI Authorize.
//
// Parameters:
//   - app: Fiber application.
//   - api: The API whose OpenAPI document the page shows. Every operation must
//     be registered before the first request.
func registerSwaggerRoute(app *fiber.App, api huma.API) {
	swaggerUI := swaggo.New(swaggo.Config{
		Title:                "Watchtower HTTP API",
		PersistAuthorization: true,
		ValidatorUrl:         "none",
		TryItOutEnabled:      true,
	})

	app.Get("/swagger/*", specMiddleware(api), swaggerUI)
}

// specMiddleware answers the request for the OpenAPI document and passes
// every other request on.
//
// The document has no servers entry, so Swagger UI sends Try it out requests
// to the host it was loaded from.
//
// Parameters:
//   - api: The API whose OpenAPI document is served.
//
// Returns:
//   - fiber.Handler: The middleware for the /swagger/* route.
func specMiddleware(api huma.API) fiber.Handler {
	encode := sync.OnceValues(func() ([]byte, error) {
		return json.Marshal(api.OpenAPI())
	})

	return func(c fiber.Ctx) error {
		// Params("*") is the wildcard segment for /swagger/* routes.
		if c.Params("*") != specFile {
			return c.Next()
		}

		spec, err := encode()
		if err != nil {
			return fmt.Errorf("encode OpenAPI document: %w", err)
		}

		c.Set(fiber.HeaderContentType, "application/openapi+json")

		return c.Send(spec)
	}
}
