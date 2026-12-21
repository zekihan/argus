package checks

import (
	"github.com/zekihan/argus/internal/checks/truenas"
	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/runner"
)

func init() {
	register("truenas", func(cfg config.Config, deps Deps) (runner.Check, error) {
		c := *cfg.Checks.TrueNAS
		api, err := truenas.NewAPI(c)
		if err != nil {
			return nil, err
		}
		return truenas.New(c, api, deps.Metrics != nil), nil
	})
}
