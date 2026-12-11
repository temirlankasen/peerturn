package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/temirlankasen/peerturn/internal/protocol"
	"github.com/temirlankasen/peerturn/internal/relayclient"
)

// onboardingRelay answers the few relay calls onboarding makes, records them, and
// lets a test pick the verdict on a message post: 0 stores the packet, any
// other status is refused with the relay's expired_message body.
type onboardingRelay struct {
	t        *testing.T
	mu       sync.Mutex
	calls    []string
	sent     []protocol.EncryptedPacket
	mailbox  []protocol.EncryptedPacket
	sendCode int
	// permitCode refuses a permit; onPermit runs while one is being put.
	permitCode int
	onPermit   func()
	// permitStall holds the answer to a permit until the client gives up,
	// while every other call is served.
	permitStall bool
}

func installOnboardingRelay(t *testing.T, d *Daemon) *onboardingRelay {
	t.Helper()
	s := &onboardingRelay{t: t}
	server := httptest.NewTLSServer(http.HandlerFunc(s.serve))
	t.Cleanup(server.Close)
	client, err := relayclient.New(relayclient.Options{URL: server.URL, Key: routePrivate(d.state.RoutingSeed), HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	d.relay = client
	return s
}

func (s *onboardingRelay) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, r.Method+" "+r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/messages"):
		after, err := strconv.Atoi(r.URL.Query().Get("after"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		messages := []relayclient.Message{}
		for i := after; i < len(s.mailbox); i++ {
			messages = append(messages, relayclient.Message{Seq: int64(i + 1), Packet: &s.mailbox[i]})
		}
		s.reply(w, map[string]any{"messages": messages})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ack"):
		var ack struct {
			Through int64 `json:"through"`
		}
		if json.NewDecoder(r.Body).Decode(&ack) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.reply(w, map[string]int64{"acked": ack.Through})
	case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/permits/"):
		var permit struct {
			Epoch int64 `json:"epoch"`
		}
		if json.NewDecoder(r.Body).Decode(&permit) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if s.onPermit != nil {
			s.onPermit()
		}
		if s.permitStall {
			s.mu.Unlock()
			<-r.Context().Done()
			s.mu.Lock()
			return
		}
		if s.permitCode != 0 {
			w.WriteHeader(s.permitCode)
			s.reply(w, map[string]string{"error": "unavailable"})
			return
		}
		s.reply(w, permit)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages"):
		var packet protocol.EncryptedPacket
		if json.NewDecoder(r.Body).Decode(&packet) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if s.sendCode != 0 {
			w.WriteHeader(s.sendCode)
			s.reply(w, map[string]string{"error": "expired_message"})
			return
		}
		s.sent = append(s.sent, packet)
		s.reply(w, relayclient.Receipt{Stage: "relay_stored", Mailbox: packet.Header.DstMailbox, MessageID: packet.Header.MessageID, Seq: int64(len(s.sent))})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *onboardingRelay) reply(w http.ResponseWriter, body any) {
	if err := json.NewEncoder(w).Encode(body); err != nil {
		s.t.Error(err)
	}
}

// count is how many calls started with a method and carried a path fragment.
func (s *onboardingRelay) count(method, fragment string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, call := range s.calls {
		if strings.HasPrefix(call, method+" ") && strings.Contains(call, fragment) {
			n++
		}
	}
	return n
}

// deliver puts a packet into the mailbox the daemon will fetch next.
func (s *onboardingRelay) deliver(packet protocol.EncryptedPacket) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mailbox = append(s.mailbox, packet)
}

// received says whether the relay took the packet with this message ID.
func (s *onboardingRelay) received(id string) bool {
	for _, packet := range s.posted() {
		if packet.Header.MessageID == id {
			return true
		}
	}
	return false
}

// total is how many calls of any kind the relay saw.
func (s *onboardingRelay) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func (s *onboardingRelay) posted() []protocol.EncryptedPacket {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]protocol.EncryptedPacket(nil), s.sent...)
}
