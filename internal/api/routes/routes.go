package routes

import (
	"context"
	"errors"
	"fmt"

	"github.com/gofiber/fiber/v3"
)

var (
	// errMissingClientForCheckAPI is returned when the check API is enabled
	// but no Docker client is configured.
	errMissingClientForCheckAPI = errors.New("check API is enabled but no Docker client is configured")

	// errMissingClientForContainersAPI is returned when the containers API
	// is enabled but no Docker client is configured.
	errMissingClientForContainersAPI = errors.New("containers API is enabled but no Docker client is configured")

	// errMissingClientForImagesAPI is returned when the images API is enabled
	// but no Docker client is configured.
	errMissingClientForImagesAPI = errors.New("images API is enabled but no Docker client is configured")
)

// ValidateAndRegister validates options and registers enabled routes.
//
// Parameters:
//   - ctx: Request context for long-lived handlers.
//   - app: Fiber application.
//   - auth: Middleware for protected /v1/* routes (Bearer/raw token/cookie).
//   - opts: API configuration options.
//
// Returns:
//   - error: Non-nil if validation fails.
func ValidateAndRegister(
	ctx context.Context,
	app *fiber.App,
	auth fiber.Handler,
	opts Options,
) error {
	if opts.EnableUpdateAPI {
		err := ValidateUpdateOptions(opts)
		if err != nil {
			return fmt.Errorf("update options validation failed: %w", err)
		}
	}

	if opts.EnableCheckAPI && opts.FilterByImage == nil {
		return ErrMissingFilterByImage
	}

	// Metrics and history read the in-memory metrics store.
	if (opts.EnableMetricsAPI || opts.EnableHistoryAPI) && opts.DefaultMetrics == nil {
		return ErrMissingDefaultMetrics
	}

	if opts.EnableCheckAPI && opts.Client == nil {
		return errMissingClientForCheckAPI
	}

	if opts.EnableContainersAPI && opts.Client == nil {
		return errMissingClientForContainersAPI
	}

	if opts.EnableImagesAPI && opts.Client == nil {
		return errMissingClientForImagesAPI
	}

	if opts.EnableEventsAPI && opts.EventBroadcaster == nil {
		return ErrMissingEventBroadcaster
	}

	registerRoutes(ctx, app, auth, opts)

	return nil
}

// registerRoutes mounts enabled HTTP API routes on the Fiber app.
//
// Parameters:
//   - ctx: Request context for long-lived handlers.
//   - app: Fiber application.
//   - auth: Middleware for protected /v1/* routes.
//   - opts: API configuration options.
func registerRoutes(
	ctx context.Context,
	app *fiber.App,
	auth fiber.Handler,
	opts Options,
) {
	api := newAPI(app)

	if opts.EnableHealthAPI {
		registerHealthRoute(app, api, opts)
	}

	if opts.EnableUpdateAPI {
		registerUpdateRoute(ctx, api, auth, opts)
	}

	if opts.EnableMetricsAPI {
		registerMetricsRoute(app, api, auth, opts)
	}

	if opts.EnableContainersAPI {
		registerContainersRoute(api, auth, opts)
		registerContainersDetailsRoute(api, auth, opts)
	}

	if opts.EnableCheckAPI {
		registerCheckRoute(api, auth, opts)
	}

	if opts.EnableHistoryAPI {
		registerHistoryRoute(api, auth, opts)
	}

	if opts.EnableImagesAPI {
		registerImagesRoute(api, auth, opts)
	}

	if opts.EnableConfigAPI {
		registerConfigRoute(api, auth, opts)
	}

	if opts.EnableEventsAPI {
		registerEventsRoute(app, api, opts)
	}

	// The document lists the operations registered above, so this comes last.
	if opts.EnableSwaggerAPI {
		registerSwaggerRoute(app, api)
	}
}
