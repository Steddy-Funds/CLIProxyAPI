package executor

import "context"

type WebsocketTurns interface {
	Sent()
	AnsweredHere()
	Started(connection context.Context) (turn context.Context)
	Ended()
	Refused()
	SteerAccepted()
	SteerFailed(afterItWasAccepted bool)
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

func (nobodyFollowsTheTurns) Sent()            {}
func (nobodyFollowsTheTurns) AnsweredHere()    {}
func (nobodyFollowsTheTurns) Ended()           {}
func (nobodyFollowsTheTurns) Refused()         {}
func (nobodyFollowsTheTurns) SteerAccepted()   {}
func (nobodyFollowsTheTurns) SteerFailed(bool) {}

func (nobodyFollowsTheTurns) Started(connection context.Context) context.Context { return connection }
