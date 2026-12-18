package routes

import (
	"context"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"

	"github.com/nicholas-fedor/watchtower/internal/api/handlers/images"
)

func registerImagesRoute(api huma.API, auth fiber.Handler, opts Options) {
	if opts.Client == nil {
		return
	}

	handler := images.New(opts.Logger, func(ctx context.Context) ([]images.ImageStatus, error) {
		return images.ListImageStatuses(ctx, opts.Client, opts.Filter)
	})
	huma.Register(api, secured(handler.Operation(), auth, handlerTimeout), handler.Handle)
}
