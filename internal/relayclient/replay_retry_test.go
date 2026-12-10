package relayclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// seenRead is what the real relay answered to one message read: the status,
// its error code if it refused, and the nonce the request was signed with.
type seenRead struct {
	status      int
	code, nonce string
}

// lostResponse makes the relay process a message read and then drop the
// connection before it answers: the relay has spent the request's nonce, the
// client never saw the result. Loaded hosts and middleboxes do this to idle
// keep-alive connections. It records every read with the real relay's answer.
type lostResponse struct {
	next  http.Handler
	armed atomic.Bool
	lost  atomic.Int32
	mu    sync.Mutex
	seen  []seenRead
}

// arm loses the response of the next read and forgets the reads before it.
func (h *lostResponse) arm() {
	h.mu.Lock()
	h.seen = nil
	h.mu.Unlock()
	h.armed.Store(true)
}

func (h *lostResponse) reads() []seenRead {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]seenRead(nil), h.seen...)
}

func (h *lostResponse) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/messages") {
		h.next.ServeHTTP(w, r)
		return
	}
	answer := httptest.NewRecorder()
	h.next.ServeHTTP(answer, r)
	var refusal struct {
		Error string `json:"error"`
	}
	if answer.Code != http.StatusOK && json.Unmarshal(answer.Body.Bytes(), &refusal) != nil {
		refusal.Error = "undecodable"
	}
	_, rest, _ := strings.Cut(r.Header.Get("Signature-Input"), `nonce="`)
	nonce, _, _ := strings.Cut(rest, `"`)
	h.mu.Lock()
	h.seen = append(h.seen, seenRead{status: answer.Code, code: refusal.Error, nonce: nonce})
	h.mu.Unlock()
	if h.armed.CompareAndSwap(true, false) {
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			h.lost.Add(1)
			if err = conn.Close(); err != nil {
				return
			}
		}
		return
	}
	maps.Copy(w.Header(), answer.Header())
	w.WriteHeader(answer.Code)
	if _, err := w.Write(answer.Body.Bytes()); err != nil {
		return
	}
}

// SLF-7937: net/http re-sends an idempotent request after a lost
// response on a reused connection, with the signature and nonce the first
// attempt already spent. The relay refuses that replay as unauthorized, so a
// read that lost one response failed for good (join: "relay: unauthorized").
func TestSignedReadSurvivesALostResponse(t *testing.T) {
	var relay *lostResponse
	s, admin := realRelayBehind(t, func(next http.Handler) http.Handler {
		relay = &lostResponse{next: next}
		return relay
	})
	readerKey, writerKey := testKey(t), testKey(t)
	reader, writer := relayClient(t, s, readerKey), relayClient(t, s, writerKey)
	ctx := t.Context()
	if _, err := admin.EnrollMailbox(ctx, MailboxRequest{ID: "box", ReadKey: keyID(readerKey)}); err != nil {
		t.Fatal(err)
	}
	if err := reader.PutPermit(ctx, "box", "permit", Permit{WriterKey: keyID(writerKey), Epoch: 1, ExpiresAt: time.Now().Add(time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Send(ctx, testPacket()); err != nil {
		t.Fatal(err)
	}
	// The first read leaves an idle connection, the one the next read reuses.
	if messages, err := reader.Fetch(ctx, "box", FetchOptions{}); err != nil || len(messages) != 1 {
		t.Fatalf("first read: %v %v", messages, err)
	}
	relay.arm()
	messages, err := reader.Fetch(ctx, "box", FetchOptions{})
	if err != nil || len(messages) != 1 {
		t.Fatalf("read after a lost response: %v %v", messages, err)
	}
	if relay.lost.Load() != 1 {
		t.Fatalf("fixture lost %d responses, want 1", relay.lost.Load())
	}
	// A relay that wrongly took the spent signature again would also return the
	// page, so the sequence of its real answers is what proves the repeat was
	// signed afresh: the answer that was lost, the refused replay of the same
	// signature, the answer to a new one.
	reads := relay.reads()
	want := []seenRead{{status: 200}, {status: 401, code: "unauthorized"}, {status: 200}}
	if len(reads) != len(want) {
		t.Fatalf("relay answered %d reads after the lost response, want %d", len(reads), len(want))
	}
	for i := range want {
		if reads[i].status != want[i].status || reads[i].code != want[i].code {
			t.Fatalf("read %d was answered %d %q, want %d %q", i+1, reads[i].status, reads[i].code, want[i].status, want[i].code)
		}
	}
	if reads[0].nonce == "" || reads[1].nonce != reads[0].nonce {
		t.Fatal("net/http did not replay the lost read with the signature it had already spent")
	}
	if reads[2].nonce == "" || reads[2].nonce == reads[0].nonce {
		t.Fatal("the repeat of the refused read reused its spent signature")
	}
}

// answeringRelay answers every request with one error and counts them.
type answeringRelay struct {
	server       *httptest.Server
	gets, others atomic.Int32
}

func newAnsweringRelay(t *testing.T, status int, code string) *answeringRelay {
	t.Helper()
	a := &answeringRelay{}
	a.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			a.gets.Add(1)
		} else {
			a.others.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if _, err := io.WriteString(w, `{"error":"`+code+`"}`); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(a.server.Close)
	return a
}

func TestOnlyAReadIsRepeatedWhenTheRelayRefusesItsSignature(t *testing.T) {
	relay := newAnsweringRelay(t, 401, "unauthorized")
	client := relayClient(t, relay.server, testKey(t))
	_, err := client.Fetch(t.Context(), "box", FetchOptions{})
	if problem, ok := errors.AsType[*Error](err); !ok || problem.Code != "unauthorized" || problem.Status != 401 {
		t.Fatalf("read error = %v", err)
	}
	if relay.gets.Load() != 2 {
		t.Fatalf("a refused read was sent %d times, want one fresh repeat", relay.gets.Load())
	}
	if _, err = client.Send(t.Context(), testPacket()); err == nil {
		t.Fatal("refused send succeeded")
	}
	if relay.others.Load() != 1 {
		t.Fatalf("a mutation was sent %d times; it is never repeated", relay.others.Load())
	}
}

// Only a signed read refused as unauthorized is repeated: another refusal
// cannot be cured by a new signature, and discovery carries none.
func TestRefusalsAFreshSignatureCannotCureAreFinal(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		code   string
		call   func(context.Context, *Client) error
	}{
		"signed read forbidden": {403, "forbidden", func(ctx context.Context, c *Client) error {
			_, err := c.Fetch(ctx, "box", FetchOptions{})
			return err
		}},
		"unsigned discovery unauthorized": {401, "unauthorized", func(ctx context.Context, c *Client) error {
			_, err := c.Discovery(ctx)
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			relay := newAnsweringRelay(t, tc.status, tc.code)
			err := tc.call(t.Context(), relayClient(t, relay.server, testKey(t)))
			if problem, ok := errors.AsType[*Error](err); !ok || problem.Code != tc.code || problem.Status != tc.status {
				t.Fatalf("error = %v, want %d %q", err, tc.status, tc.code)
			}
			if relay.gets.Load() != 1 {
				t.Fatalf("the relay saw %d requests, want exactly one", relay.gets.Load())
			}
		})
	}
}
