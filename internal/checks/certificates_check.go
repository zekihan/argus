package checks

import (
	"github.com/zekihan/argus/internal/checks/certificates"
	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/runner"
)

func init() {
	register("certificates", func(cfg config.Config, deps Deps) (runner.Check, error) {
		var keys certificates.KeyRecorder
		if deps.Store != nil && !deps.ReadOnly {
			keys = deps.Store
		}
		return certificates.NewRenewals(
			*cfg.Checks.Certificates,
			certificates.API{Client: deps.API},
			keys,
		), nil
	})
	register("pki", func(cfg config.Config, deps Deps) (runner.Check, error) {
		c := *cfg.Checks.PKI
		return certificates.NewPKI(
			c,
			certificates.PKIAPI{
				Client:        deps.API,
				RootNamespace: c.RootNamespace,
				Bundles:       len(c.ExpectedBundles) > 0,
			},
		), nil
	})
}
