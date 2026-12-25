package executor

import "context"

type WebsocketTurns interface {
	Started()
	Ended()
	Refused()
	SteerFailed()
	AnsweredHere()
}

type websocketTurnsKey struct{}

func WithWebsocketTurns(ctx context.Context, turns WebsocketTurns) context.Context {
	return context.WithValue(ctx, websocketTurnsKey{}, turns)
}

func WebsocketTurnsFrom(ctx context.Context) WebsocketTurns {
	if turns, ok := ctx.Value(websocketTurnsKey{}).(WebsocketTurns); ok {
		return turns
	}
	return nobodyFollowsTheTurns{}
}

type nobodyFollowsTheTurns struct{}

func (nobodyFollowsTheTurns) Started()      {}
func (nobodyFollowsTheTurns) Ended()        {}
func (nobodyFollowsTheTurns) Refused()      {}
func (nobodyFollowsTheTurns) SteerFailed()  {}
func (nobodyFollowsTheTurns) AnsweredHere() {}
