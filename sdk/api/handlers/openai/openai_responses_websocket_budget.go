package openai

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func (h *OpenAIResponsesAPIHandler) admitNextResponsesWebsocketTurn(ctx context.Context, turn *coreauth.BudgetTurn, principal string, upgrade *http.Request, payload []byte) (refusal *interfaces.ErrorMessage, err error) {
	if h.SettleBudgetKey != nil && upgrade != nil {
		if ctx, err = h.SettleBudgetKey(ctx, principal, upgrade.Header, payload); err != nil {
			return nil, err
		}
	}
	admit := h.AuthManager.AdmitNextTurn
	if ojson.GetBytes(payload, "type").String() == "response.steer" {
		admit = h.AuthManager.AdmitSteer
	}
	err = admit(ctx, turn)
	if _, refused := coreauth.GatewayRefusalFrame(err); refused {
		return &interfaces.ErrorMessage{Error: err}, nil
	}
	return nil, err
}

type refusedChildTurn struct {
	frame  []byte
	denied *coreauth.ChildKeyDenied
}

type refusedChildTurns struct {
	mu      sync.Mutex
	unheard []refusedChildTurn
}

func (r *refusedChildTurns) add(frame []byte, err error) {
	denied, ofAChildKey := errors.AsType[*coreauth.ChildKeyDenied](err)
	if !ofAChildKey {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unheard = append(r.unheard, refusedChildTurn{bytes.Clone(frame), denied})
}

func (r *refusedChildTurns) errorToLog(frame []byte, asSent *interfaces.ErrorMessage) *interfaces.ErrorMessage {
	if r == nil {
		return asSent
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	i := slices.IndexFunc(r.unheard, func(turn refusedChildTurn) bool { return bytes.Equal(turn.frame, frame) })
	if i < 0 {
		return asSent
	}
	denied := r.unheard[i].denied
	r.unheard = slices.Delete(r.unheard, 0, i+1)
	return &interfaces.ErrorMessage{StatusCode: denied.StatusCode(), Error: denied}
}
