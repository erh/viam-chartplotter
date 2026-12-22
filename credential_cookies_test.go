package vc

import (
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/erh/vmodutils"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/utils"
	"go.viam.com/test"
)

// A chart-only server can be on the public internet, so it must not send the
// machine's API key. A boat's own page needs it to connect.
func TestCredentialCookies(t *testing.T) {
	t.Setenv(utils.MachineFQDNEnvVar, "boat.example")
	t.Setenv(utils.APIKeyIDEnvVar, "test-key-id")
	t.Setenv(utils.APIKeyEnvVar, "test-key")

	dist := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	get := func(chartOnly bool) (int, string) {
		mux, server, err := vmodutils.PrepInModuleServer(dist, logging.NewTestLogger(t), nil)
		test.That(t, err, test.ShouldBeNil)
		rec := httptest.NewRecorder()
		appHandler(server.Handler, mux, chartOnly).ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
		return rec.Code, strings.Join(rec.Header().Values("Set-Cookie"), "\n")
	}

	code, cookies := get(true)
	test.That(t, code, test.ShouldEqual, 200)
	test.That(t, cookies, test.ShouldBeEmpty)

	code, cookies = get(false)
	test.That(t, code, test.ShouldEqual, 200)
	test.That(t, cookies, test.ShouldContainSubstring, "api-key=test-key; Path=/")
}
