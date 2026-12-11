//go:build xversion

package daemon

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/temirlankasen/peerturn/internal/localipc"
	"github.com/temirlankasen/peerturn/internal/relay"
	"github.com/temirlankasen/peerturn/internal/relay/config"
)

// TestXVersion is one phase of the cross-version stand, scripts/xversion.sh.
// The script compiles this same file into 0.2.2 and into this tree and runs
// build (0.2.2), check1 (this tree), check2 (0.2.2) and check3 (this tree) on
// one temporary root: the journals, the stores and the relay carry over, so
// each version opens exactly what the other wrote.
func TestXVersion(t *testing.T) {
	// The script points TMPDIR at tmp inside the root; the root named in the
	// environment must be that very directory.
	root, phase := filepath.Dir(os.TempDir()), os.Getenv("PT_XVERSION_PHASE")
	scenario, run := "", func(*testing.T, *xvStand) {}
	for name, steps := range xvScenarios {
		if name == os.Getenv("PT_XVERSION_SCENARIO") {
			scenario, run = name, steps
		}
	}
	switch {
	case os.Getenv("PT_XVERSION_ROOT") != root, scenario == "",
		phase != "build" && phase != "check1" && phase != "check2" && phase != "check3":
		t.Fatalf("run through scripts/xversion/run.sh: root=%q phase=%q", root, phase)
	}
	run(t, xvOpen(t, root, scenario, phase))
}

// xvConfined refuses any path outside the stand root, so a missing variable can
// never fall back to a real profile, keychain-backed state or a live socket.
func xvConfined(root string, paths map[string]string) error {
	root = filepath.Clean(root)
	if !filepath.IsAbs(root) || root == "/" {
		return errors.New("the stand root must be an absolute directory")
	}
	for name, path := range paths {
		clean := filepath.Clean(path)
		if path == "" || !filepath.IsAbs(clean) || clean != root && !strings.HasPrefix(clean, root+string(filepath.Separator)) {
			return fmt.Errorf("%s=%q is outside the stand root", name, path)
		}
	}
	return nil
}

type xvStand struct {
	t      *testing.T
	dir    string
	phase  string
	facts  xvFacts
	server *httptest.Server
	wire   *xvWire
	a, b   *Daemon
}

// xvFacts is what the build phase leaves for the checks.
type xvFacts struct {
	Invite  string `json:"invite"`
	Expires int64  `json:"expires"`
}

func xvOpen(t *testing.T, root, scenario, phase string) *xvStand {
	dir := filepath.Join(root, scenario)
	paths := map[string]string{"root": root, "scenario": dir, "relay": filepath.Join(root, "relay"),
		"inviter": filepath.Join(dir, "a"), "joiner": filepath.Join(dir, "b")}
	for _, name := range []string{"HOME", "TMPDIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
		paths[name] = os.Getenv(name)
	}
	for name, path := range paths {
		fmt.Printf("xversion %s %s: %s=%s\n", scenario, phase, name, path)
	}
	if err := xvConfined(root, paths); err != nil {
		t.Fatal("refusing to run:", err)
	}
	s := &xvStand{t: t, dir: dir, phase: phase, wire: &xvWire{}}
	s.server = xvRelay(t, root, s.wire)
	if phase == "build" {
		for _, side := range []string{"a", "b"} {
			_, key, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			o := InitOptions{StateDir: filepath.Join(dir, side), RelayURL: s.server.URL, SessionLabel: "xversion-" + side, FilePermissions: true, RoutingKey: key}
			if _, err = Initialize(t.Context(), o); err != nil {
				t.Fatal("initialize:", safeCode(err))
			}
		}
	} else {
		raw, err := os.ReadFile(filepath.Join(dir, "facts.json"))
		if err != nil || json.Unmarshal(raw, &s.facts) != nil {
			t.Fatal("the build phase left no facts:", err)
		}
	}
	s.a, s.b = s.open("a"), s.open("b")
	return s
}

// open starts one side and checks that opening rewrote nothing: a journal one
// version wrote must open in the other exactly as it is.
func (s *xvStand) open(side string) *Daemon {
	dir := filepath.Join(s.dir, side)
	before := xvDigest(s.t, dir)
	d, err := Open(s.t.Context(), Options{StateDir: dir, HTTPClient: s.server.Client()})
	if err != nil {
		s.t.Fatalf("%s: open %s: %s", s.phase, side, safeCode(err))
	}
	s.t.Cleanup(func() {
		if err := d.Close(); err != nil {
			s.t.Error(err)
		}
	})
	if after := xvDigest(s.t, dir); s.phase != "build" && after != before {
		s.t.Fatalf("%s: opening %s rewrote its journal", s.phase, side)
	}
	return d
}

func xvDigest(t *testing.T, dir string) [32]byte {
	raw, err := os.ReadFile(filepath.Join(dir, "client.sealed"))
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(raw)
}

// xvRelay serves the production relay from the root on a port kept across
// phases, on loopback only, behind a wire that can lose a call or its answer.
func xvRelay(t *testing.T, root string, wire *xvWire) *httptest.Server {
	addr := "127.0.0.1:0"
	if raw, err := os.ReadFile(filepath.Join(root, "relay.addr")); err == nil {
		addr = string(raw)
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal("relay listener:", err)
	}
	if err = os.WriteFile(filepath.Join(root, "relay.addr"), []byte(listener.Addr().String()), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.AdmissionMode = config.AdmissionSelfService
	// A fixed synthetic operator that no daemon ever signs with.
	operator := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	cfg.AdminKeys = []string{publicKey(operator[ed25519.SeedSize:])}
	cfg.DataDir = filepath.Join(root, "relay")
	cfg.PublicAuthority = listener.Addr().String()
	cfg.TrustedProxies = []string{"127.0.0.1/32"}
	if err = os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	if err = server.Listener.Close(); err != nil {
		t.Fatal(err)
	}
	server.Listener = listener
	r, err := relay.New(cfg)
	if err != nil {
		t.Fatal("open relay:", err)
	}
	server.Config.Handler = wire.carry(r.Handler())
	server.StartTLS()
	t.Cleanup(func() {
		server.Close()
		if err := r.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return server
}

// xvWire loses calls whose method and path end match, before the relay sees
// them or, with handled, after the relay did them.
type xvWire struct {
	mu             sync.Mutex
	method, suffix string
	handled        bool
}

func (w *xvWire) carry(next http.Handler) http.Handler {
	return http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		lose, handled := w.method != "" && r.Method == w.method && strings.HasSuffix(r.URL.Path, w.suffix), w.handled
		w.mu.Unlock()
		if !lose {
			next.ServeHTTP(out, r)
			return
		}
		if handled {
			next.ServeHTTP(httptest.NewRecorder(), r)
		}
		panic(http.ErrAbortHandler)
	})
}

func (w *xvWire) lose(method, suffix string, handled bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.method, w.suffix, w.handled = method, suffix, handled
}

func (w *xvWire) heal() { w.lose("", "", false) }

func (s *xvStand) save(facts xvFacts) {
	raw, err := json.Marshal(facts)
	if err == nil {
		err = os.WriteFile(filepath.Join(s.dir, "facts.json"), raw, 0o600)
	}
	if err != nil {
		s.t.Fatal(err)
	}
	s.facts = facts
}

// sync runs one full cycle. An onboarding step that fails is recorded on its
// entry, not returned, so callers check the state a lost answer leaves.
func (s *xvStand) sync(d *Daemon) error {
	ctx, cancel := context.WithTimeout(s.t.Context(), time.Minute)
	defer cancel()
	return d.syncWithBudget(ctx, 30*time.Second)
}

func (s *xvStand) call(d *Daemon, r localipc.Request, target any) {
	s.t.Helper()
	r.Session = d.state.Label
	value, err := d.Dispatch(s.t.Context(), r)
	if err != nil {
		s.t.Fatalf("%s: %s refused: %s", s.phase, r.Method, safeCode(err))
	}
	if raw, err := json.Marshal(value); err != nil || target != nil && json.Unmarshal(raw, target) != nil {
		s.t.Fatal("unexpected result of", r.Method)
	}
}

// invite has b paste a fresh invitation of a.
func (s *xvStand) invite(lifetime int64) xvFacts {
	var invitation struct {
		URL string `json:"url"`
		ID  string `json:"id"`
	}
	s.call(s.a, localipc.Request{Method: "invite", Scope: "coauthor", Lifetime: lifetime}, &invitation)
	s.call(s.b, localipc.Request{Method: "join", Scope: "coauthor", Link: invitation.URL}, nil)
	return xvFacts{Invite: invitation.ID, Expires: s.b.state.Joining[invitation.ID].Descriptor.ExpiresAt}
}

func (s *xvStand) view(d, other *Daemon) string {
	for _, p := range d.peers() {
		if p.ID == peerID(other.state.Chain) {
			return p.State
		}
	}
	return "absent"
}

// linked runs both sides until each shows the other connected.
func (s *xvStand) linked() {
	s.t.Helper()
	for range 6 {
		if s.view(s.a, s.b) == "connected" && s.view(s.b, s.a) == "connected" {
			return
		}
		s.must(s.sync(s.b), s.sync(s.a))
	}
	s.t.Fatalf("%s: inviter=%s joiner=%s", s.phase, s.view(s.a, s.b), s.view(s.b, s.a))
}

func (s *xvStand) must(errs ...error) {
	s.t.Helper()
	if err := errors.Join(errs...); err != nil {
		s.t.Fatalf("%s: %s", s.phase, safeCode(err))
	}
}

// exchange sends one message each way over the link and sees both arrive.
func (s *xvStand) exchange() {
	s.t.Helper()
	s.linked()
	for _, way := range []struct{ from, to *Daemon }{{s.a, s.b}, {s.b, s.a}} {
		body := s.phase + " from " + way.from.state.Label
		s.call(way.from, localipc.Request{Method: "send", Peer: peerID(way.to.state.Chain), Kind: "coauthor", Body: body}, nil)
		s.must(s.sync(way.from), s.sync(way.to))
		found := false
		for _, got := range inboxBodies(s.t, way.to) {
			found = found || got == body
		}
		if !found {
			s.t.Fatalf("%s: %q did not arrive", s.phase, body)
		}
	}
}

// expired freezes the daemon clock just past the invitation, as far ahead of
// the relay as its request window allows.
func (s *xvStand) expired() { clockFrozen.Store(s.facts.Expires + 10) }
