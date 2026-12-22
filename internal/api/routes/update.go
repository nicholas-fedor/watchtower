package routes

import (
	"context"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"

	"github.com/nicholas-fedor/watchtower/internal/api/handlers/update"
	"github.com/nicholas-fedor/watchtower/internal/container"
	"github.com/nicholas-fedor/watchtower/internal/container/filters"
	mt "github.com/nicholas-fedor/watchtower/internal/observability/metrics"
)

func registerUpdateRoute(ctx context.Context, api huma.API, auth fiber.Handler, opts Options) {
	updateTimeout := opts.UpdateTimeout
	if updateTimeout <= 0 {
		updateTimeout = DefaultUpdateTimeout
	}

	handler := update.New(opts.Logger, func(updateCtx context.Context, images, containers []string) *mt.Metric {
		params := BuildUpdateParams(opts)

		// The filter still selects every monitored container, which lets the
		// ones that depend on a requested container restart with it.
		if len(images) > 0 || len(containers) > 0 {
			imageFilter := opts.FilterByImage(images, filters.NoFilter)
			containerFilter := update.ContainerFilter(containers)
			params.Target = func(c *container.Container) bool {
				return imageFilter(c) && containerFilter(c.Name(), true)
			}
		}

		metric := opts.RunUpdatesWithNotifications(updateCtx, params.Filter, params)
		opts.DefaultMetrics().RegisterScan(metric)

		return metric
	}, opts.UpdateLock, updateTimeout, ctx)

	op := handler.Operation(api.OpenAPI().Components.Schemas)
	huma.Register(api, secured(op, auth, updateTimeout), handler.Handle)
}
