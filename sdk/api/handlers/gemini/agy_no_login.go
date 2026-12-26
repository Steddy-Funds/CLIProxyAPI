package gemini

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type usedUpUntilItOpens struct {
	text string
	wait time.Duration
}

func (e *usedUpUntilItOpens) Error() string { return e.text }

func (e *usedUpUntilItOpens) SafeResponseHeaders() http.Header {
	return http.Header{"Retry-After": {strconv.FormatInt(int64(e.wait/time.Second), 10)}}
}

func (h *GeminiAPIHandler) WriteErrorResponse(c *gin.Context, msg *interfaces.ErrorMessage) {
	h.BaseAPIHandler.WriteErrorResponse(c, whatAgyStopsOn(c.Request, msg))
}

func whatAgyStopsOn(request *http.Request, msg *interfaces.ErrorMessage) *interfaces.ErrorMessage {
	if msg == nil || msg.StatusCode != http.StatusServiceUnavailable || !isAgyGatewayClient(request.UserAgent()) {
		return msg
	}
	if off, everyLoginIsOff := errors.AsType[*coreauth.LoginsOff](msg.Error); everyLoginIsOff {
		told := *msg
		told.StatusCode, told.Error = http.StatusBadRequest, off.ToldAs(http.StatusBadRequest)
		return &told
	}
	noLogin, ok := errors.AsType[*coreauth.NoLogin](msg.Error)
	if !ok {
		return msg
	}
	if noLogin.NeedsNewSignIn() {
		told := *msg
		told.StatusCode = http.StatusBadRequest
		return &told
	}
	if wait, known := noLogin.OpensIn(); known {
		return &interfaces.ErrorMessage{
			StatusCode: http.StatusTooManyRequests,
			Error:      &usedUpUntilItOpens{msg.Error.Error(), wait},
		}
	}
	return msg
}
