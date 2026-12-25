package openai

import (
	"context"
	"net/http"

	"github.com/MoeForge/moego/ojson"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func (h *OpenAIResponsesAPIHandler) admitNextResponsesWebsocketTurn(ctx context.Context, turn *coreauth.BudgetTurn, principal string, upgrade *http.Request, payload []byte) (refusal []byte, err error) {
	if h.SettleBudgetKey != nil && upgrade != nil {
		if ctx, err = h.SettleBudgetKey(ctx, principal, upgrade.Header, payload); err != nil {
			return nil, err
		}
	}
	if ojson.GetBytes(payload, "type").String() == "response.steer" {
		coreauth.ThisTurnSteers(ctx)
	}
	err = h.AuthManager.AdmitNextTurn(ctx, turn)
	if frame, refused := coreauth.GatewayRefusalFrame(err); refused {
		return frame, nil
	}
	return nil, err
}
