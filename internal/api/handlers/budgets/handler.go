package budgets

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const Path = "/v1/budgets"

type Handler struct{ budgets *keybudget.Budgets }

func NewHandler(budgets *keybudget.Budgets) *Handler { return &Handler{budgets: budgets} }

func (h *Handler) Status(c *gin.Context) {
	c.JSON(http.StatusOK, h.budgets.Report(callerOf(c)))
}

func NeverCached(c *gin.Context) { c.Header("Cache-Control", "no-store") }

func callerOf(c *gin.Context) string {
	if settled := auth.BudgetKeyFromContext(c.Request.Context()); settled != "" {
		return settled
	}
	return keybudget.OtherKey
}

func Allowed(route string) bool {
	return route == Path || strings.HasPrefix(route, Path+"/")
}

const ControlKeyMessage = "this key may only call " + Path

func RefuseControlKey(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusForbidden, keybudget.ErrorAnswer{
		Version: keybudget.StatusVersion,
		Error:   keybudget.APIError{Code: keybudget.CodeControlKey, Message: ControlKeyMessage},
	})
}
