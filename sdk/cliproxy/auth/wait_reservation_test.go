package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type reservationBudget struct {
	managerBudget
	held, resumes, releases atomic.Int64
}

func (b *reservationBudget) Admit(string, string, []string, time.Time) (View, *BudgetDenied) {
	b.admitted.Add(1)
	b.held.Add(1)
	return NewReservedView(nil, func() {
		b.held.Add(-1)
		b.releases.Add(1)
	}, func() {
		b.held.Add(1)
		b.resumes.Add(1)
	}), nil
}

func (b *reservationBudget) check(t *testing.T, held, resumes, releases int64) {
	t.Helper()
	if b.admitted.Load() != 1 || b.held.Load() != held || b.resumes.Load() != resumes || b.releases.Load() != releases {
		t.Fatalf("admitted, held, resumed, released = %d, %d, %d, %d, want 1, %d, %d, %d",
			b.admitted.Load(), b.held.Load(), b.resumes.Load(), b.releases.Load(), held, resumes, releases)
	}
}

func pausedForReservationTest(duration time.Duration) map[string]*ModelState {
	opens := time.Now().Add(duration)
	return map[string]*ModelState{codexModel: {
		Unavailable: true, Status: StatusError, NextRetryAfter: opens,
		Quota:     QuotaState{Exceeded: true, NextRecoverAt: opens},
		LastError: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate limited"},
	}}
}

func TestReservationRestsUntilTheLoginOpens(t *testing.T) {
	for _, path := range []string{"execute", "stream", "websocket", "cancel", "direct", "direct-stream"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := codexModel
				if path == "direct" || path == "direct-stream" {
					route = "another-model"
				}
				r := newModelRouteTest(t, route)
				r.manager.SetRetryConfig(1, 30*time.Second, 0)
				r.add(&Auth{ID: "paused", Provider: "codex", Status: StatusActive, ModelStates: pausedForReservationTest(10 * time.Second)}, codexModel)
				budget := &reservationBudget{}
				r.manager.SetKeyBudget(budget)
				ctx, cancel := context.WithCancel(WithSingleBudgetAdmission(t.Context()))
				defer cancel()
				var turn *BudgetTurn
				if path == "websocket" {
					ctx, turn = WithBudgetTurn(ctx)
				}
				r.before = func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) {
					if budget.held.Load() != 1 {
						t.Error("the retry ran without its reservation")
					}
					if turn != nil {
						turn.turns.Sent()
						turn.turns.Started(ctx)
					}
				}
				done := make(chan error, 1)
				go func() {
					req := cliproxyexecutor.Request{Model: codexModel}
					if path == "execute" || path == "direct" {
						_, err := r.manager.Execute(ctx, []string{"codex"}, req, cliproxyexecutor.Options{})
						done <- err
						return
					}
					result, err := r.manager.ExecuteStream(ctx, []string{"codex"}, req, cliproxyexecutor.Options{Stream: true})
					if result != nil {
						for chunk := range result.Chunks {
							if chunk.Err != nil {
								err = chunk.Err
							}
						}
					}
					done <- err
				}()
				synctest.Wait()
				budget.check(t, 0, 0, 1)
				view := budgetViewFromContext(ctx)
				if view == nil || turn != nil && turn.turns.reservationOfTheTurnThatFails().lease != view.lease {
					t.Fatal("the turn lost the admitted view")
				}
				if path == "cancel" {
					cancel()
					if err := <-done; !errors.Is(err, context.Canceled) {
						t.Fatalf("canceled call returned %v", err)
					}
					budget.check(t, 0, 0, 1)
					r.wantCalls()
					return
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if turn != nil {
					turn.turns.Ended()
					turn.End()
				}
				synctest.Wait()
				r.wantCalls("paused@" + codexModel)
				budget.check(t, 0, 1, 2)
			})
		})
	}
}

func TestReservationRestsOnEveryContinuityPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newModelRouteTest(t, "another-model")
		r.add(&Auth{ID: "polling", Provider: "codex", Status: StatusActive, ModelStates: pausedForReservationTest(time.Hour)}, codexModel)
		budget := &reservationBudget{}
		r.manager.SetKeyBudget(budget)
		var polls int
		r.manager.SetPluginScheduler(&testContinuityScheduler{hasContinuity: true, continuityFunc: func(context.Context, pluginapi.SchedulerContinuityRequest) (pluginapi.SchedulerContinuityResponse, bool, error) {
			polls++
			if budget.held.Load() != 1 {
				t.Error("scheduler evaluated without a reservation")
			}
			return pluginapi.SchedulerContinuityResponse{Decision: pluginapi.SchedulerContinuityWait, PollIntervalMs: 100, WaitBudgetMs: 200}, true, nil
		}})
		done := make(chan error, 1)
		go func() {
			_, err := r.manager.Execute(t.Context(), []string{"codex"}, cliproxyexecutor.Request{Model: codexModel}, cliproxyexecutor.Options{})
			done <- err
		}()
		synctest.Wait()
		budget.check(t, 0, 0, 1)
		if err := <-done; err == nil || polls != 2 {
			t.Fatalf("got %d polls, err %v", polls, err)
		}
		budget.check(t, 0, 2, 3)
	})
}

func TestReservationCancellationAndReleaseAtWake(t *testing.T) {
	for i := range 200 {
		b := &reservationBudget{}
		view, _ := b.Admit("", "", nil, time.Now())
		ctx, cancel := context.WithCancel(context.WithValue(t.Context(), budgetViewContextKey{}, &view))
		if err := waitForCooldown(ctx, 0, time.Minute); err != nil {
			t.Fatal(err)
		}
		b.check(t, 1, 0, 0)
		if !view.lease.rest() {
			t.Fatal("failed to rest an active lease")
		}
		switch i {
		case 0:
			cancel()
		case 1:
			b.Release(view)
		}
		var group sync.WaitGroup
		start := make(chan struct{})
		for _, action := range []func(){cancel, view.End, func() { b.Release(view) }, func() { _ = view.lease.wake(ctx) }} {
			group.Go(func() {
				<-start
				action()
			})
		}
		close(start)
		group.Wait()
		cancel()
		if resumes := b.resumes.Load(); i < 2 && resumes != 0 || resumes > 1 {
			t.Fatalf("round %d resumed %d times", i, resumes)
		}
		b.check(t, 0, b.resumes.Load(), 1+b.resumes.Load())
	}
}
