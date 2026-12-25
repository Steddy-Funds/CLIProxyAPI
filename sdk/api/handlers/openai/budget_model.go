package openai

import (
	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func nameBudgetModel(c *gin.Context, askedByTheClient string) {
	c.Request = c.Request.WithContext(coreauth.WithBudgetModel(c.Request.Context(), askedByTheClient))
}
