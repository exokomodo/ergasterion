package factory

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"
)

//go:embed dashboard.html
var dashboardHTML []byte

// stateMarker is the placeholder in dashboard.html that snapshots replace with embedded state.
var stateMarker = []byte(`<script id="state" type="application/json">null</script>`)

const cacheTTL = 10 * time.Second

// Server serves the live dashboard and caches state so polling does not hammer gh.
type Server struct {
	f   *Factory
	mux *http.ServeMux

	mu    sync.Mutex
	state State
	at    time.Time
}

// NewServer returns the dashboard handler.
func NewServer(f *Factory) *Server {
	s := &Server{f: f, mux: http.NewServeMux()}
	s.mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.State(r.Context()))
	})
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(dashboardHTML)
	})
	return s
}

// SetConfig swaps the config, so repos added or removed while running take effect.
func (s *Server) SetConfig(c *Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.f.Config, s.at = c, time.Time{}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// State returns cached state, rebuilding it when older than cacheTTL.
func (s *Server) State(ctx context.Context) State {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.at) > cacheTTL {
		// The build serves every poller for cacheTTL, so one browser going away must not cancel it.
		bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		s.state, s.at = s.f.BuildState(bctx), time.Now()
	}
	return s.state
}

// Invalidate forces the next State call to rebuild (used after a tick).
func (s *Server) Invalidate() {
	s.mu.Lock()
	s.at = time.Time{}
	s.mu.Unlock()
}

// WriteSnapshot writes a self-contained dashboard with st embedded, so it needs no server.
// encoding/json escapes <, > and & so untrusted titles cannot close the script tag.
func WriteSnapshot(w io.Writer, st State) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	embedded := append([]byte(`<script id="state" type="application/json">`), b...)
	embedded = append(embedded, "</script>"...)
	_, err = w.Write(bytes.Replace(dashboardHTML, stateMarker, embedded, 1))
	return err
}
