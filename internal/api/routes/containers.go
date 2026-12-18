package routes

import (
	"context"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"

	"github.com/nicholas-fedor/watchtower/internal/api/handlers/containers"
	"github.com/nicholas-fedor/watchtower/internal/api/handlers/containers/details"
)

func registerContainersRoute(api huma.API, auth fiber.Handler, opts Options) {
	if opts.Client == nil {
		return
	}

	handler := containers.New(opts.Logger, func(ctx context.Context) ([]containers.ContainerStatus, error) {
		return containers.ListContainerStatuses(ctx, opts.Client, opts.Filter)
	})
	huma.Register(api, secured(handler.Operation(), auth, handlerTimeout), handler.Handle)
}

func registerContainersDetailsRoute(api huma.API, auth fiber.Handler, opts Options) {
	if opts.Client == nil {
		return
	}

	detailsParams := BuildUpdateParams(opts)
	handler := details.New(opts.Logger, func(ctx context.Context, name, image string) ([]details.ContainerDetails, error) {
		return details.GetContainerDetails(ctx, opts.Client, opts.Filter, name, image, detailsParams)
	})
	huma.Register(api, secured(handler.Operation(), auth, handlerTimeout), handler.Handle)
}
