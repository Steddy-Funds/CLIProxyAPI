package auth

import (
	"context"
	"errors"
	"strings"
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
	waits := &cooldownWaits{requested: modelRouteStep{model: model, provider: strings.Join(providers, ",")}}
	return context.WithValue(ctx, cooldownWaitKey{}, waits), waits
}

func waitForLoggedCooldown(ctx context.Context, step modelRouteStep, wait, maxWait time.Duration) error {
	if wait <= 0 {
		return nil
	}
	defer recordCooldownWait(ctx, step, time.Now())
	return waitForCooldown(ctx, wait, maxWait)
}

func recordCooldownWait(ctx context.Context, step modelRouteStep, start time.Time) {
	if ctx == nil {
		return
	}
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
