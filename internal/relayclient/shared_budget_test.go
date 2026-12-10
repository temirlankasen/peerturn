package relayclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// refusingTransport answers every request 401 unauthorized and records the
// deadline that request's context carried. holdFrom > 0 makes the request with
// that number (and later ones) wait for its context to end, like a relay that
// stopped answering.
type refusingTransport struct {
	holdFrom  int
	mu        sync.Mutex
	deadlines []time.Time
}

func (f *refusingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	deadline, _ := r.Context().Deadline()
	f.mu.Lock()
	f.deadlines = append(f.deadlines, deadline)
	n := len(f.deadlines)
	f.mu.Unlock()
	if f.holdFrom > 0 && n >= f.holdFrom {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	return &http.Response{StatusCode: 401, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":"unauthorized"}`)), Request: r}, nil
}

func (f *refusingTransport) recorded() []time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Time(nil), f.deadlines...)
}

func budgetClient(t *testing.T, timeout time.Duration, transport http.RoundTripper) *Client {
	t.Helper()
	c, err := New(Options{URL: "https://relay.example", Key: testKey(t), HTTPClient: &http.Client{Timeout: timeout}})
	if err != nil {
		t.Fatal(err)
	}
	// New admits only a standard transport; swapping it afterwards lets the test
	// see the context each attempt is sent with.
	c.http.Transport = transport
	return c
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if problem, ok := errors.AsType[*Error](err); !ok || problem.Code != code {
		t.Fatalf("error = %v, want relay error %q", err, code)
	}
}

// SLF-7937: the repeat of a refused read used to start the client's whole
// timeout again, so one Fetch could wait almost twice as long as configured.
// Both attempts now share the window that opened before the first.
func TestRepeatedReadSharesOneDeadline(t *testing.T) {
	const timeout = 30 * time.Second
	transport := &refusingTransport{}
	client := budgetClient(t, timeout, transport)
	_, err := client.Fetch(t.Context(), "box", FetchOptions{})
	end := time.Now()
	wantCode(t, err, "unauthorized")
	deadlines := transport.recorded()
	if len(deadlines) != 2 {
		t.Fatalf("a refused read was sent %d times, want 2", len(deadlines))
	}
	if deadlines[0].IsZero() || deadlines[0].After(end.Add(timeout)) {
		t.Fatal("the first attempt carries no deadline within the client timeout")
	}
	if !deadlines[1].Equal(deadlines[0]) {
		t.Fatalf("the repeat got a window %v later than the first attempt's, not the remainder", deadlines[1].Sub(deadlines[0]))
	}
}

func TestEarlierCallerDeadlineBoundsBothAttempts(t *testing.T) {
	transport := &refusingTransport{}
	client := budgetClient(t, 30*time.Second, transport)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	want, _ := ctx.Deadline()
	_, err := client.GetInvite(ctx, "AAAAAAAAAAAAAAAAAAAAAA")
	wantCode(t, err, "unauthorized")
	deadlines := transport.recorded()
	if len(deadlines) != 2 || !deadlines[0].Equal(want) || !deadlines[1].Equal(want) {
		t.Fatalf("the caller's earlier deadline did not bound both of %d attempts", len(deadlines))
	}
}

// A spent budget is the relay not answering, as the client timeout always was;
// a spent caller deadline stays the caller's own error.
func TestSpentDeadlineKeepsItsMeaningOnTheRepeat(t *testing.T) {
	for name, tc := range map[string]struct {
		budget, caller time.Duration
		check          func(*testing.T, error)
	}{
		"client budget": {budget: 250 * time.Millisecond, caller: time.Minute, check: func(t *testing.T, err error) {
			wantCode(t, err, "transport_unavailable")
			if errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("the client's own budget surfaced as the caller's deadline")
			}
		}},
		"caller deadline": {budget: 30 * time.Second, caller: 250 * time.Millisecond, check: func(t *testing.T, err error) {
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("the caller's deadline surfaced as %v", err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			transport := &refusingTransport{holdFrom: 2}
			client := budgetClient(t, tc.budget, transport)
			ctx, cancel := context.WithTimeout(t.Context(), tc.caller)
			defer cancel()
			_, err := client.Fetch(ctx, "box", FetchOptions{})
			if n := len(transport.recorded()); n != 2 {
				t.Fatalf("the repeat did not start: %d attempts", n)
			}
			tc.check(t, err)
		})
	}
}
