package routes

import (
	"context"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"

	"github.com/nicholas-fedor/watchtower/internal/api/handlers/check"
	"github.com/nicholas-fedor/watchtower/internal/api/handlers/update"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
)

func registerCheckRoute(api huma.API, auth fiber.Handler, opts Options) {
	if opts.Client == nil {
		return
	}

	checkTimeout := opts.CheckTimeout
	if checkTimeout <= 0 {
		checkTimeout = DefaultCheckTimeout
	}

	params := BuildUpdateParams(opts)

	handler := check.New(opts.Logger,
		func(ctx context.Context, images, names []string) ([]check.ContainerCheck, error) {
			imageFilter := opts.FilterByImage(images, opts.Filter)
			containerFilter := update.ContainerFilter(names)
			combinedFilter := func(c filters.FilterableContainer) bool {
				return imageFilter(c) && containerFilter(c.Name(), true)
			}

			return check.CheckForUpdates(
				opts.Logger,
				ctx,
				opts.Client,
				combinedFilter,
				params,
				opts.RateLimiter,
				opts.GitClient,
			)
		},
		checkTimeout,
		opts.Notifier,
		opts.EventBroadcaster,
		params.ScanStartedData(),
	)

	huma.Register(api, secured(handler.Operation(), auth, checkTimeout), handler.Handle)
}
