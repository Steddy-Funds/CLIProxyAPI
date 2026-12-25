package api

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/middleware"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestAPanicAfterAChildsRefusalIsLoggedInTheServersOrder(t *testing.T) {
	for _, encoding := range []string{"", "gzip", "zstd"} {
		for _, panics := range []bool{false, true} {
			logs, status, want := t.TempDir(), http.StatusUnauthorized, 0
			if panics {
				want = 1
			}
			if panics && encoding != "" {
				status = http.StatusInternalServerError
			}
			engine := gin.New()
			engine.Use(middleware.RequestLoggingMiddleware(logging.NewFileRequestLogger(false, logs, "", 10)), logging.GinLogrusRecovery(), responseCompressionMiddleware(&config.Config{}))
			engine.POST("/v1/messages", func(c *gin.Context) {
				coreauth.WriteGatewayRefusal(c.Writer, c.Request, coreauth.NewChildKeyUnknown())
				if panics {
					panic("broken")
				}
			})
			request, recorder := httptest.NewRequest(http.MethodPost, "/v1/messages", nil), httptest.NewRecorder()
			request.Header.Set("Accept-Encoding", encoding)
			engine.ServeHTTP(recorder, request)
			written, err := filepath.Glob(filepath.Join(logs, "error-*.log"))
			if err != nil || len(written) != want || recorder.Code != status {
				t.Errorf("encoding %q, panics %t: status %d and %d error logs, want %d and %d: %v", encoding, panics, recorder.Code, len(written), status, want, err)
			}
		}
	}
}
