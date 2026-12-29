package application

import (
	"fmt"
	"testing"

	icrbac "github.com/flanksource/incident-commander/rbac"

	ginkgo "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/format"
	"github.com/samber/oops"

	"github.com/flanksource/clicky/formatters/pdf"
	"github.com/flanksource/duty/context"
	"github.com/flanksource/duty/tests/fixtures/dummy"
	"github.com/flanksource/duty/tests/setup"

	// register event handlers
	_ "github.com/flanksource/incident-commander/notification"
)

func TestApplication(t *testing.T) {
	RegisterFailHandler(ginkgo.Fail)
	ginkgo.RunSpecs(t, "Application")
}

var DefaultContext context.Context

var _ = ginkgo.BeforeSuite(func() {
	format.RegisterCustomFormatter(func(value any) (string, bool) {
		switch v := value.(type) {
		case error:
			if err, ok := oops.AsOops(v); ok {
				return fmt.Sprintf("%+v", err), true
			}
		}

		return "", false
	})

	pdf.Use()
	DefaultContext = setup.BeforeSuiteFn()
	DefaultContext.Logger.SetLogLevel(DefaultContext.Properties().String("log.level", "info"))
	DefaultContext.Infof("%s", DefaultContext.String())

	Expect(icrbac.Init(DefaultContext)).To(Succeed())
	DefaultContext = DefaultContext.WithUser(&dummy.JohnDoe)
})

var _ = ginkgo.AfterSuite(func() {
	setup.AfterSuiteFn()
})
