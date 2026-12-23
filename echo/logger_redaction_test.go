package echo

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"

	"github.com/flanksource/commons/properties"
	"github.com/labstack/echo/v4"
	ginkgo "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = ginkgo.Describe("access log", func() {
	ginkgo.It("prints headers and bodies without the credentials they carry", func() {
		const fakeSecret = "FAKE-SECRET-0123456789-NOT-A-REAL-CREDENTIAL"
		for _, name := range []string{"access.log.request.header", "access.log.request.body", "access.log.response.body"} {
			properties.Set(name, "true")
			ginkgo.DeferCleanup(properties.Set, name, "")
		}

		reader, writer, err := os.Pipe()
		Expect(err).ToNot(HaveOccurred())
		output := make(chan string)
		go func() {
			data, _ := io.ReadAll(reader)
			output <- string(data)
		}()
		stdout, stderr := os.Stdout, os.Stderr
		os.Stdout, os.Stderr = writer, writer
		func() {
			defer func() {
				os.Stdout, os.Stderr = stdout, stderr
				_ = writer.Close()
			}()
			e := echo.New()
			e.Use(NewHttpPrettyLogger(DefaultContext))
			e.POST("/login", func(c echo.Context) error {
				return c.JSON(http.StatusOK, map[string]string{"access_token": fakeSecret, "status": "signed-in"})
			})
			req := httptest.NewRequest(http.MethodPost, "/login?token="+fakeSecret, strings.NewReader(`{"password":"`+fakeSecret+`"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Api-Key", fakeSecret)
			e.ServeHTTP(httptest.NewRecorder(), req)
		}()

		printed := <-output
		Expect(printed).To(And(ContainSubstring("/login"), ContainSubstring("X-Api-Key"), ContainSubstring("password"), ContainSubstring("signed-in")))
		Expect(printed).ToNot(ContainSubstring(fakeSecret))
	})
})
