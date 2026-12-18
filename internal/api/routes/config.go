package routes

import (
	"context"

	"github.com/danielgtaylor/huma/v2"
	"github.com/gofiber/fiber/v3"

	"github.com/nicholas-fedor/watchtower/internal/api/handlers/config"
)

func registerConfigRoute(api huma.API, auth fiber.Handler, opts Options) {
	handler := config.New(opts.Logger, func(_ context.Context) (config.ConfigData, error) {
		return config.ConfigData{
			MonitorOnly:       opts.BaseParams.MonitorOnly,
			Cleanup:           opts.BaseParams.Cleanup,
			NoPull:            opts.BaseParams.NoPull,
			NoRestart:         opts.BaseParams.NoRestart,
			RollingRestart:    opts.BaseParams.RollingRestart,
			IncludeStopped:    opts.IncludeStopped,
			IncludeRestarting: opts.IncludeRestarting,
			LifecycleHooks:    opts.BaseParams.LifecycleHooks,
			LabelEnable:       opts.LabelEnable,
			FilterDesc:        opts.FilterDesc,
			Scope:             opts.Scope,
			GitEnable:         opts.BaseParams.Git.Enable,
		}, nil
	})
	huma.Register(api, secured(handler.Operation(), auth, handlerTimeout), handler.Handle)
}
