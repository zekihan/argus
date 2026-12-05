package checks

import (
	"errors"

	"github.com/zekihan/argus/internal/checks/ct"
	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/runner"
)

func init() {
	register("ct", func(cfg config.Config, deps Deps) (runner.Check, error) {
		// The feed cursor and the recorded cert-manager keys live in the store.
		if deps.Store == nil || deps.ReadOnly {
			return nil, errors.New("ct needs the store and does not run under argus once")
		}
		c := *cfg.Checks.CT
		return ct.New(c, deps.Store, seconds(c.RequestTimeoutSeconds)), nil
	})
}
