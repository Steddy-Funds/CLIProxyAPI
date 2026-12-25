package budgets

import (
	"bytes"
	"errors"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/regexp"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

var childID = regexp.MustCompile(`^[0-9A-Za-z_-]{1,128}$`)

type childKeyRequest struct {
	KeySHA256 string          `json:"key_sha256"`
	Label     string          `json:"label"`
	CapUSD    json.RawMessage `json:"cap_usd"`
	ExpiresAt string          `json:"expires_at"`
	Ended     *bool           `json:"ended"`
}

func (h *Handler) Routes(authenticated gin.IRoutes) {
	authenticated.GET("/budgets", h.Status)
	authenticated.GET("/budgets/keys", neverCached, RefuseChildKeys, h.ChildKeys)
	authenticated.PUT("/budgets/keys/:id", neverCached, RefuseChildKeys, h.PutChildKey)
}

func RefuseChildKeys(c *gin.Context) {
	if childOf(c) != "" {
		auth.WriteGatewayRefusal(c.Writer, c.Request, auth.NewChildKeyNotAllowed())
		c.Abort()
	}
}

func childOf(c *gin.Context) string {
	metadata, _ := c.Get("accessMetadata")
	named, _ := metadata.(map[string]string)
	return named[keybudget.ChildKeyMetadata]
}

func (h *Handler) PutChildKey(c *gin.Context) {
	child, keySHA256, wrong := readChildKey(c)
	if wrong != "" {
		fail(c, &keybudget.APIError{Code: keybudget.CodeBadRequest, Message: wrong})
		return
	}
	answer, refusal := h.budgets.PutChildKey(c.Request.Context(), c.GetString("userApiKey"), child, keySHA256)
	if refusal != nil {
		fail(c, refusal)
		return
	}
	c.JSON(http.StatusOK, answer)
}

func (h *Handler) ChildKeys(c *gin.Context) {
	answer, refusal := h.budgets.ChildKeys(c.Request.Context(), c.GetString("userApiKey"), c.Query("after"))
	if refusal != nil {
		fail(c, refusal)
		return
	}
	c.JSON(http.StatusOK, answer)
}

func readChildKey(c *gin.Context) (child keybudget.Child, keySHA256 [32]byte, wrong string) {
	child.ID = c.Param("id")
	if !childID.MatchString(child.ID) || keybudget.HoldsAChildKey(child.ID) {
		return child, keySHA256, "The id must be 1 to 128 letters, digits, - or _, and not the key."
	}
	var request childKeyRequest
	if wrong = readOneObject(c, "one child key", &request); wrong != "" {
		return child, keySHA256, wrong
	}
	keySHA256, isHash := keybudget.ParseKeySHA256(request.KeySHA256)
	if !isHash {
		return child, keySHA256, "key_sha256 must be the SHA-256 of the key, in 64 hex digits."
	}
	if request.CapUSD == nil || json.Unmarshal(request.CapUSD, &child.CapUSD) != nil ||
		child.CapUSD != nil && (*child.CapUSD < 0 || math.IsInf(*child.CapUSD, 0)) {
		return child, keySHA256, "cap_usd must be null or a number that isn't below 0."
	}
	expires, errTime := time.Parse(time.RFC3339, request.ExpiresAt)
	if child.ExpiresAt = expires.UTC(); errTime != nil || child.ExpiresAt.Year() < 1 || child.ExpiresAt.Year() > 9999 {
		return child, keySHA256, "expires_at must be a time as in RFC 3339."
	}
	if request.Ended == nil {
		return child, keySHA256, "ended must be true or false."
	}
	child.Label, child.Ended = request.Label, *request.Ended
	return child, keySHA256, ""
}

func readOneObject(c *gin.Context, what string, into any) (wrong string) {
	body, errBody := io.ReadAll(io.LimitReader(c.Request.Body, maxChangeBytes+1))
	if errBody != nil {
		return "The body could not be read."
	}
	if len(body) > maxChangeBytes {
		return "The body is too large."
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(into) != nil {
		return "The body must be a JSON object with the fields of " + what + " and no others."
	}
	if _, errMore := decoder.Token(); !errors.Is(errMore, io.EOF) {
		return "The body must be one JSON object."
	}
	return ""
}
