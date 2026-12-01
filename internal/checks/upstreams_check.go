package checks

import (
	"github.com/zekihan/argus/internal/checks/upstreams"
	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/runner"
)

func init() {
	register("upstreams", func(cfg config.Config, _ Deps) (runner.Check, error) {
		return upstreams.New(
			*cfg.Checks.Upstreams,
			seconds(cfg.Checks.Upstreams.RequestTimeoutSeconds),
		), nil
	})
}
