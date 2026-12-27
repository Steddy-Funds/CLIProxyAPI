package auth

import (
	"context"
	"errors"
	"time"

	log "github.com/sirupsen/logrus"
)

type cooldownWaitKey struct{}

type cooldownWait struct {
	step    modelRouteStep
	elapsed time.Duration
}

type cooldownWaits struct {
	requested       modelRouteStep
	waits           []cooldownWait
	bootstrapFailed bool
}

func withCooldownWaits(ctx context.Context, model string, providers []string) (context.Context, *cooldownWaits) {
	if ctx == nil {
		ctx = context.Background()
	}
	waits := &cooldownWaits{requested: modelRouteStep{model: model}}
	if len(providers) == 1 {
		waits.requested.provider = providers[0]
	}
	return context.WithValue(ctx, cooldownWaitKey{}, waits), waits
}

func recordCooldownWait(ctx context.Context, step modelRouteStep, start time.Time) {
	waits, _ := ctx.Value(cooldownWaitKey{}).(*cooldownWaits)
	if waits == nil {
		return
	}
	if step.model == "" {
		step = waits.requested
		if route := activeModelRoute(ctx); route != nil {
			step = route.step
		}
	}
	waits.waits = append(waits.waits, cooldownWait{step: step, elapsed: time.Since(start)})
}

func (w *cooldownWaits) log(ctx context.Context, err error) {
	if len(w.waits) == 0 {
		return
	}
	outcome := "served"
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		outcome = "canceled"
	case err != nil || w.bootstrapFailed:
		outcome = "refused"
	}
	for i, wait := range w.waits {
		logEntryWithRequestID(ctx).WithFields(log.Fields{
			"requested_model": w.requested.model, "waited_model": wait.step.model, "provider": wait.step.provider,
			"wait_ms": wait.elapsed.Milliseconds(), "wait_round": i + 1, "outcome": outcome,
		}).Info("model cooldown wait")
	}
}
