package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type innerWriter struct{ gin.ResponseWriter }

func (w innerWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestOnlyTheRefusalOfAChildKeyWritesNoErrorLog(t *testing.T) {
	refusal := auth.NewChildKeyUnknown()
	refused := &interfaces.ErrorMessage{StatusCode: http.StatusUnauthorized, Error: refusal}
	broken := &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: errors.New("the provider broke")}
	cancelled := &interfaces.ErrorMessage{StatusCode: 499, Error: context.Canceled}
	refuse := func(err error) func(*gin.Context) {
		return func(c *gin.Context) { auth.WriteGatewayRefusal(innerWriter{c.Writer}, c.Request, err) }
	}
	answer := func(status int) func(*gin.Context) { return func(c *gin.Context) { c.Status(status) } }
	for _, test := range []struct {
		name   string
		answer func(*gin.Context)
		noted  []*interfaces.ErrorMessage
		logs   int
	}{
		{"a refusal", refuse(refusal), nil, 0},
		{"a wrapped refusal", refuse(errors.Join(errors.New("no access"), refusal)), nil, 0},
		{"a refusal the handler noted too", refuse(refusal), []*interfaces.ErrorMessage{refused}, 0},
		{"a refused turn of a socket that was served", answer(http.StatusOK), []*interfaces.ErrorMessage{refused}, 0},
		{"a refused turn and a cancelled one", answer(http.StatusOK), []*interfaces.ErrorMessage{refused, cancelled}, 0},
		{"a refusal after a real error", refuse(refusal), []*interfaces.ErrorMessage{broken, refused}, 1},
		{"a socket with a refused turn and a broken one", answer(http.StatusOK), []*interfaces.ErrorMessage{broken, refused}, 1},
		{"another error answered after a refusal was noted", answer(http.StatusBadGateway), []*interfaces.ErrorMessage{refused}, 1},
		{"the refusal of a budget", refuse(&auth.BudgetDenied{Key: "agent"}), nil, 1},
		{"a panic after a refusal", func(c *gin.Context) { refuse(refusal)(c); panic("broken") }, nil, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			logger := &recordingRequestLogger{}
			engine := gin.New()
			engine.Use(gin.CustomRecoveryWithWriter(nil, func(*gin.Context, any) {}), RequestLoggingMiddleware(logger))
			engine.POST("/v1/messages", func(c *gin.Context) {
				if test.noted != nil {
					c.Set("API_RESPONSE_ERROR", test.noted)
				}
				test.answer(c)
			})
			engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
			if len(logger.loggedCalls) != test.logs {
				t.Errorf("%d error logs, want %d", len(logger.loggedCalls), test.logs)
			}
		})
	}
}
