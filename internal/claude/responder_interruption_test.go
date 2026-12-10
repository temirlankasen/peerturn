package claude

import (
	"context"
	"errors"
	"testing"
	"time"
)

// expiringContext ends its deadline when the test closes done, so a case picks
// the exact interrupted step instead of racing a clock against process startup.
type expiringContext struct {
	context.Context
	done chan struct{}
}

func (c expiringContext) Done() <-chan struct{} { return c.done }

func (c expiringContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

var responderEndings = map[string]struct {
	want  ResponderFailure
	start func(*testing.T) (context.Context, func())
}{
	"deadline": {ResponderTimeout, func(*testing.T) (context.Context, func()) {
		ctx := expiringContext{Context: context.Background(), done: make(chan struct{})}
		return ctx, func() { close(ctx.done) }
	}},
	"cancellation": {ResponderCancelled, func(t *testing.T) (context.Context, func()) {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		return ctx, cancel
	}},
}

// The owner reads the failure code to learn why no answer arrived. A step that
// fails because the run ended must name the deadline or the cancellation.
func TestResponderInterruptedStepKeepsItsReason(t *testing.T) {
	steps := map[string]func(*Responder, func(context.Context)){
		"authority check": func(r *Responder, end func(context.Context)) {
			r.options.AuthorityCheck = func(ctx context.Context) error {
				end(ctx)
				return errors.Join(errors.New("key read failed"), ctx.Err())
			}
		},
		"preflight": func(r *Responder, end func(context.Context)) {
			r.preflight = func(ctx context.Context, _ ResponderOptions) error {
				end(ctx)
				return &ResponderError{Code: ResponderUnavailable}
			}
		},
		"fork record": func(r *Responder, end func(context.Context)) {
			r.options.PrepareFork = func(ctx context.Context, _ string) error { end(ctx); return ctx.Err() }
		},
		"process start": func(r *Responder, end func(context.Context)) {
			r.options.PrepareFork = func(ctx context.Context, _ string) error { end(ctx); return nil }
		},
		"stage observation": func(r *Responder, end func(context.Context)) {
			r.options.Observer = func(ctx context.Context, _ ResponderStage, _ string) error { end(ctx); return ctx.Err() }
		},
		"peer admission": func(r *Responder, end func(context.Context)) {
			r.options.AdmitPeerInput = func(ctx context.Context, _ string, _ func() error) error { end(ctx); return ctx.Err() }
		},
		"peer submit": func(r *Responder, end func(context.Context)) {
			r.options.AdmitPeerInput = func(ctx context.Context, _ string, submit func() error) error {
				end(ctx)
				return submit()
			}
		},
	}
	for step, install := range steps {
		for name, ending := range responderEndings {
			t.Run(step+"/"+name, func(t *testing.T) {
				r := responderFixture(t)
				// Only the chosen ending may stop the run; a slow host must not
				// reach the fixture's own deadline before the step does.
				r.options.Timeout = time.Minute
				ctx, stop := ending.start(t)
				reached := false
				install(r, func(stepContext context.Context) {
					reached = true
					stop()
					<-stepContext.Done()
				})
				result, err := r.Run(ctx, AskRequest{Snapshot: responderSnapshotFixture(t, r),
					NativeSessionID: responderParent, FramedQuestion: "success"})
				if !reached {
					t.Fatalf("run ended before the step: %v", err)
				}
				requireResponderFailure(t, result, err, ending.want)
			})
		}
	}
}

// A refusal the policy check found by itself is a security finding. The run
// ending at that same moment must not rename it to a timeout or cancellation.
func TestResponderPolicyRefusalSurvivesTheRunEnding(t *testing.T) {
	for name, ending := range responderEndings {
		t.Run(name, func(t *testing.T) {
			r := responderFixture(t)
			r.options.Timeout = time.Minute
			ctx, stop := ending.start(t)
			r.options.AuthorityCheck = func(stepContext context.Context) error {
				stop()
				<-stepContext.Done()
				return errors.New("wrapping metadata mismatch")
			}
			result, err := r.Run(ctx, AskRequest{Snapshot: responderSnapshotFixture(t, r),
				NativeSessionID: responderParent, FramedQuestion: "success"})
			requireResponderFailure(t, result, err, ProtectedPathPolicyFailed)
		})
	}
}

// A check's private deadline says nothing about a run that is still live.
func TestResponderPolicyOwnDeadlineIsARefusal(t *testing.T) {
	r := responderFixture(t)
	r.options.AuthorityCheck = func(context.Context) error { return context.DeadlineExceeded }
	result, err := r.Run(t.Context(), AskRequest{Snapshot: responderSnapshotFixture(t, r),
		NativeSessionID: responderParent, FramedQuestion: "success"})
	requireResponderFailure(t, result, err, ProtectedPathPolicyFailed)
}
